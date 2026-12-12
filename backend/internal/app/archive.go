package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"path"
	"time"

	"finder.local/backend/internal/archive"
	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"finder.local/backend/internal/trash"
)

type archiveStage struct {
	Part    *archivePart `json:",omitempty"`
	Bytes   int64
	Inputs  []archive.Input
	Members []archive.Member
}

type archiveJob struct {
	app      *App
	task     jobs.Task
	from, to *source.Source
	stage    *source.WriteDir
	name     string
	data     archiveStage
	receipt  mutationReceipt
}

func (a *App) executeArchive(ctx context.Context, task jobs.Task) (jobs.Result, error) {
	if task.Undo != nil {
		result, err := a.undoArchive(ctx, task)
		return result, archiveError(err)
	}
	item := task.Item
	o := archiveJob{app: a, task: task, from: a.sources[item.FromSource], to: a.sources[item.ToSource], name: mutationStageName(task)}
	if o.from == nil || o.to == nil || o.to.ReadOnly || !archivePath(item.ToPath, item.ExistingDirectory) {
		return jobs.Result{}, errForbidden
	}
	var err error
	o.receipt, err = loadMutationReceipt(ctx, a.db.Reader, task)
	if err != nil {
		return jobs.Result{}, err
	}
	o.data, err = readArchiveStage(ctx, a.db.Reader, task.JobID, task.Ordinal)
	if err != nil {
		return jobs.Result{}, err
	}
	o.stage, err = o.to.OpenWriteDir(source.StageArea, ".")
	if err != nil {
		return jobs.Result{}, err
	}
	defer o.stage.Close()
	var result jobs.Result
	if o.data.Part != nil {
		result, err = o.runPart(ctx)
	} else {
		result, err = o.run(ctx)
	}
	return result, archiveError(err)
}

func (o *archiveJob) run(ctx context.Context) (jobs.Result, error) {
	switch {
	case o.receipt.Published != nil:
		return o.finished()
	case o.receipt.Rollback || o.receipt.ReplaceAborted:
		return o.rollback(context.WithoutCancel(ctx), errConflict)
	case o.receipt.Skipped:
		return jobs.Result{State: "skipped"}, o.discard()
	}
	stageInfo, err := o.stage.Stat(o.name)
	absent := errors.Is(err, fs.ErrNotExist)
	if err != nil && !absent {
		return jobs.Result{}, err
	}
	if absent && o.receipt.StageName != "" {
		return o.recoverPublished(context.WithoutCancel(ctx))
	}
	if err := o.checkpoint(ctx); err != nil && o.receipt.Replace == nil {
		if errors.Is(err, jobs.ErrCanceled) {
			err = errors.Join(err, o.abortStage(context.WithoutCancel(ctx)))
		}
		return jobs.Result{}, err
	}
	if len(o.data.Members) == 0 {
		if err := o.build(ctx); err != nil {
			return jobs.Result{}, errors.Join(err, o.discard())
		}
	} else if absent || !sameMutationRevision(o.data.Members[0].Info, stageInfo) {
		if o.receipt.Replace != nil {
			return o.stopBeforeReplace(ctx, archive.ErrChanged)
		}
		return jobs.Result{}, archive.ErrChanged
	}

	if o.task.Item.ExistingDirectory {
		return o.splitExtract(ctx)
	}
	if o.receipt.Replace == nil && o.receipt.TrashID == "" {
		result, err := o.choose(ctx)
		if err != nil || result.Conflict != nil || result.State != "" {
			return result, err
		}
	}
	if o.receipt.Replace != nil && o.receipt.TrashID == "" {
		if err := o.preflight(ctx); err != nil {
			return o.stopBeforeReplace(ctx, err)
		}
		m, err := o.app.trashMutationTarget(ctx, o.task, o.to, o.receipt)
		o.receipt = m
		if err != nil {
			return o.replaceError(ctx, err)
		}
	}
	return o.publish(ctx)
}

func (o *archiveJob) directory() bool {
	if o.data.Part != nil {
		return o.data.Members[0].Info.Mode.IsDir()
	}
	return o.task.Kind == "extract"
}

func (o *archiveJob) checkpoint(ctx context.Context) error {
	if o.task.Canceling {
		return jobs.ErrCanceled
	}
	return mutationCheckpoint(ctx, o.task)
}

func (o *archiveJob) build(ctx context.Context) error {
	if err := o.discard(); err != nil {
		return err
	}
	acl, err := o.app.policy.Snapshot(ctx, o.task.Actor)
	if err != nil {
		return err
	}
	if err := validateCanonicalArchiveJobItem(acl, o.task.Kind, o.task.Item); err != nil {
		return err
	}
	item := o.task.Item
	sourceAllow := func(name string) error {
		if !jobPathAllowed(acl, item.FromSource, name, policy.View|policy.Download) {
			return errForbidden
		}
		return nil
	}
	destAllow := func(name string) error {
		target := path.Join(item.ToPath, name)
		if !jobPathAllowed(acl, item.ToSource, target, policy.View|policy.Create) {
			return errForbidden
		}
		return nil
	}
	var last time.Time
	tick := func(name string, copied, total int64, known bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if o.task.Checkpoint == nil || time.Since(last) < 50*time.Millisecond {
			return nil
		}
		last = time.Now()
		return o.task.Checkpoint(ctx, jobs.Progress{Current: name, Copied: copied, Total: total, Known: known})
	}

	if o.directory() {
		err = o.buildExtract(ctx, destAllow, tick)
	} else {
		err = o.buildPack(ctx, sourceAllow, tick)
	}
	if err != nil {
		return err
	}
	o.data.Members, err = archive.Capture(ctx, o.stage, o.name,
		func() error { return tick(item.ToPath, o.data.Bytes, o.data.Bytes, true) })
	if err != nil {
		return err
	}
	if err := o.stage.Sync(); err != nil {
		return err
	}
	return saveArchiveStage(ctx, o.app.db, o.task, o.data)
}

func (o *archiveJob) buildPack(ctx context.Context, allow func(string) error, tick archive.Checkpoint) error {
	f, err := o.stage.Create(o.name, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	item := o.task.Item
	o.data.Inputs, o.data.Bytes, err = archive.Pack(ctx, o.from, f, item.ArchiveFormat, archiveSelections(item.Paths),
		archive.PackOptions{Authorize: allow, Checkpoint: tick})
	if err != nil {
		return err
	}
	return errors.Join(f.Chmod(0644), f.Sync())
}

func (o *archiveJob) buildExtract(ctx context.Context, allow func(string) error, tick archive.Checkpoint) error {
	item := o.task.Item
	f, info, err := archive.OpenInput(o.from, item.FromPath)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := o.stage.Mkdir(o.name, 0700); err != nil {
		return err
	}
	root, err := o.stage.OpenDir(o.name)
	if err != nil {
		return err
	}
	defer root.Close()
	total, used, err := o.to.Capacity()
	if err != nil {
		return err
	}
	o.data.Bytes, err = archive.Extract(ctx, f, info.Size, root, archive.Format(item.FromPath),
		archive.ExtractOptions{Budget: total - min(total, used), Authorize: allow, Checkpoint: tick})
	if err != nil {
		return err
	}
	o.data.Inputs = []archive.Input{{Path: item.FromPath, Info: info}}
	return nil
}

func (o *archiveJob) preflight(ctx context.Context) error {
	if err := o.checkpoint(ctx); err != nil {
		return err
	}
	return o.verifyStage(ctx)
}

func (o *archiveJob) verifyStage(ctx context.Context) error {
	who, err := o.app.jobActor(ctx, o.task.Actor.UserID)
	if err != nil {
		return err
	}
	acl, err := o.app.policy.Snapshot(ctx, who)
	if err != nil {
		return err
	}
	item := o.task.Item
	client, err := acl.ClientPath(item.ToSource, o.receipt.Path)
	if err != nil || client == "/" || !jobPathAllowed(acl, item.ToSource, path.Dir(o.receipt.Path), policy.View) {
		return errForbidden
	}
	for _, input := range o.data.Inputs {
		if !jobPathAllowed(acl, item.FromSource, input.Path, policy.View|policy.Download) {
			return errForbidden
		}
		info, err := archive.InspectInput(o.from, input.Path)
		if err != nil || !sameMutationRevision(input.Info, info) {
			return errors.Join(archive.ErrChanged, err)
		}
	}
	for _, member := range o.data.Members {
		if !jobPathAllowed(acl, item.ToSource, path.Join(o.receipt.Path, member.Name), policy.View|policy.Create) {
			return errForbidden
		}
	}
	return archive.Verify(ctx, o.stage, o.name, o.data.Members, false, false)
}

func (o *archiveJob) discard() error {
	if err := archive.Discard(o.stage, o.name); err != nil {
		return err
	}
	return o.stage.Sync()
}

func (o *archiveJob) finished() (jobs.Result, error) {
	item := o.task.Item
	item.ToPath = o.receipt.Path
	ref, err := json.Marshal(archiveUndoRef{JobID: o.task.JobID, Ordinal: o.task.Ordinal, TrashID: o.receipt.TrashID})
	if err != nil {
		return jobs.Result{}, err
	}
	return jobs.Result{Destination: &item, Published: true, Copied: o.data.Bytes,
		Undo: &jobs.UndoStep{Kind: o.task.Kind, Item: item, Data: ref}}, nil
}

func readArchiveStage(ctx context.Context, db mutationReceiptReader, id string, ordinal int64) (archiveStage, error) {
	var state archiveStage
	var raw []byte
	err := db.QueryRowContext(ctx, `SELECT data FROM finder_archive_stage WHERE job_id=? AND ordinal=?`, id, ordinal).Scan(&raw)
	if err == nil {
		err = json.Unmarshal(raw, &state)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return state, err
}

func saveArchiveStage(ctx context.Context, db *store.DB, task jobs.Task, state archiveStage) error {
	return store.Write(ctx, db.Writer, func(tx *sql.Tx) error {
		return writeArchiveStage(ctx, tx, task, state)
	})
}

func writeArchiveStage(ctx context.Context, tx *sql.Tx, task jobs.Task, state archiveStage) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO finder_archive_stage(job_id,ordinal,data) VALUES(?,?,?)
		ON CONFLICT(job_id,ordinal) DO UPDATE SET data=excluded.data`, task.JobID, task.Ordinal, raw)
	return err
}

func archiveError(err error) error {
	switch {
	case mutationStop(err), errors.Is(err, jobs.ErrReconcile):
		return err
	case errors.Is(err, archive.ErrAmbiguous):
		return mutationFailure(http.StatusUnprocessableEntity, "無法辨識 ZIP 檔名編碼。")
	case errors.Is(err, archive.ErrInvalid):
		return mutationFailure(http.StatusUnprocessableEntity, "壓縮檔已損壞、已加密或格式不受支援。")
	case errors.Is(err, archive.ErrLimit):
		return mutationFailure(http.StatusRequestEntityTooLarge, "空間不足或壓縮檔超出處理上限。")
	case errors.Is(err, archive.ErrChanged):
		return mutationFailure(http.StatusConflict, "壓縮檔或目的地已變更，請重新檢查。")
	case errors.Is(err, trash.ErrConflict):
		return mutationFailure(http.StatusConflict, "archive destination changed")
	default:
		return err
	}
}

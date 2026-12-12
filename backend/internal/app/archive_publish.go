package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"unicode/utf8"

	"finder.local/backend/internal/archive"
	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"finder.local/backend/internal/trash"
)

func (o *archiveJob) choose(ctx context.Context) (jobs.Result, error) {
	item := o.task.Item
	parent, err := o.to.OpenWriteDir(source.FilesArea, mutationParent(item.ToPath))
	if err != nil {
		return jobs.Result{}, browseFileError(err)
	}
	defer parent.Close()
	parentInfo, err := parent.Self()
	if err != nil {
		return jobs.Result{}, err
	}
	if !parentInfo.Identity.Known() || o.data.Part != nil && !parentInfo.Identity.Same(o.data.Part.Parent) || o.receipt.StageName != "" && !o.receipt.Parent.Same(parentInfo.Identity) {
		return jobs.Result{}, archive.ErrChanged
	}
	choice := item.ConflictPolicy
	if d := o.task.Decision; d != nil && d.Source == item.ToSource && d.Path == item.ToPath {
		choice = d.Choice
	}
	next, existing, occupied, err := archiveTarget(parent, item.ToPath, o.task.AutoName || choice == "keepBoth", o.directory())
	if err != nil {
		return jobs.Result{}, err
	}
	if occupied || choice == "replace" {
		switch {
		case !occupied:
			return jobs.Result{}, archive.ErrChanged
		case o.matchesChoice(next, existing, "skip") || choice == "skip" && o.task.Decision == nil:
			o.receipt.Skipped = true
			if err := o.app.saveMutationReceipt(ctx, o.task, o.receipt); err != nil {
				return jobs.Result{}, err
			}
			return jobs.Result{State: "skipped"}, o.discard()
		case o.matchesChoice(next, existing, "replace") && o.canReplace(ctx, next, existing):
			o.receipt.Replace = &existing
		default:
			return o.conflict(ctx, next, existing), nil
		}
	}
	o.receipt.Path, o.receipt.Parent = next, parentInfo.Identity
	o.receipt.StageName, o.receipt.Stage = o.name, o.data.Members[0].Info
	return jobs.Result{}, o.app.saveMutationReceipt(ctx, o.task, o.receipt)
}

func (o *archiveJob) matchesChoice(name string, info source.WriteInfo, choice string) bool {
	d := o.task.Decision
	return d != nil && d.Choice == choice && d.Source == o.task.Item.ToSource &&
		d.Path == name && d.Fingerprint == mutationFingerprint(info)
}

func (o *archiveJob) canReplace(ctx context.Context, name string, info source.WriteInfo) bool {
	if !info.Identity.Known() || !info.Mode.IsRegular() && !info.Mode.IsDir() && info.Mode&fs.ModeSymlink == 0 {
		return false
	}
	for _, input := range o.data.Inputs {
		if input.Info.Identity.Device == info.Identity.Device && input.Info.Identity.Same(info.Identity) {
			return false
		}
	}
	return authorizeMutationDestination(ctx, o.task, name, policy.Modify|policy.Delete|policy.Create) == nil
}

func (o *archiveJob) conflict(ctx context.Context, name string, info source.WriteInfo) jobs.Result {
	kind := "file"
	if info.Mode.IsDir() {
		kind = "directory"
	} else if !info.Mode.IsRegular() {
		kind = "other"
	}
	choices := []string{"skip", "keepBoth"}
	if o.canReplace(ctx, name, info) {
		choices = append(choices, "replace")
	}
	return jobs.Result{Conflict: &jobs.Conflict{Source: o.task.Item.ToSource, Path: name, TargetKind: kind,
		Fingerprint: mutationFingerprint(info), Choices: choices, Class: o.task.Kind + "/" + kind}}
}

func archiveTarget(parent *source.WriteDir, target string, auto, directory bool) (string, source.WriteInfo, bool, error) {
	if !auto || directory || !strings.HasSuffix(strings.ToLower(target), ".tar.gz") {
		return mutationTarget(parent, target, auto, directory)
	}
	base := path.Base(target)
	extension := base[len(base)-7:]
	base = strings.TrimSuffix(base, extension)
	for n := range 1000 {
		candidate := target
		if n > 0 {
			tail := fmt.Sprintf(" (%d)%s", n, extension)
			stem := base[:min(len(base), 255-len(tail))]
			for !utf8.ValidString(stem) {
				stem = stem[:len(stem)-1]
			}
			candidate = path.Join(path.Dir(target), stem+tail)
		}
		_, err := parent.Stat(path.Base(candidate))
		if errors.Is(err, fs.ErrNotExist) {
			return candidate, source.WriteInfo{}, false, nil
		}
		if err != nil {
			return "", source.WriteInfo{}, false, err
		}
	}
	return "", source.WriteInfo{}, false, mutationFailure(http.StatusConflict, "no unused archive destination")
}

func (o *archiveJob) publish(ctx context.Context) (jobs.Result, error) {
	if o.receipt.TrashID == "" && ctx.Err() != nil {
		return jobs.Result{}, ctx.Err()
	}
	ctx = context.WithoutCancel(ctx)
	receipt := o.receipt
	name := path.Base(receipt.Path)
	renamed := false
	err := store.Write(ctx, o.app.db.Writer, func(tx *sql.Tx) error {
		if receipt.TrashID == "" {
			if err := mutationCommitState(ctx, tx, o.task); err != nil {
				return err
			}
		} else if err := authorizeMutationDestination(ctx, o.task, receipt.Path, policy.Modify|policy.Delete); err != nil {
			return err
		}
		if err := o.verifyStage(ctx); err != nil {
			return err
		}
		parent, err := openMutationParent(o.to, receipt.Path, receipt.Parent)
		if err != nil {
			return err
		}
		defer parent.Close()
		if err := o.stage.RenameNoReplace(o.name, parent, name); err != nil {
			return err
		}
		renamed = true
		if err := errors.Join(parent.Sync(), o.stage.Sync()); err != nil {
			return err
		}
		info, err := parent.Stat(name)
		if err != nil || !mutationMovedObject(receipt.Stage, info) {
			return errors.Join(archive.ErrChanged, err)
		}
		fresh, err := openMutationParent(o.to, receipt.Path, receipt.Parent)
		if err != nil {
			return err
		}
		_ = fresh.Close()
		receipt.Published = &info
		return writeMutationReceipt(ctx, tx, o.task, receipt)
	})
	if err == nil {
		o.receipt = receipt
		return o.finished()
	}
	if renamed {
		return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
	}
	if receipt.TrashID != "" {
		return o.rollback(ctx, err)
	}
	if errors.Is(err, fs.ErrExist) {
		// Re-run destination selection to bind a decision to the current
		// collision, or allocate the next available keep-both name.
		return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
	}
	if errors.Is(err, jobs.ErrPaused) {
		return jobs.Result{}, err
	}
	return jobs.Result{}, errors.Join(err, o.abortStage(ctx))
}

func (o *archiveJob) recoverPublished(ctx context.Context) (jobs.Result, error) {
	parent, err := openMutationParent(o.to, o.receipt.Path, o.receipt.Parent)
	if err != nil {
		if o.receipt.Replace != nil {
			return o.stopBeforeReplace(ctx, err)
		}
		return jobs.Result{}, archive.ErrChanged
	}
	defer parent.Close()
	name := path.Base(o.receipt.Path)
	observed, err := parent.Stat(name)
	if err != nil || !mutationMovedObject(o.receipt.Stage, observed) {
		if o.receipt.Replace != nil {
			return o.stopBeforeReplace(ctx, archive.ErrChanged)
		}
		return jobs.Result{}, archive.ErrChanged
	}
	if err := archive.Verify(ctx, parent, name, o.data.Members, true, true); err != nil {
		return jobs.Result{Published: true, State: "failed", Reason: "published archive output changed during recovery",
			RecoverySource: o.task.Item.ToSource, RecoveryPath: o.receipt.Path}, nil
	}
	res, err := o.app.recoverMutationPublication(ctx, o.task, o.receipt, o.to, o.stage)
	if err != nil || !res.Published {
		return res, err
	}
	return o.finished()
}

func (o *archiveJob) replaceError(ctx context.Context, err error) (jobs.Result, error) {
	if errors.Is(err, jobs.ErrReconcile) {
		return jobs.Result{}, err
	}
	if mutationStop(err) {
		if errors.Is(err, jobs.ErrCanceled) {
			err = errors.Join(err, o.abortStage(context.WithoutCancel(ctx)))
		}
		return jobs.Result{}, err
	}
	if errors.Is(err, trash.ErrConflict) || errors.Is(err, trash.ErrNotFound) {
		parent, openErr := openMutationParent(o.to, o.receipt.Path, o.receipt.Parent)
		if openErr == nil {
			defer parent.Close()
			info, statErr := parent.Stat(path.Base(o.receipt.Path))
			if statErr == nil {
				return o.conflict(ctx, o.receipt.Path, info), nil
			}
		}
	}
	return jobs.Result{}, errors.Join(err, o.abortStage(context.WithoutCancel(ctx)))
}

func (o *archiveJob) stopBeforeReplace(ctx context.Context, why error) (jobs.Result, error) {
	ctx = context.WithoutCancel(ctx)
	id := o.receipt.TrashID
	if id == "" {
		entry, err := o.app.mutationVault().Reconcile(ctx, mutationTrashKey(o.task, "replace"), o.task.Actor.UserID)
		if errors.Is(err, trash.ErrNotFound) {
			if errors.Is(why, jobs.ErrPaused) {
				return jobs.Result{}, why
			}
			return jobs.Result{}, errors.Join(why, o.abortStage(ctx))
		}
		if err != nil {
			return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
		}
		id = entry.ID
	}
	o.receipt.TrashID = id
	return o.rollback(ctx, why)
}

func (o *archiveJob) rollback(ctx context.Context, why error) (jobs.Result, error) {
	if !o.receipt.ReplaceAborted {
		if !o.receipt.Rollback {
			o.receipt.Rollback = true
			if err := o.app.saveMutationReceipt(ctx, o.task, o.receipt); err != nil {
				return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
			}
		}
		err := o.app.restoreArchiveEdition(ctx, o.task, o.receipt, "replace-rollback", o.receipt.TrashID)
		if mutationTrashPending(err) {
			return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
		}
		o.receipt.ReplaceAborted = true
		if err == nil {
			o.receipt.TrashID = ""
		}
		if saveErr := o.app.saveMutationReceipt(ctx, o.task, o.receipt); saveErr != nil {
			return jobs.Result{}, errors.Join(jobs.ErrReconcile, saveErr)
		}
		o.app.log.Printf("archive %s ordinal %d replace rollback: %v", o.task.JobID, o.task.Ordinal, errors.Join(why, err))
	}
	return failedMutationReplace(o.task, o.receipt), o.discard()
}

func (o *archiveJob) abortStage(ctx context.Context) error {
	if o.receipt.StageName != "" {
		o.receipt.StageName, o.receipt.Replace = "", nil
		if err := o.app.saveMutationReceipt(ctx, o.task, o.receipt); err != nil {
			return errors.Join(jobs.ErrReconcile, err)
		}
	}
	return o.discard()
}

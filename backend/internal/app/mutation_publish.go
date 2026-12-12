package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"unicode/utf8"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"finder.local/backend/internal/trash"
	"finder.local/backend/internal/upload"
	"golang.org/x/sys/unix"
)

func (a *App) publishMutation(ctx context.Context, task jobs.Task) (jobs.Result, error) {
	item := task.Item
	disk := a.sources[item.ToSource]
	if disk == nil || item.ToPath == "/" {
		return jobs.Result{}, errForbidden
	}
	receipt, err := loadMutationReceipt(ctx, a.db.Reader, task)
	if err != nil {
		return jobs.Result{}, err
	}
	switch {
	case receipt.Published != nil:
		return mutationPublished(task, receipt)
	case receipt.Merged != nil:
		return mutationMerged(task, receipt), nil
	case receipt.Skipped:
		return jobs.Result{State: "skipped"}, a.removeMutationStage(ctx, task, receipt)
	case receipt.ReplaceAborted:
		return failedMutationReplace(task, receipt), a.removeMutationStage(ctx, task, receipt)
	case receipt.Rollback:
		return a.rollbackMutationReplace(context.WithoutCancel(ctx), task, receipt, errConflict)
	}

	stage, err := disk.OpenWriteDir(source.StageArea, ".")
	if err != nil {
		return jobs.Result{}, err
	}
	defer stage.Close()
	if receipt.StageName != "" {
		_, err := stage.Stat(receipt.StageName)
		if errors.Is(err, fs.ErrNotExist) {
			// The rename can commit before the receipt. Record its outcome
			// even when cancellation or permission changes are now pending.
			return a.recoverMutationPublication(context.WithoutCancel(ctx), task, receipt, disk, stage)
		}
		if err != nil {
			return jobs.Result{}, err
		}
	}

	if receipt.Replace == nil {
		if err := mutationCheckpoint(ctx, task); err != nil {
			return jobs.Result{}, err
		}
	}
	target := item.ToPath
	if task.Kind == "upload" && receipt.Replace == nil {
		var skipped bool
		target, skipped, err = a.uploadDestination(ctx, task, disk)
		if err != nil {
			return jobs.Result{}, err
		}
		if skipped {
			return a.skipMutation(ctx, task, receipt)
		}
	}
	if receipt.Replace != nil {
		target = receipt.Path
	}
	directory := task.Kind == "mkdir" || task.Kind == "upload" && uploadDirectory(item)
	choice := item.ConflictPolicy
	if task.Decision != nil {
		choice = task.Decision.Choice
	}
	if task.Decision != nil && choice == "skip" && receipt.Replace == nil {
		return a.skipMutation(ctx, task, receipt)
	}

	if receipt.Replace == nil {
		if err := authorizeMutationDestination(ctx, task, target, policy.Create); err != nil {
			return jobs.Result{}, err
		}
		parent, err := disk.OpenWriteDir(source.FilesArea, mutationParent(target))
		if err != nil {
			return jobs.Result{}, browseFileError(err)
		}
		defer parent.Close()
		picked, existing, collision, err := mutationTarget(parent, target, task.AutoName || choice == "keepBoth", directory)
		if err != nil {
			return jobs.Result{}, err
		}
		parentInfo, err := parent.Self()
		if err != nil {
			return jobs.Result{}, err
		}
		if !parentInfo.Identity.Known() {
			return jobs.Result{}, errWorkspaceIdentity
		}
		receipt.Path, receipt.Parent = picked, parentInfo.Identity
		if collision {
			if task.Kind == "mkdir" && item.ExistingDirectory && existing.Mode.IsDir() {
				return jobs.Result{State: "skipped"}, nil
			}
			if choice == "skip" {
				return a.skipMutation(ctx, task, receipt)
			}
			if directory && existing.Mode.IsDir() && task.Kind == "upload" && task.Decision == nil {
				return a.mergeMutationDirectory(ctx, task, disk, receipt, existing)
			}
			if choice != "replace" || task.Decision == nil || task.Decision.Fingerprint != mutationFingerprint(existing) ||
				!existing.Identity.Known() || directory || !existing.Mode.IsRegular() {
				return a.mutationCollision(ctx, task, picked, existing, directory), nil
			}
			receipt.Replace = &existing
		} else if choice == "replace" {
			return jobs.Result{}, mutationFailure(http.StatusConflict, "replacement target was removed")
		}
		if err := a.prepareMutationStage(ctx, task, stage, &receipt, directory); err != nil {
			return jobs.Result{}, err
		}
		err = store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
			if err := mutationCommitState(ctx, tx, task); err != nil {
				return err
			}
			return writeMutationReceipt(ctx, tx, task, receipt)
		})
		if err != nil {
			return jobs.Result{}, err
		}
	}

	if receipt.Replace != nil && receipt.TrashID == "" {
		var err error
		receipt, err = a.trashMutationTarget(ctx, task, disk, receipt)
		if err != nil {
			return jobs.Result{}, err
		}
	}
	return a.commitMutationPublication(ctx, task, disk, stage, receipt, directory)
}

func (a *App) skipMutation(ctx context.Context, task jobs.Task, receipt mutationReceipt) (jobs.Result, error) {
	receipt.Skipped = true
	err := store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		if err := mutationCommitState(ctx, tx, task); err != nil {
			return err
		}
		return writeMutationReceipt(ctx, tx, task, receipt)
	})
	if err != nil {
		return jobs.Result{}, err
	}
	return jobs.Result{State: "skipped"}, a.removeMutationStage(context.WithoutCancel(ctx), task, receipt)
}

func authorizeMutationDestination(ctx context.Context, task jobs.Task, canonical string, action policy.Action) error {
	if err := mutationAuthorize(ctx, task, task.Item.ToSource, path.Dir(canonical), policy.View); err != nil {
		return err
	}
	return mutationAuthorize(ctx, task, task.Item.ToSource, canonical, policy.View|action)
}

func openMutationParent(disk *source.Source, canonical string, expected source.Identity) (*source.WriteDir, error) {
	parent, err := disk.OpenWriteDir(source.FilesArea, mutationParent(canonical))
	if err != nil {
		return nil, browseFileError(err)
	}
	info, err := parent.Self()
	if err != nil || !expected.Same(info.Identity) {
		_ = parent.Close()
		return nil, errors.Join(errConflict, err)
	}
	return parent, nil
}

func (a *App) mergeMutationDirectory(ctx context.Context, task jobs.Task, disk *source.Source, receipt mutationReceipt, expected source.WriteInfo) (jobs.Result, error) {
	err := store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		if err := mutationCommitState(ctx, tx, task); err != nil {
			return err
		}
		if err := authorizeMutationDestination(ctx, task, receipt.Path, policy.Create); err != nil {
			return err
		}
		parent, err := openMutationParent(disk, receipt.Path, receipt.Parent)
		if err != nil {
			return err
		}
		defer parent.Close()
		current, err := parent.Stat(path.Base(receipt.Path))
		if err != nil || !current.Mode.IsDir() || !current.Identity.Same(expected.Identity) {
			return errConflict
		}
		receipt.Merged = &current
		return writeMutationReceipt(ctx, tx, task, receipt)
	})
	if err != nil {
		return jobs.Result{}, err
	}
	return mutationMerged(task, receipt), nil
}

func mutationMerged(task jobs.Task, receipt mutationReceipt) jobs.Result {
	item := task.Item
	item.ToPath = receipt.Path
	return jobs.Result{State: "merged", Destination: &item}
}

func (a *App) trashMutationTarget(ctx context.Context, task jobs.Task, disk *source.Source, receipt mutationReceipt) (mutationReceipt, error) {
	vault := a.mutationVault()
	durable := context.WithoutCancel(ctx)
	key := mutationTrashKey(task, "replace")
	var entry trash.Entry
	var err error
	stopped := mutationCheckpoint(ctx, task)
	if stopped != nil {
		entry, err = vault.Reconcile(durable, key, task.Actor.UserID)
		if errors.Is(err, trash.ErrNotFound) {
			receipt.Replace = nil
			if saveErr := a.saveMutationReceipt(durable, task, receipt); saveErr != nil {
				return receipt, errors.Join(jobs.ErrReconcile, saveErr)
			}
			return receipt, stopped
		}
	} else {
		parent, openErr := openMutationParent(disk, receipt.Path, receipt.Parent)
		if openErr != nil {
			// A prior rename may have vaulted the old target even if the
			// visible parent has since disappeared.
			entry, err = vault.Reconcile(durable, key, task.Actor.UserID)
			if errors.Is(err, trash.ErrNotFound) {
				return receipt, mutationFailure(http.StatusConflict, "replacement parent changed")
			}
		} else {
			info, infoErr := parent.Self()
			_ = parent.Close()
			if infoErr != nil {
				return receipt, infoErr
			}
			entry, err = vault.Put(durable, trash.PutRequest{
				Key: key, OwnerID: task.Actor.UserID, Source: task.Item.ToSource, Path: receipt.Path,
				Expected: receipt.Replace, ExpectedParent: &info,
				Authorize: func(target string, action policy.Action) error {
					if err := mutationCommitState(durable, a.db.Reader, task); err != nil {
						return err
					}
					return authorizeMutationDestination(durable, task, target, action|policy.Create|policy.Modify)
				},
			})
		}
	}
	if mutationStop(err) {
		receipt.Replace = nil
		if saveErr := a.saveMutationReceipt(durable, task, receipt); saveErr != nil {
			return receipt, errors.Join(jobs.ErrReconcile, saveErr)
		}
		return receipt, err
	}
	if mutationTrashPending(err) {
		return receipt, errors.Join(jobs.ErrReconcile, err)
	}
	if err != nil {
		receipt.Replace = nil
		if saveErr := a.saveMutationReceipt(durable, task, receipt); saveErr != nil {
			return receipt, errors.Join(jobs.ErrReconcile, saveErr)
		}
		return receipt, err
	}
	receipt.TrashID = entry.ID
	if err := a.saveMutationReceipt(durable, task, receipt); err != nil {
		return receipt, errors.Join(jobs.ErrReconcile, err)
	}
	return receipt, nil
}

func (a *App) commitMutationPublication(ctx context.Context, task jobs.Task, disk *source.Source, stage *source.WriteDir,
	receipt mutationReceipt, directory bool) (jobs.Result, error) {
	if receipt.TrashID == "" && ctx.Err() != nil {
		return jobs.Result{}, ctx.Err()
	}
	ctx = context.WithoutCancel(ctx)
	renamed := false
	err := store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		action := policy.Create
		if receipt.TrashID != "" {
			action |= policy.Modify | policy.Delete
		} else if err := mutationCommitState(ctx, tx, task); err != nil {
			return err
		}
		if err := authorizeMutationDestination(ctx, task, receipt.Path, action); err != nil {
			return err
		}
		fresh, err := openMutationParent(disk, receipt.Path, receipt.Parent)
		if err != nil {
			return err
		}
		defer fresh.Close()
		staged, err := stage.Stat(receipt.StageName)
		if err != nil || !sameMutationRevision(receipt.Stage, staged) {
			return errors.Join(upload.ErrPrefix, err)
		}
		if err := stage.RenameNoReplace(receipt.StageName, fresh, path.Base(receipt.Path)); err != nil {
			return err
		}
		renamed = true
		if err := errors.Join(fresh.Sync(), stage.Sync()); err != nil {
			return err
		}
		info, err := fresh.Stat(path.Base(receipt.Path))
		if err != nil || !mutationMovedObject(receipt.Stage, info) {
			return errors.Join(upload.ErrPrefix, err)
		}
		canonical, err := openMutationParent(disk, receipt.Path, receipt.Parent)
		if err != nil {
			return err
		}
		_ = canonical.Close()
		receipt.Published = &info
		return writeMutationReceipt(ctx, tx, task, receipt)
	})
	if err == nil {
		return mutationPublished(task, receipt)
	}
	if renamed {
		return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
	}
	if receipt.TrashID != "" {
		return a.rollbackMutationReplace(ctx, task, receipt, err)
	}
	if errors.Is(err, unix.EEXIST) {
		parent, openErr := openMutationParent(disk, receipt.Path, receipt.Parent)
		if openErr == nil {
			defer parent.Close()
			current, statErr := parent.Stat(path.Base(receipt.Path))
			if statErr == nil {
				// Let auto-name retry the candidate instead of prompting on
				// a name claimed by an external process in the meantime.
				if task.AutoName || task.Item.ConflictPolicy == "keepBoth" ||
					task.Decision != nil && task.Decision.Choice == "keepBoth" {
					return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
				}
				return a.mutationCollision(ctx, task, receipt.Path, current, directory), nil
			}
		}
	}
	return jobs.Result{}, err
}

func mutationTarget(parent *source.WriteDir, original string, autoName, directory bool) (string, source.WriteInfo, bool, error) {
	for index := 0; index < 1000; index++ {
		candidate := original
		if index != 0 {
			base := path.Base(original)
			ext := path.Ext(base)
			if directory || ext == base || len(ext) > 64 {
				ext = ""
			}
			stem := strings.TrimSuffix(base, ext)
			suffix := fmt.Sprintf(" (%d)%s", index, ext)
			if limit := 255 - len(suffix); len(stem) > limit {
				stem = stem[:limit]
				for !utf8.ValidString(stem) {
					stem = stem[:len(stem)-1]
				}
			}
			candidate = path.Join(path.Dir(original), stem+suffix)
		}
		info, err := parent.Stat(path.Base(candidate))
		if errors.Is(err, fs.ErrNotExist) {
			return candidate, info, false, nil
		}
		if err != nil {
			return "", info, false, err
		}
		if !autoName {
			return candidate, info, true, nil
		}
	}
	return "", source.WriteInfo{}, false, mutationFailure(http.StatusConflict, "no unused destination name")
}

func (a *App) mutationCollision(ctx context.Context, task jobs.Task, target string, info source.WriteInfo, directory bool) jobs.Result {
	kind := "file"
	switch {
	case info.Mode.IsDir():
		kind = "directory"
	case !info.Mode.IsRegular():
		kind = "other"
	}
	choices := []string{"skip", "keepBoth"}
	if !directory && info.Mode.IsRegular() && info.Identity.Known() &&
		authorizeMutationDestination(ctx, task, target, policy.Create|policy.Modify|policy.Delete) == nil {
		choices = append(choices, "replace")
	}
	return jobs.Result{Conflict: &jobs.Conflict{
		Source: task.Item.ToSource, Path: target, TargetKind: kind,
		Choices: choices, Fingerprint: mutationFingerprint(info), Class: "mutation/" + kind,
	}}
}

func (a *App) prepareMutationStage(ctx context.Context, task jobs.Task, stage *source.WriteDir, receipt *mutationReceipt, directory bool) error {
	uploaded := task.Kind == "upload" && !directory
	var verified source.WriteInfo
	if uploaded {
		state, blocks, err := a.mutationUploadData(ctx, task)
		if err != nil {
			return err
		}
		if !state.ready || !state.identity.Known() {
			return jobs.ErrWaitingInput
		}
		name := uploadStageName(task.JobID, task.Ordinal)
		verified, err = verifyUploadFile(ctx, stage, name, state, blocks)
		if err != nil {
			return err
		}
		receipt.StageName = name
	}
	if receipt.StageName == "" {
		receipt.StageName = mutationStageName(task)
		if directory {
			if err := stage.Mkdir(receipt.StageName, 0755); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
		} else {
			file, err := stage.Create(receipt.StageName, 0644)
			if err == nil {
				err = errors.Join(file.Sync(), file.Close())
			}
			if err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
		}
	}
	info, err := stage.Stat(receipt.StageName)
	if err != nil {
		return err
	}
	if !info.Identity.Known() || receipt.Stage.Identity.Known() && !sameMutationRevision(receipt.Stage, info) {
		return upload.ErrPrefix
	}
	if directory {
		if !info.Mode.IsDir() {
			return upload.ErrPrefix
		}
		child, err := stage.OpenDir(receipt.StageName)
		if err != nil {
			return err
		}
		names, readErr := child.ReadNames()
		err = errors.Join(readErr, child.Sync(), child.Close())
		if err != nil || len(names) != 0 {
			return errors.Join(upload.ErrPrefix, err)
		}
	} else if !info.Mode.IsRegular() || info.Links != 1 ||
		uploaded && !sameMutationRevision(verified, info) || !uploaded && info.Size != 0 {
		return upload.ErrPrefix
	}
	if err := stage.Sync(); err != nil {
		return err
	}
	receipt.Stage = info
	return nil
}

func (a *App) mutationUploadData(ctx context.Context, task jobs.Task) (uploadState, []upload.Chunk, error) {
	tx, err := a.db.Reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return uploadState{}, nil, err
	}
	defer tx.Rollback()
	state, err := readUploadState(ctx, tx, task.JobID, task.Ordinal)
	if err != nil {
		return state, nil, err
	}
	blocks, err := uploadReceipts(ctx, tx, task.JobID, task.Ordinal)
	return state, blocks, err
}

func mutationMovedObject(from, to source.WriteInfo) bool {
	// Renaming changes ctime. Check the incarnation and the attributes
	// that publication preserves; recovery rehashes any uploaded bytes.
	return from.Identity.Same(to.Identity) && from.Mode == to.Mode && from.Size == to.Size &&
		from.Links == to.Links && from.Modified.Equal(to.Modified)
}

func (a *App) recoverMutationPublication(ctx context.Context, task jobs.Task, receipt mutationReceipt, disk *source.Source, stage *source.WriteDir) (jobs.Result, error) {
	parent, err := openMutationParent(disk, receipt.Path, receipt.Parent)
	if err != nil {
		return jobs.Result{}, mutationFailure(http.StatusConflict, "published destination parent changed")
	}
	defer parent.Close()
	info, err := parent.Stat(path.Base(receipt.Path))
	if err != nil || !mutationMovedObject(receipt.Stage, info) {
		return jobs.Result{}, mutationFailure(http.StatusConflict, "published destination no longer matches the staged object")
	}
	if task.Kind == "upload" && info.Mode.IsRegular() {
		state, blocks, err := a.mutationUploadData(ctx, task)
		if err != nil {
			return jobs.Result{}, err
		}
		verified, err := verifyUploadFile(ctx, parent, path.Base(receipt.Path), state, blocks)
		if err != nil || !sameMutationRevision(info, verified) {
			return jobs.Result{}, errors.Join(upload.ErrPrefix, err)
		}
	}
	if err := errors.Join(parent.Sync(), stage.Sync()); err != nil {
		return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
	}
	receipt.Published = &info
	if err := a.saveMutationReceipt(ctx, task, receipt); err != nil {
		return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
	}
	return mutationPublished(task, receipt)
}

func mutationPublished(task jobs.Task, receipt mutationReceipt) (jobs.Result, error) {
	destination := task.Item
	destination.ToPath = receipt.Path
	raw, err := json.Marshal(receipt)
	if err != nil {
		return jobs.Result{}, err
	}
	size := int64(0)
	if receipt.Published.Mode.IsRegular() {
		size = receipt.Published.Size
	}
	return jobs.Result{Copied: size, Published: true, Destination: &destination,
		Undo: &jobs.UndoStep{Kind: task.Kind, Item: destination, Data: raw}}, nil
}

func (a *App) removeMutationStage(ctx context.Context, task jobs.Task, receipt mutationReceipt) error {
	if receipt.StageName == "" && task.Kind == "upload" && (task.Item.Directory == nil || !*task.Item.Directory) {
		state, _, err := a.mutationUploadData(ctx, task)
		if err != nil {
			return err
		}
		receipt.StageName = uploadStageName(task.JobID, task.Ordinal)
		receipt.Stage.Identity = state.identity
	}
	if receipt.StageName == "" {
		return nil
	}
	return removeUnpublishedStage(a.sources[task.Item.ToSource], receipt.StageName, receipt.Stage.Identity, -1)
}

func (a *App) mutationVault() trash.Service {
	return trash.Service{DB: a.db, Sources: a.sources, Now: a.clock}
}

func mutationTrashKey(task jobs.Task, purpose string) trash.Key {
	return trash.Key{JobID: task.JobID, Ordinal: task.Ordinal, Purpose: purpose}
}

func (a *App) rollbackMutationReplace(ctx context.Context, task jobs.Task, receipt mutationReceipt, why error) (jobs.Result, error) {
	if !receipt.Rollback {
		receipt.Rollback = true
		if err := a.saveMutationReceipt(ctx, task, receipt); err != nil {
			return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
		}
	}
	vault := a.mutationVault()
	_, err := vault.Restore(ctx, trash.RestoreRequest{
		Key: mutationTrashKey(task, "replace-rollback"), OwnerID: task.Actor.UserID, TrashID: receipt.TrashID, ToPath: receipt.Path,
		ExpectedParent: &source.WriteInfo{Identity: receipt.Parent, Mode: fs.ModeDir},
		Authorize: func(target string, action policy.Action) error {
			parent, err := openMutationParent(a.sources[task.Item.ToSource], target, receipt.Parent)
			if err != nil {
				return err
			}
			_ = parent.Close()
			return authorizeMutationDestination(ctx, task, target, action)
		},
	})
	if mutationTrashPending(err) {
		return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
	}
	receipt.ReplaceAborted = true
	if err == nil {
		receipt.TrashID = ""
	}
	if err := a.saveMutationReceipt(ctx, task, receipt); err != nil {
		return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
	}
	a.log.Printf("mutation %s ordinal %d replace rollback: %v", task.JobID, task.Ordinal, errors.Join(why, err))
	if err := a.removeMutationStage(ctx, task, receipt); err != nil {
		a.log.Printf("mutation %s ordinal %d discard stage: %v", task.JobID, task.Ordinal, err)
	}
	return failedMutationReplace(task, receipt), nil
}

func failedMutationReplace(task jobs.Task, receipt mutationReceipt) jobs.Result {
	reason := "publication failed; previous destination restored"
	if receipt.TrashID != "" {
		reason = "publication failed; previous destination is available in Trash"
	}
	return jobs.Result{State: "failed", Reason: reason, RecoverySource: task.Item.ToSource, RecoveryPath: receipt.Path}
}

func mutationTrashPending(err error) bool {
	return errors.Is(err, trash.ErrUncertain) || errors.Is(err, trash.ErrPending)
}

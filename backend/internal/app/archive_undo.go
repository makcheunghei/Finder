package app

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"path"

	"finder.local/backend/internal/archive"
	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/trash"
)

type archiveUndoRef struct {
	JobID   string `json:"jobId"`
	Ordinal int64  `json:"ordinal"`
	// This field also reserves the displaced edition against Trash cleanup
	// while an Undo is queued or running.
	TrashID string `json:"trashId,omitempty"`
}

func (a *App) undoArchive(ctx context.Context, task jobs.Task) (jobs.Result, error) {
	task.Item = task.Undo.Item
	item := task.Item
	disk := a.sources[item.ToSource]
	if disk == nil || disk.ReadOnly || !archivePath(item.ToPath, false) {
		return jobs.Result{}, errForbidden
	}
	receipt, err := loadMutationReceipt(ctx, a.db.Reader, task)
	if err != nil || receipt.UndoDone {
		return jobs.Result{Published: receipt.UndoDone}, err
	}
	var ref archiveUndoRef
	if err := json.Unmarshal(task.Undo.Data, &ref); err != nil {
		return jobs.Result{}, err
	}
	original, err := loadMutationReceipt(ctx, a.db.Reader, jobs.Task{JobID: ref.JobID, Ordinal: ref.Ordinal})
	if err != nil {
		return jobs.Result{}, err
	}
	if original.Published == nil || !original.Published.Identity.Known() || !original.Parent.Known() ||
		original.Path != item.ToPath || original.TrashID != ref.TrashID {
		return jobs.Result{}, archive.ErrChanged
	}
	durable := context.WithoutCancel(ctx)
	if receipt.TrashID == "" {
		data, err := readArchiveStage(ctx, a.db.Reader, ref.JobID, ref.Ordinal)
		if err != nil || len(data.Members) == 0 {
			return jobs.Result{}, errors.Join(archive.ErrChanged, err)
		}
		removed, err := a.vaultArchiveOutput(ctx, task, disk, original, data.Members)
		if err != nil {
			return jobs.Result{}, err
		}
		receipt.TrashID = removed.ID
		// A live writer may have changed a descendant between verification
		// and the rename. Verify the vaulted edition before restoring its
		// predecessor, and journal the direction before the next rename.
		vault, err := disk.OpenWriteDir(source.TrashArea, ".")
		if err != nil {
			return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
		}
		err = archive.Verify(durable, vault, removed.ID, data.Members, true, true)
		_ = vault.Close()
		receipt.Rollback = err != nil
		if err := a.saveMutationReceipt(durable, task, receipt); err != nil {
			return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
		}
	}
	if !receipt.Rollback && original.TrashID != "" {
		err := a.restoreArchiveEdition(durable, task, original, "undo-previous-edition", original.TrashID)
		if mutationTrashPending(err) {
			return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
		}
		if err != nil {
			receipt.Rollback = true
			if err := a.saveMutationReceipt(durable, task, receipt); err != nil {
				return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
			}
		}
	}
	if receipt.Rollback {
		err := a.restoreArchiveEdition(durable, task, original, "undo-return-publication", receipt.TrashID)
		if mutationTrashPending(err) {
			return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
		}
		reason := "archive Undo stopped and returned the output to its original path"
		if err != nil {
			reason = "archive Undo stopped and the output is available in Trash"
		}
		return jobs.Result{State: "failed", Published: true, Reason: reason,
			RecoverySource: item.ToSource, RecoveryPath: item.ToPath}, nil
	}
	receipt.UndoDone = true
	if err := a.saveMutationReceipt(durable, task, receipt); err != nil {
		return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
	}
	return jobs.Result{Published: true}, nil
}

func (a *App) vaultArchiveOutput(ctx context.Context, task jobs.Task, disk *source.Source, original mutationReceipt, members []archive.Member) (trash.Entry, error) {
	vault := a.mutationVault()
	key := mutationTrashKey(task, "undo-publication")
	durable := context.WithoutCancel(ctx)
	entry, err := vault.Reconcile(durable, key, task.Actor.UserID)
	if mutationTrashPending(err) {
		return trash.Entry{}, errors.Join(jobs.ErrReconcile, err)
	}
	if !errors.Is(err, trash.ErrNotFound) {
		return entry, err
	}
	if err := mutationCheckpoint(ctx, task); err != nil {
		return trash.Entry{}, err
	}
	item := task.Item
	action := policy.Delete
	if original.TrashID != "" {
		old, err := vault.Lookup(ctx, task.Actor.UserID, original.TrashID)
		if err != nil || old.Source != item.ToSource || old.OriginalPath != item.ToPath {
			return trash.Entry{}, errors.Join(archive.ErrChanged, err)
		}
		action |= policy.Modify | policy.Create
	}
	if err := authorizeMutationDestination(ctx, task, item.ToPath, action); err != nil {
		return trash.Entry{}, err
	}
	parent, err := openMutationParent(disk, item.ToPath, original.Parent)
	if err != nil {
		return trash.Entry{}, errors.Join(archive.ErrChanged, err)
	}
	defer parent.Close()
	name := path.Base(item.ToPath)
	info, err := parent.Stat(name)
	if err != nil || !sameMutationRevision(*original.Published, info) {
		return trash.Entry{}, errors.Join(archive.ErrChanged, err)
	}
	if err := archive.Verify(ctx, parent, name, members, true, false); err != nil {
		return trash.Entry{}, err
	}
	entry, err = vault.Put(durable, trash.PutRequest{
		Key: key, OwnerID: task.Actor.UserID, Source: item.ToSource, Path: item.ToPath,
		Expected: &info, ExpectedParent: &source.WriteInfo{Identity: original.Parent, Mode: fs.ModeDir},
		Authorize: func(target string, step policy.Action) error {
			if !archiveWithin(target, item.ToPath) {
				return errConflict
			}
			if err := mutationCommitState(durable, a.db.Reader, task); err != nil {
				return err
			}
			if target == item.ToPath {
				step |= action
			}
			return authorizeMutationDestination(durable, task, target, step)
		},
	})
	if mutationTrashPending(err) {
		return trash.Entry{}, errors.Join(jobs.ErrReconcile, err)
	}
	return entry, err
}

func (a *App) restoreArchiveEdition(ctx context.Context, task jobs.Task, original mutationReceipt, purpose, id string) error {
	_, err := a.mutationVault().Restore(ctx, trash.RestoreRequest{
		Key: mutationTrashKey(task, purpose), OwnerID: task.Actor.UserID, TrashID: id, ToPath: original.Path,
		ExpectedParent: &source.WriteInfo{Identity: original.Parent, Mode: fs.ModeDir},
		Authorize: func(target string, action policy.Action) error {
			if !archiveWithin(target, original.Path) {
				return errConflict
			}
			return authorizeMutationDestination(ctx, task, target, action)
		},
	})
	return err
}

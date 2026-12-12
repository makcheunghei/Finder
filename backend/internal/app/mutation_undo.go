package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"path"
	"slices"
	"strconv"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"finder.local/backend/internal/trash"
)

func (a *App) undoMutation(ctx context.Context, task jobs.Task) (jobs.Result, error) {
	task.Item = task.Undo.Item
	switch task.Undo.Kind {
	case "tag", "pin", "unpin", "shortcut":
		return jobs.Result{}, a.undoLibraryMutation(ctx, task)
	case "create", "mkdir", "upload":
		return a.undoPublishedMutation(ctx, task)
	default:
		return jobs.Result{}, mutationFailure(http.StatusBadRequest, "unsupported mutation undo")
	}
}

func (a *App) undoLibraryMutation(ctx context.Context, task jobs.Task) error {
	var original mutationMarkReceipt
	if err := json.Unmarshal(task.Undo.Data, &original); err != nil {
		return err
	}
	return store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		receipt, err := loadMutationReceipt(ctx, tx, task)
		if err != nil || receipt.UndoDone {
			return err
		}
		if err := mutationCommitState(ctx, tx, task); err != nil {
			return err
		}
		if err := authorizeMutationMark(ctx, task, task.Undo.Kind); err != nil {
			return err
		}
		info, err := a.workspaceStat(task.Item.FromSource, task.Item.FromPath)
		if err != nil || strconv.FormatUint(info.Identity.Inode, 10) != original.Inode ||
			workspaceGeneration(info.Identity) != original.Generation || original.Generation == "" {
			return errConflict
		}
		current, err := readMutationMark(ctx, tx, task, original.Inode, original.Generation)
		if err != nil {
			return err
		}
		switch task.Undo.Kind {
		case "pin", "unpin":
			if current.Favorite != original.After.Favorite {
				return errConflict
			}
			current.Favorite = original.Before.Favorite
		case "shortcut":
			if current.Alias != original.After.Alias {
				return errConflict
			}
			current.Alias = original.Before.Alias
		case "tag":
			tag := task.Item.Tag
			if slices.Contains(current.Tags, tag) != slices.Contains(original.After.Tags, tag) {
				return errConflict
			}
			enabled := slices.Contains(original.Before.Tags, tag)
			task.Kind, task.Item.Enabled = "tag", &enabled
			current, err = changeMutationMark(task, current)
			if err != nil {
				return err
			}
		}
		live, err := a.workspaceStat(task.Item.FromSource, task.Item.FromPath)
		if err != nil || !info.Identity.Same(live.Identity) {
			return errConflict
		}
		if err := writeMutationMark(ctx, tx, task, original.Inode, original.Generation, current); err != nil {
			return err
		}
		receipt.UndoDone = true
		return writeMutationReceipt(ctx, tx, task, receipt)
	})
}

func (a *App) undoPublishedMutation(ctx context.Context, task jobs.Task) (jobs.Result, error) {
	receipt, err := loadMutationReceipt(ctx, a.db.Reader, task)
	if err != nil {
		return jobs.Result{}, err
	}
	if receipt.UndoDone {
		return jobs.Result{Published: true}, nil
	}
	var original mutationReceipt
	if err := json.Unmarshal(task.Undo.Data, &original); err != nil {
		return jobs.Result{}, err
	}
	item := task.Item
	if original.Published == nil || !original.Published.Identity.Known() ||
		original.Path != item.ToPath || item.ToPath == "/" {
		return jobs.Result{}, errConflict
	}
	disk := a.sources[item.ToSource]
	if disk == nil {
		return jobs.Result{}, errForbidden
	}

	action := policy.Delete
	if original.TrashID != "" {
		action |= policy.Create | policy.Modify
	}
	if receipt.UndoExpected == nil {
		if err := mutationCheckpoint(ctx, task); err != nil {
			return jobs.Result{}, err
		}
		if err := authorizeMutationDestination(ctx, task, item.ToPath, action); err != nil {
			return jobs.Result{}, err
		}
		parent, err := openMutationParent(disk, item.ToPath, original.Parent)
		if err != nil {
			return jobs.Result{}, err
		}
		expected, err := undoDestination(parent, path.Base(item.ToPath), *original.Published)
		_ = parent.Close()
		if err != nil {
			return jobs.Result{}, err
		}
		receipt.UndoExpected = &expected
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

	vault := a.mutationVault()
	durable := context.WithoutCancel(ctx)
	key := mutationTrashKey(task, "undo-publication")
	// Keep the removed edition in Trash. Replaying its key lets Undo
	// finish the second step even after the first rename left the path empty.
	if receipt.TrashID == "" {
		var entry trash.Entry
		stop := mutationCheckpoint(ctx, task)
		if stop != nil {
			entry, err = vault.Reconcile(durable, key, task.Actor.UserID)
			if errors.Is(err, trash.ErrNotFound) {
				return jobs.Result{}, stop
			}
		} else {
			entry, err = vault.Put(durable, trash.PutRequest{
				Key: key, OwnerID: task.Actor.UserID, Source: item.ToSource,
				Path: item.ToPath, Expected: receipt.UndoExpected,
				ExpectedParent: &source.WriteInfo{Identity: original.Parent, Mode: fs.ModeDir},
				Authorize: func(target string, step policy.Action) error {
					if target != item.ToPath {
						return errConflict
					}
					if err := mutationCommitState(durable, a.db.Reader, task); err != nil {
						return err
					}
					return authorizeMutationDestination(durable, task, target, action|step)
				},
			})
		}
		if mutationTrashPending(err) {
			return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
		}
		if err != nil {
			return jobs.Result{}, err
		}
		receipt.TrashID = entry.ID
		if err := a.saveMutationReceipt(durable, task, receipt); err != nil {
			return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
		}
	}
	if original.TrashID != "" {
		_, err := vault.Restore(durable, trash.RestoreRequest{
			Key: mutationTrashKey(task, "undo-previous-edition"), OwnerID: task.Actor.UserID, TrashID: original.TrashID, ToPath: item.ToPath,
			ExpectedParent: &source.WriteInfo{Identity: original.Parent, Mode: fs.ModeDir},
			Authorize: func(target string, action policy.Action) error {
				if target != item.ToPath {
					return errConflict
				}
				parent, err := openMutationParent(disk, target, original.Parent)
				if err != nil {
					return err
				}
				_ = parent.Close()
				return authorizeMutationDestination(durable, task, target, action)
			},
		})
		if mutationTrashPending(err) {
			return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
		}
		if err != nil {
			return jobs.Result{State: "failed", Published: true, Reason: "Undo could not restore the previous destination; both editions are available in Trash",
				RecoverySource: item.ToSource, RecoveryPath: item.ToPath}, nil
		}
	}
	receipt.UndoDone = true
	if err := a.saveMutationReceipt(durable, task, receipt); err != nil {
		return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
	}
	return jobs.Result{Published: true}, nil
}

func undoDestination(parent *source.WriteDir, name string, expected source.WriteInfo) (source.WriteInfo, error) {
	info, err := parent.Stat(name)
	if err != nil {
		return source.WriteInfo{}, errConflict
	}
	if !expected.Mode.IsDir() {
		if !sameMutationRevision(expected, info) {
			return source.WriteInfo{}, errConflict
		}
		return info, nil
	}
	// Reversing the directory's children changes its revision. Undo may
	// remove the same directory incarnation only when it is again empty.
	if !info.Mode.IsDir() || info.Mode != expected.Mode || !info.Identity.Same(expected.Identity) {
		return source.WriteInfo{}, errConflict
	}
	child, err := parent.OpenDir(name)
	if err != nil {
		return source.WriteInfo{}, err
	}
	defer child.Close()
	names, err := child.ReadNames()
	if err != nil {
		return source.WriteInfo{}, err
	}
	if len(names) != 0 {
		return source.WriteInfo{}, mutationFailure(http.StatusConflict, "created folder is no longer empty")
	}
	after, err := child.Self()
	if err != nil || !sameMutationRevision(info, after) {
		return source.WriteInfo{}, errConflict
	}
	return info, nil
}

package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/trash"
)

func (a *App) trashService() trash.Service {
	return trash.Service{DB: a.db, Sources: a.sources, Now: a.clock}
}

func (a *App) prepareTrashPins(ctx context.Context, tx *sql.Tx, jobID string, items []jobs.Item) error {
	for ordinal, item := range items {
		pin, err := trash.Capture(a.sources[item.FromSource], item.FromPath)
		var captured *trash.Pin
		switch {
		case err == nil:
			captured = &pin
		case errors.Is(err, trash.ErrNotFound):
			// An absent name at submission cannot become a later target.
		case errors.Is(err, trash.ErrForbidden):
			return errForbidden
		default:
			return err
		}
		raw, err := json.Marshal(captured)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO finder_trash_pins(job_id,ordinal,pin) VALUES(?,?,?)`,
			jobID, ordinal, string(raw)); err != nil {
			return err
		}
	}
	return nil
}

// prepareTrashJob derives restore paths from the owned vault row. Client-scope
// paths are translated once, before being persisted as a canonical job item.
func (a *App) prepareTrashJob(ctx context.Context, tx *sql.Tx, who policy.Principal, kind string, items []jobs.Item) ([]jobs.Item, error) {
	if kind != "restore" {
		return items, nil
	}
	acl, err := a.policy.Snapshot(ctx, who)
	if err != nil {
		return nil, err
	}
	prepared := make([]jobs.Item, 0, len(items))
	for _, item := range items {
		entry, err := trash.Lookup(ctx, tx, who.UserID, item.TrashID)
		if errors.Is(err, trash.ErrNotFound) {
			return nil, errNotFound
		}
		if err != nil {
			return nil, err
		}
		if item.ToSource != "" && item.ToSource != entry.Source {
			return nil, errForbidden
		}
		item.FromSource, item.FromPath = entry.Source, entry.OriginalPath
		item.ToSource = entry.Source
		if item.ToPath == "" {
			item.ToPath = entry.OriginalPath
		} else {
			canonical, err := acl.Resolve(entry.Source, item.ToPath, policy.Create)
			if errors.Is(err, policy.ErrDenied) {
				return nil, errForbidden
			}
			if err != nil {
				return nil, err
			}
			item.ToPath = canonical
		}
		prepared = append(prepared, item)
	}
	return prepared, nil
}

type trashUndo struct {
	trash.Pin
	ReplacedID string
}

func (a *App) executeTrash(ctx context.Context, task jobs.Task) (jobs.Result, error) {
	svc := a.trashService()
	key := trash.Key{JobID: task.JobID, Ordinal: task.Ordinal, Purpose: task.Kind}
	authorize := func(name string, action policy.Action) error {
		if task.Authorize != nil {
			return task.Authorize(ctx, task.Item.FromSource, name, action)
		}
		acl, err := a.policy.Snapshot(ctx, task.Actor)
		if err != nil {
			return err
		}
		if !jobPathAllowed(acl, task.Item.FromSource, name, action) {
			return policy.ErrDenied
		}
		return nil
	}

	var stop error
	if task.Canceling {
		stop = jobs.ErrCanceled
	} else if task.Checkpoint != nil {
		stop = task.Checkpoint(ctx, jobs.Progress{})
	}
	if stop != nil {
		return a.stopTrash(ctx, task, key, stop)
	}

	switch task.Kind {
	case "trash":
		undo, err := a.trashPin(ctx, task)
		if err != nil {
			return trashJobError(err)
		}
		if undo.ReplacedID != "" {
			// Verify the previous edition still belongs to this owner before
			// starting undo. Once the new edition has been vaulted, recover
			// the second step by its independent receipt.
			_, err := svc.Receipt(ctx, key, task.Actor.UserID)
			if errors.Is(err, trash.ErrNotFound) {
				if _, err := svc.Lookup(ctx, task.Actor.UserID, undo.ReplacedID); err != nil {
					return trashJobError(err)
				}
				if err := authorize(task.Item.FromPath, policy.View|policy.Create|policy.Modify); err != nil {
					return trashJobError(err)
				}
			}
		}
		entry, err := svc.Put(ctx, trash.PutRequest{
			Key: key, OwnerID: task.Actor.UserID, Source: task.Item.FromSource, Path: task.Item.FromPath,
			Expected: &undo.Object, ExpectedParent: &undo.Parent, Authorize: authorize,
		})
		if err != nil {
			return trashJobError(err)
		}
		if undo.ReplacedID != "" {
			err := a.returnDisplacedEdition(ctx, task, key, undo, authorize)
			if err != nil {
				if errors.Is(err, trash.ErrPending) {
					return trashJobError(err)
				}
				return partialTrashUndo(), nil
			}
		}
		return trashPutResult(entry), nil

	case "restore":
		choice, fingerprint := task.Item.ConflictPolicy, ""
		if task.Decision != nil {
			choice, fingerprint = task.Decision.Choice, task.Decision.Fingerprint
		}
		entry, err := svc.Restore(ctx, trash.RestoreRequest{
			Key: key, OwnerID: task.Actor.UserID, TrashID: task.Item.TrashID, ToPath: task.Item.ToPath,
			Choice: choice, Fingerprint: fingerprint, Authorize: authorize,
		})
		if err != nil {
			return trashJobError(err)
		}
		return trashRestoreResult(task, entry)

	default:
		return jobs.Result{}, &jobs.Failure{Code: http.StatusBadRequest, Reason: "unsupported trash action"}
	}
}

func (a *App) returnDisplacedEdition(ctx context.Context, task jobs.Task, key trash.Key, undo trashUndo,
	authorize func(string, policy.Action) error,
) error {
	key.Purpose = "restore-previous-edition"
	_, err := a.trashService().Restore(ctx, trash.RestoreRequest{
		Key: key, OwnerID: task.Actor.UserID, TrashID: undo.ReplacedID, ToPath: task.Item.FromPath,
		ExpectedParent: &undo.Parent, Authorize: authorize,
	})
	return err
}

func partialTrashUndo() jobs.Result {
	return jobs.Result{Published: true, State: "failed",
		Reason: "undo preserved the restored item in Trash but could not return the previous edition"}
}

func (a *App) trashPin(ctx context.Context, task jobs.Task) (trashUndo, error) {
	var pin *trashUndo
	if task.Undo != nil {
		if err := json.Unmarshal(task.Undo.Data, &pin); err != nil {
			return trashUndo{}, trash.ErrUncertain
		}
	} else {
		var raw string
		err := a.db.Reader.QueryRowContext(ctx, `SELECT pin FROM finder_trash_pins WHERE job_id=? AND ordinal=?`,
			task.JobID, task.Ordinal).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return trashUndo{}, trash.ErrUncertain
		}
		if err != nil {
			return trashUndo{}, err
		}
		if err := json.Unmarshal([]byte(raw), &pin); err != nil {
			return trashUndo{}, err
		}
	}
	if pin == nil {
		return trashUndo{}, trash.ErrNotFound
	}
	if pin.Object.Identity.Inode == 0 || pin.Parent.Identity.Inode == 0 {
		return trashUndo{}, trash.ErrUncertain
	}
	return *pin, nil
}

func trashPutResult(entry trash.Entry) jobs.Result {
	return jobs.Result{Published: true, Undo: &jobs.UndoStep{
		Kind: "restore", Item: jobs.Item{
			FromSource: entry.Source, FromPath: entry.OriginalPath,
			ToSource: entry.Source, ToPath: entry.OriginalPath, Options: jobs.Options{TrashID: entry.ID},
		},
	}}
}

func trashRestoreResult(task jobs.Task, entry trash.Entry) (jobs.Result, error) {
	if entry.Skipped {
		return jobs.Result{State: "skipped"}, nil
	}
	reversal, err := json.Marshal(trashUndo{
		Pin: trash.Pin{Object: entry.Metadata, Parent: entry.Parent}, ReplacedID: entry.ReplacedID,
	})
	if err != nil {
		return jobs.Result{}, err
	}
	target := task.Item
	target.ToSource, target.ToPath = entry.Source, entry.Path
	return jobs.Result{Published: true, Destination: &target, Undo: &jobs.UndoStep{
		Kind: "trash", Item: jobs.Item{FromSource: entry.Source, FromPath: entry.Path}, Data: reversal,
	}}, nil
}

func (a *App) stopTrash(ctx context.Context, task jobs.Task, key trash.Key, stop error) (jobs.Result, error) {
	if !errors.Is(stop, jobs.ErrPaused) && !errors.Is(stop, jobs.ErrCanceled) {
		return jobs.Result{}, stop
	}
	ctx = context.WithoutCancel(ctx)
	svc := a.trashService()
	entry, err := svc.Reconcile(ctx, key, task.Actor.UserID)
	if err == nil {
		if task.Kind == "restore" {
			return trashRestoreResult(task, entry)
		}
		if task.Undo != nil {
			undo, err := a.trashPin(ctx, task)
			if err != nil {
				return trashJobError(err)
			}
			if undo.ReplacedID != "" {
				key.Purpose = "restore-previous-edition"
				if _, err := svc.Reconcile(ctx, key, task.Actor.UserID); err != nil {
					if errors.Is(err, trash.ErrPending) {
						return trashJobError(err)
					}
					if errors.Is(stop, jobs.ErrPaused) && errors.Is(err, trash.ErrNotFound) {
						return jobs.Result{}, stop
					}
					return partialTrashUndo(), nil
				}
			}
		}
		return trashPutResult(entry), nil
	}
	if !errors.Is(err, trash.ErrNotFound) {
		return trashJobError(err)
	}
	if task.Kind == "restore" && task.Decision != nil && task.Decision.Choice == "replace" {
		replacement := trash.RestoreReplacementKey(key, task.Decision.Fingerprint)
		if _, err := svc.Reconcile(ctx, replacement, task.Actor.UserID); err != nil && !errors.Is(err, trash.ErrNotFound) {
			return trashJobError(err)
		}
	}
	return jobs.Result{}, stop
}

func trashJobError(err error) (jobs.Result, error) {
	var conflict *trash.Conflict
	var parent *trash.MissingParent
	var retry *trash.RetryRestore
	var failure *jobs.Failure
	switch {
	case errors.As(err, &failure):
		return jobs.Result{}, err
	case errors.As(err, &conflict):
		if len(conflict.Choices) != 0 {
			return jobs.Result{Conflict: &jobs.Conflict{
				Source: conflict.Source, Path: conflict.Path, TargetKind: conflict.TargetKind,
				Choices: conflict.Choices, Fingerprint: conflict.Fingerprint, Class: "restore:" + conflict.TargetKind,
			}}, nil
		}
		return jobs.Result{State: "failed", RecoveryPath: conflict.RecoveryPath, Reason: err.Error()}, nil
	case errors.As(err, &parent):
		return jobs.Result{}, &jobs.Failure{
			Code: http.StatusUnprocessableEntity, Reason: err.Error(), Retryable: true, Retargetable: true,
			RetrySource: parent.Source, RetryPath: parent.Path,
		}
	case errors.As(err, &retry):
		return jobs.Result{}, &jobs.Failure{
			Code: http.StatusConflict, Reason: err.Error(), Retryable: true, Retargetable: true,
			RetrySource: retry.Source, RetryPath: retry.Path,
		}
	case errors.Is(err, trash.ErrPending):
		return jobs.Result{}, errors.Join(jobs.ErrReconcile, err)
	case errors.Is(err, trash.ErrNotFound):
		return jobs.Result{}, &jobs.Failure{Code: http.StatusNotFound, Reason: err.Error()}
	case errors.Is(err, trash.ErrForbidden), errors.Is(err, policy.ErrDenied), errors.Is(err, errForbidden):
		return jobs.Result{}, &jobs.Failure{Code: http.StatusForbidden, Reason: err.Error()}
	case errors.Is(err, trash.ErrUncertain):
		return jobs.Result{}, &jobs.Failure{Code: http.StatusConflict, Reason: trash.ErrUncertain.Error()}
	case errors.Is(err, trash.ErrConflict):
		return jobs.Result{}, &jobs.Failure{Code: http.StatusConflict, Reason: err.Error()}
	default:
		return jobs.Result{}, err
	}
}

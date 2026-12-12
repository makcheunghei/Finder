package app

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/trash"
)

func (a *App) preparePurgeJob(ctx context.Context, tx *sql.Tx, who policy.Principal, acl *policy.Snapshot,
	request jobs.Request,
) (items []jobs.Item, anchorSource, anchorPath string, err error) {
	if !request.Confirmed || request.AutoName || request.UndoJob != "" {
		return nil, "", "", errJobInput
	}
	switch request.Kind {
	case "purge":
		if request.Source != "" || len(request.Items) == 0 || len(request.Items) > 10000 {
			return nil, "", "", errJobInput
		}
		seen := make(map[string]bool, len(request.Items))
		for _, item := range request.Items {
			id := item.TrashID
			item.TrashID = ""
			if id == "" || seen[id] || !emptyPurgeItem(item) {
				return nil, "", "", errJobInput
			}
			seen[id] = true
			target, err := trash.ReadCleanupTarget(ctx, tx, who.UserID, id)
			if errors.Is(err, trash.ErrNotFound) {
				return nil, "", "", errNotFound
			}
			if errors.Is(err, trash.ErrCleanupChanged) {
				return nil, "", "", errJobState
			}
			if err != nil {
				return nil, "", "", err
			}
			if !jobPathAllowed(acl, target.Source, target.Path, policy.View|policy.Delete) {
				return nil, "", "", errForbidden
			}
			items = append(items, purgeJobItem(target.ID, target.Source, target.Path))
		}
		return items, items[0].FromSource, items[0].FromPath, nil
	case "empty":
		if len(request.Items) != 0 {
			return nil, "", "", errJobInput
		}
		return a.prepareEmptyJob(ctx, tx, who, acl, request.Source)
	default:
		return nil, "", "", errJobKind
	}
}

func emptyPurgeItem(item jobs.Item) bool {
	if item.Options.Paths != nil {
		return false
	}
	item.Options.Paths = nil
	// The nested slice prevents comparing the entire struct to its zero
	// value. Only the Trash ID was accepted and cleared by the caller.
	return item.FromSource == "" && item.FromPath == "" && item.ToSource == "" && item.ToPath == "" &&
		item.ArchiveFormat == "" && item.ConflictPolicy == "" && item.Alias == "" && item.Tag == "" &&
		item.Enabled == nil && item.Size == nil && item.Directory == nil
}

func purgeJobItem(id, source, original string) jobs.Item {
	return jobs.Item{FromSource: source, FromPath: original, Options: jobs.Options{TrashID: id}}
}

func (a *App) prepareEmptyJob(ctx context.Context, tx *sql.Tx, who policy.Principal, acl *policy.Snapshot,
	sourceName string,
) (items []jobs.Item, anchorSource, anchorPath string, err error) {
	names := a.sourceNames
	if sourceName != "" {
		if a.sources[sourceName] == nil {
			return nil, "", "", errNotFound
		}
		names = []string{sourceName}
	}
	for _, name := range names {
		scope, visible := acl.Scope(name)
		if visible && !a.sources[name].ReadOnly {
			anchorSource, anchorPath = name, scope.Path
			break
		}
	}
	if anchorSource == "" {
		return nil, "", "", errForbidden
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,source_name,original_path FROM finder_trash
WHERE user_id=? AND state='trashed' AND (?='' OR source_name=?) AND id NOT IN (
 SELECT trash_id FROM finder_trash_cleanup WHERE state IN ('removing','review'))
ORDER BY deleted_ns,id`, who.UserID, sourceName, sourceName)
	if err != nil {
		return nil, "", "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, original string
		if err := rows.Scan(&id, &name, &original); err != nil {
			return nil, "", "", err
		}
		if jobPathAllowed(acl, name, original, policy.View|policy.Delete) {
			items = append(items, purgeJobItem(id, name, original))
		}
	}
	if len(items) != 0 {
		anchorSource, anchorPath = items[0].FromSource, items[0].FromPath
	}
	return items, anchorSource, anchorPath, rows.Err()
}

func (a *App) preparePurgePins(ctx context.Context, tx *sql.Tx, jobID string, items []jobs.Item) error {
	for _, item := range items {
		result, err := tx.ExecContext(ctx, `INSERT INTO finder_purge_targets(job_id,trash_id,generation,deleted_ns)
SELECT ?,id,coalesce(generation,''),deleted_ns FROM finder_trash
 WHERE id=? AND source_name=? AND original_path=? AND state='trashed'`,
			jobID, item.TrashID, item.FromSource, item.FromPath)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errJobState
		}
	}
	return nil
}

func (a *App) validatePurgeUndo(ctx context.Context, tx *sql.Tx, owner, originalJobID string) error {
	err := trash.ValidateCleanupUndo(ctx, tx, owner, originalJobID)
	if errors.Is(err, trash.ErrCleanupProtected) {
		return errJobState
	}
	return err
}

func (a *App) executePurge(ctx context.Context, task jobs.Task) (jobs.Result, error) {
	target := trash.CleanupTarget{
		ID: task.Item.TrashID, OwnerID: task.Actor.UserID, Source: task.Item.FromSource, Path: task.Item.FromPath,
	}
	err := a.db.Reader.QueryRowContext(ctx, `SELECT generation,deleted_ns FROM finder_purge_targets
WHERE job_id=? AND trash_id=?`, task.JobID, target.ID).Scan(&target.Generation, &target.DeletedNS)
	if errors.Is(err, sql.ErrNoRows) {
		return jobs.Result{}, &jobs.Failure{Code: http.StatusConflict, Reason: "purge has no confirmed vault identity"}
	}
	if err != nil {
		return jobs.Result{}, err
	}
	var guard func(string) error
	if task.GrantBound {
		guard = func(canonical string) error {
			return task.Authorize(context.WithoutCancel(ctx), target.Source, canonical, policy.View|policy.Delete)
		}
	}
	result, err := a.trashService().Cleanup(ctx, trash.CleanupRequest{
		Guard:  guard,
		Key:    trash.Key{JobID: task.JobID, Ordinal: task.Ordinal, Purpose: "purge"},
		Target: target, Canceling: task.Canceling,
		Checkpoint: func() error {
			if task.Checkpoint != nil {
				return task.Checkpoint(ctx, jobs.Progress{Current: target.Path})
			}
			return ctx.Err()
		},
		Authorize: func(canonical string, action policy.Action) error {
			if task.Authorize != nil {
				return task.Authorize(context.WithoutCancel(ctx), target.Source, canonical, action)
			}
			return a.authorizeJobPath(context.WithoutCancel(ctx), target.OwnerID, target.Source, canonical, action)
		},
	})
	jobResult := jobs.Result{Published: result.Started}
	if err == nil && result.Removed {
		return jobResult, nil
	}
	if err == nil && task.Canceling {
		return jobResult, jobs.ErrCanceled
	}
	switch {
	case errors.Is(err, trash.ErrPending):
		return jobResult, errors.Join(jobs.ErrReconcile, err)
	case errors.Is(err, trash.ErrNotFound) && task.Kind == "empty":
		jobResult.State = "skipped"
		return jobResult, nil
	case errors.Is(err, trash.ErrNotFound):
		return jobResult, &jobs.Failure{Code: http.StatusNotFound, Reason: err.Error()}
	case errors.Is(err, trash.ErrCleanupProtected):
		return jobResult, &jobs.Failure{Code: http.StatusConflict, Reason: "此項目仍在還原或撤銷工作中", Retryable: true}
	case errors.Is(err, trash.ErrCleanupChanged), errors.Is(err, trash.ErrCleanupReview):
		return jobResult, &jobs.Failure{Code: http.StatusConflict, Reason: err.Error()}
	case errors.Is(err, trash.ErrForbidden), errors.Is(err, errForbidden), errors.Is(err, policy.ErrDenied):
		return jobResult, &jobs.Failure{Code: http.StatusForbidden, Reason: "purge permission was revoked"}
	default:
		return jobResult, err
	}
}

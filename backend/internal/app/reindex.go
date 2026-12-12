package app

import (
	"context"
	"net/http"
	"time"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
)

func normalizeReindexTarget(item *jobs.Item) error {
	if item.ConflictPolicy != "" || item.Size != nil || item.Directory != nil {
		return errJobInput
	}
	// The P0 caller omits its optional path to index from the source entry.
	if item.FromPath == "" {
		item.FromPath = "/"
	}
	return nil
}

func (a *App) authorizeReindex(ctx context.Context, task jobs.Task) error {
	who, err := a.jobActor(ctx, task.Actor.UserID)
	if err != nil {
		return err
	}
	if !who.Admin {
		return &jobs.Failure{Code: http.StatusForbidden, Reason: "reindex requires an administrator"}
	}
	acl, err := a.policy.Snapshot(ctx, who)
	if err != nil {
		return err
	}
	if !jobPathAllowed(acl, task.Item.FromSource, task.Item.FromPath, policy.View) {
		return &jobs.Failure{Code: http.StatusForbidden, Reason: "reindex path access was revoked"}
	}
	return nil
}

func (a *App) executeReindex(ctx context.Context, task jobs.Task) (jobs.Result, error) {
	if task.Canceling {
		return jobs.Result{}, jobs.ErrCanceled
	}
	check := func(ctx context.Context) error {
		if err := task.Checkpoint(ctx, jobs.Progress{}); err != nil {
			return err
		}
		return a.authorizeReindex(ctx, task)
	}
	if err := check(ctx); err != nil {
		return jobs.Result{}, err
	}
	item := task.Item
	disk := a.sources[item.FromSource]
	if disk == nil {
		return jobs.Result{}, errForbidden
	}
	info, err := disk.StatRead(searchSourceRelative(item.FromPath))
	if err != nil {
		return jobs.Result{}, reindexDirectoryError(err)
	}
	if !info.Mode.IsDir() {
		return jobs.Result{}, &jobs.Failure{Code: http.StatusUnprocessableEntity, Reason: "reindex target must be a directory"}
	}

	// Reconcile uses the shared source index and rolls its transaction back
	// on cancellation. Follow the engine's pause/cancel and current grants
	// while a manual scan waits for the index writer or walks the source.
	scanCtx, cancel := context.WithCancelCause(ctx)
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		ticker := time.NewTicker(150 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-scanCtx.Done():
				return
			case <-ticker.C:
				if err := check(scanCtx); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	err = a.searchIndex.ReconcileDirectory(scanCtx, item.FromSource, item.FromPath, check)
	cause := context.Cause(scanCtx)
	cancel(nil)
	<-watchDone
	if err != nil && cause != nil {
		return jobs.Result{}, cause
	}
	return jobs.Result{}, reindexDirectoryError(err)
}

func reindexDirectoryError(err error) error {
	switch browseFileError(err) {
	case errNotFound:
		return &jobs.Failure{Code: http.StatusNotFound, Reason: "reindex directory does not exist"}
	case errForbidden:
		return &jobs.Failure{Code: http.StatusForbidden, Reason: "reindex directory is unavailable"}
	default:
		return err
	}
}

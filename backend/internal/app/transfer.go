package app

import (
	"context"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/transfer"
)

func (a *App) executeTransfer(ctx context.Context, task jobs.Task) (jobs.Result, error) {
	if task.GrantBound {
		svc := transfer.Service{DB: a.db, Sources: a.sources, Trash: a.trashService()}
		return svc.Run(ctx, task)
	}
	var acl *policy.Snapshot
	refresh := func(ctx context.Context) error {
		who, err := a.jobActor(ctx, task.Actor.UserID)
		if err != nil {
			return err
		}
		acl, err = a.policy.Snapshot(ctx, who)
		return err
	}
	if err := refresh(ctx); err != nil {
		return jobs.Result{}, err
	}
	task.Authorize = func(_ context.Context, source, canonical string, action policy.Action) error {
		if !jobPathAllowed(acl, source, canonical, action) {
			return errForbidden
		}
		return nil
	}
	svc := transfer.Service{DB: a.db, Sources: a.sources, Trash: a.trashService(), Refresh: refresh}
	return svc.Run(ctx, task)
}

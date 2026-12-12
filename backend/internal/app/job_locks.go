package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path"

	"finder.local/backend/internal/jobs"
)

type jobPath struct{ source, path string }

func (a *App) lockJobPaths(ctx context.Context, paths ...jobPath) (func(), error) {
	pathsToLock := make([]jobs.Path, 0, len(paths))
	for _, p := range paths {
		if p.source != "" && p.path != "" {
			pathsToLock = append(pathsToLock, jobs.Path{Source: p.source, Name: p.path})
		}
	}
	return a.jobEngine.LockPaths(ctx, pathsToLock...)
}

func (a *App) lockJobTask(ctx context.Context, task jobs.Task) (func(), error) {
	if task.Kind == "archive" || task.Kind == "extract" {
		return a.lockJobPaths(ctx, archiveJobPaths(task)...)
	}
	item := task.Item
	to := item.ToPath
	// The executor may allocate a sibling for keep-both or auto-name.
	// Undo may also restore a previously replaced object beside this path.
	if to != "" {
		to = path.Dir(to)
	}
	if task.Kind == "upload" && task.Undo == nil {
		var err error
		to, err = a.uploadLockPath(ctx, task)
		if err != nil {
			return nil, err
		}
	}
	from := item.FromPath
	if from != "" && task.Undo != nil && (task.Kind == "move" || task.Kind == "rename") {
		from = path.Dir(from)
	}
	return a.lockJobPaths(ctx, jobPath{item.FromSource, from}, jobPath{item.ToSource, to})
}

func (a *App) lockInputJob(id string) func() {
	return a.jobEngine.LockInput(id)
}

// lockJobInput is called inside the upload writer transaction. It fences the
// chunk against session revocation and checks the canonical write scope.
func (a *App) lockJobInput(ctx context.Context, tx *sql.Tx, s session, id string, ordinal int64) (jobs.Item, error) {
	var target jobs.Item
	if err := a.guardSession(ctx, tx, s); err != nil {
		return target, err
	}
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT i.to_source,i.to_path,i.target
		FROM finder_job_items i
		JOIN finder_jobs j ON j.id=i.job_id
		JOIN finder_job_inputs u USING(job_id, ordinal)
		WHERE j.id=? AND j.user_id=? AND j.kind='upload' AND j.dismissed=0 AND i.ordinal=?`,
		id, s.User.UserID, ordinal).Scan(&target.ToSource, &target.ToPath, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return target, errNotFound
	}
	if err != nil {
		return target, err
	}
	if err := json.Unmarshal([]byte(raw), &target.Options); err != nil {
		return target, err
	}
	acl, err := a.policy.Snapshot(ctx, s.User.Principal)
	if err != nil {
		return target, err
	}
	return target, validateCanonicalJobItem(acl, "upload", target)
}

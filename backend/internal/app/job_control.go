package app

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path"
	"slices"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/store"
)

func readWorkspaceOwnedJob(ctx context.Context, tx *sql.Tx, acl *policy.Snapshot, owner, id string) (workspaceJob, []workspaceItemRow, error) {
	job, err := scanWorkspaceJob(tx.QueryRowContext(ctx, `SELECT `+workspaceJobColumns+`
		FROM finder_jobs WHERE id=? AND user_id=?`, id, owner))
	if errors.Is(err, sql.ErrNoRows) {
		err = errNotFound
	}
	if err == nil {
		err = job.resolvePaths(acl)
	}
	if err != nil {
		return workspaceJob{}, nil, err
	}
	items, err := loadWorkspaceJobItems(ctx, tx, acl, id)
	return job, items, err
}

func (a *App) controlJob(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireJobSession(w, r)
	if !ok {
		return
	}
	id, err := jobs.CanonicalID(r.PathValue("id"))
	if err != nil {
		a.jobFailure(w, errNotFound)
		return
	}
	action := r.PathValue("action")
	var input jobs.Action
	if !jobJSON(w, r, &input, true) {
		return
	}
	if err := validateJobAction(action, input); err != nil {
		a.jobFailure(w, err)
		return
	}
	if action == "undo" {
		a.createJobResponse(w, r, s, jobs.Request{RequestID: input.RequestID, Kind: "restore", UndoJob: id}, http.StatusOK)
		return
	}
	ctx := r.Context()
	var response workspaceJob
	err = store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		if err := a.guardSession(ctx, tx, s); err != nil {
			return err
		}
		acl, err := a.policy.Snapshot(ctx, s.User.Principal)
		if err != nil {
			return err
		}
		job, _, err := readWorkspaceOwnedJob(ctx, tx, acl, s.User.UserID, id)
		if err != nil {
			return err
		}
		var managed, dismissed bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM finder_job_execution WHERE job_id=j.id),dismissed
			FROM finder_jobs j WHERE id=?`, id).Scan(&managed, &dismissed)
		if err != nil {
			return err
		}
		if !managed || dismissed && action != "dismiss" {
			return errJobState
		}
		if err := a.applyJobControl(ctx, tx, acl, job, action, input); err != nil {
			return err
		}
		var items []workspaceItemRow
		response, items, err = readWorkspaceOwnedJob(ctx, tx, acl, s.User.UserID, id)
		response.setTargets(items)
		return err
	})
	if err != nil {
		a.jobFailure(w, err)
		return
	}
	a.wakeJobs()
	writeJSON(w, http.StatusOK, response)
}

func validateJobAction(action string, input jobs.Action) error {
	switch action {
	case "pause", "resume", "restart", "cancel", "dismiss":
		if input == (jobs.Action{}) {
			return nil
		}
	case "resolve":
		if input.Token != "" && input.Choice != "" && input.Ordinal == nil && input.Destination == "" && input.RequestID == "" {
			return nil
		}
	case "retarget":
		if input.Ordinal != nil && *input.Ordinal >= 0 && jobRequestDisplayPath(input.Destination) &&
			input.Token == "" && input.Choice == "" && !input.ApplyAll && input.RequestID == "" {
			return nil
		}
	case "undo":
		if input.RequestID != "" && input.Token == "" && input.Choice == "" && !input.ApplyAll &&
			input.Ordinal == nil && input.Destination == "" {
			return nil
		}
	default:
		return errNotFound
	}
	return errJobInput
}

func (a *App) applyJobControl(ctx context.Context, tx *sql.Tx, acl *policy.Snapshot, job workspaceJob, action string, input jobs.Action) error {
	id, state := job.ID, job.State
	if state == "failed" && slices.Contains([]string{"resume", "restart", "retarget"}, action) {
		var reversing bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM finder_job_execution WHERE undo_for=?)`, id).Scan(&reversing); err != nil {
			return err
		}
		if reversing {
			return errJobState
		}
	}
	switch action {
	case "pause":
		switch state {
		case "running":
			state = "pausing"
		case "waiting":
			state = "paused"
		case "queued":
			// A queued decision or retry can still possess a journal. A
			// pausing worker leaves that state untouched until resume.
			state = "pausing"
		case "pausing", "paused":
			return nil
		default:
			return errJobState
		}
	case "cancel":
		switch state {
		case "queued", "running", "waiting", "waitingJob", "paused", "pausing", "failed":
			state = "cancelling"
		case "cancelling", "cancelled":
			return nil
		default:
			return errJobState
		}
	case "dismiss":
		if !slices.Contains(job.Actions, "dismiss") {
			return errJobState
		}
		_, err := tx.ExecContext(ctx, `UPDATE finder_jobs SET dismissed=1 WHERE id=?`, id)
		return err
	case "resume", "restart":
		if state == "failed" && job.Conflict == nil {
			restarted, err := jobs.Restart(ctx, tx, id)
			if err != nil {
				return err
			}
			if !restarted {
				return errJobState
			}
		} else if action != "resume" || state != "paused" {
			return errJobState
		}
		state = "queued"
		if job.Kind == "upload" {
			var waiting bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM finder_job_inputs WHERE job_id=? AND ready=0)`, id).
				Scan(&waiting); err != nil {
				return err
			}
			if waiting {
				state = "waiting"
			}
		}
	case "resolve":
		if state != "failed" || job.Conflict == nil {
			return errJobState
		}
		if err := jobs.ResolveConflict(ctx, tx, id, job.Kind, input); err != nil {
			return err
		}
		state = "queued"
	case "retarget":
		if state != "failed" || job.Ordinal == nil || *input.Ordinal != *job.Ordinal {
			return errJobState
		}
		if err := retargetJobItem(ctx, tx, acl, job, *input.Ordinal, input.Destination); err != nil {
			return err
		}
		state = "queued"
	default:
		return errNotFound
	}
	return jobs.SetState(ctx, tx, id, state, a.clock())
}

func retargetJobItem(ctx context.Context, tx *sql.Tx, acl *policy.Snapshot, job workspaceJob, ordinal int64, destination string) error {
	var target jobs.Item
	var undoKind string
	err := tx.QueryRowContext(ctx, `SELECT i.from_source,i.from_path,i.to_source,i.to_path,
			COALESCE(json_extract(w.undo_step,'$.kind'),?)
		FROM finder_job_items i JOIN finder_job_work w USING(job_id,ordinal)
		WHERE i.job_id=? AND i.ordinal=? AND i.state IN ('failed','conflict') AND w.retargetable=1 AND w.published=0`,
		job.Kind, job.ID, ordinal).Scan(&target.FromSource, &target.FromPath, &target.ToSource, &target.ToPath, &undoKind)
	if errors.Is(err, sql.ErrNoRows) {
		return errJobState
	}
	if err != nil {
		return err
	}
	target.ToPath, err = acl.Resolve(target.ToSource, destination, policy.View|policy.Create)
	if err != nil {
		return errForbidden
	}
	if err := validateCanonicalJobItem(acl, undoKind, target); err != nil {
		return err
	}
	if err := jobs.Retarget(ctx, tx, job.ID, ordinal, target.ToPath); err != nil {
		return err
	}
	// The list anchor follows the first item's chosen destination.
	if ordinal == 0 {
		_, err = tx.ExecContext(ctx, `UPDATE finder_jobs SET source_name=?,path=?,destination=?,name=? WHERE id=?`,
			target.ToSource, target.ToPath, path.Dir(target.ToPath), path.Base(target.ToPath), job.ID)
	}
	return err
}

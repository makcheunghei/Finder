package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
)

const (
	mcpJobRead   = "finder:read"
	mcpJobCreate = "finder:create"
	mcpJobModify = "finder:modify"
	mcpJobDelete = "finder:delete"
	mcpJobPurge  = "finder:purge"
	mcpJobAdmin  = "finder:admin"
)

func mcpJobHasScopes(g mcpGrant, scopes ...string) bool {
	for _, scope := range scopes {
		if !g.Scopes[scope] || scope == mcpJobAdmin && !g.Actor.Admin {
			return false
		}
	}
	return true
}

func (a *App) mcpJobGrant(ctx context.Context, tx *sql.Tx, grantID, owner string, scopes []string) (mcpGrant, error) {
	var g mcpGrant
	var err error
	if tx == nil {
		g, err = a.mcpCurrent(ctx, grantID)
	} else {
		g, err = a.mcpCurrentTx(ctx, tx, grantID)
	}
	if err != nil {
		return g, err
	}
	if g.Actor.UserID != owner || !mcpJobHasScopes(g, scopes...) {
		return g, errForbidden
	}
	return g, nil
}

func mcpJobActionScopes(kind string, action policy.Action) []string {
	scopes := []string{mcpJobRead}
	if action&policy.Create != 0 {
		scopes = append(scopes, mcpJobCreate)
	}
	if action&policy.Modify != 0 {
		scopes = append(scopes, mcpJobModify)
	}
	if action&policy.Delete != 0 {
		if kind == "purge" {
			scopes = append(scopes, mcpJobPurge)
		} else {
			scopes = append(scopes, mcpJobDelete)
		}
	}
	return scopes
}

func (a *App) mcpJobExecutionBinding(ctx context.Context, jobID string) (grantID, owner string, scopes []string, err error) {
	var raw string
	err = a.db.Reader.QueryRowContext(ctx, `SELECT e.mcp_grant_id,j.user_id,e.mcp_job_scopes
		FROM finder_job_execution e JOIN finder_jobs j ON j.id=e.job_id WHERE e.job_id=?`, jobID).Scan(&grantID, &owner, &raw)
	if err == nil && grantID != "" {
		err = json.Unmarshal([]byte(raw), &scopes)
	}
	return
}

func (a *App) guardMCPJobCancellation(ctx context.Context, jobID string) error {
	grantID, owner, scopes, err := a.mcpJobExecutionBinding(ctx, jobID)
	if err != nil || grantID == "" {
		return err
	}
	if _, err := a.mcpJobGrant(ctx, nil, grantID, owner, scopes); err != nil {
		return &jobs.Failure{Code: http.StatusForbidden, Reason: "MCP job authorization is unavailable"}
	}
	return nil
}

func (a *App) wrapMCPJob(ctx context.Context, task jobs.Task) (jobs.Task, error) {
	grantID, owner, scopes, err := a.mcpJobExecutionBinding(ctx, task.JobID)
	if err != nil || grantID == "" {
		return task, err
	}
	if owner != task.Actor.UserID {
		return task, errForbidden
	}
	task.GrantBound = true
	kind, item := task.Kind, task.Item
	refresh := func(ctx context.Context) (mcpGrant, *policy.Snapshot, error) {
		g, err := a.mcpJobGrant(ctx, nil, grantID, owner, scopes)
		if err != nil {
			return g, nil, &jobs.Failure{Code: http.StatusForbidden, Reason: "MCP job authorization is unavailable"}
		}
		acl, err := a.policy.Snapshot(ctx, g.Actor)
		return g, acl, err
	}
	check := func(ctx context.Context) error {
		_, acl, err := refresh(ctx)
		if err != nil {
			return err
		}
		if task.Undo == nil {
			err = validateCanonicalJobItem(acl, kind, item)
		}
		if err != nil {
			return &jobs.Failure{Code: http.StatusForbidden, Reason: "MCP job path access was revoked"}
		}
		return nil
	}
	if err := check(ctx); err != nil {
		return task, err
	}
	checkpoint := task.Checkpoint
	task.Checkpoint = func(ctx context.Context, progress jobs.Progress) error {
		if err := check(ctx); err != nil {
			return err
		}
		if checkpoint != nil {
			return checkpoint(ctx, progress)
		}
		return ctx.Err()
	}
	task.Authorize = func(ctx context.Context, source, canonical string, action policy.Action) error {
		g, acl, err := refresh(ctx)
		if err != nil {
			return err
		}
		if !mcpJobHasScopes(g, mcpJobActionScopes(kind, action)...) || !jobPathAllowed(acl, source, canonical, action) {
			return errForbidden
		}
		return nil
	}
	return task, nil
}

func (a *App) bindMCPJob(ctx context.Context, tx *sql.Tx, jobID string, grant mcpGrant, scopes []string) error {
	raw, err := json.Marshal(scopes)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE finder_job_execution SET mcp_grant_id=?,mcp_job_scopes=? WHERE job_id=?",
		grant.ID, string(raw), jobID)
	return err
}

func mcpJobError(err error) error {
	var failure *jobs.Failure
	switch {
	case err == nil:
		return nil
	case errors.As(err, &failure):
		switch failure.Code {
		case http.StatusForbidden:
			return mcpErr("FORBIDDEN", failure.Reason)
		case http.StatusNotFound:
			return mcpErr("NOT_FOUND", failure.Reason)
		case http.StatusConflict:
			return mcpErr("CONFLICT", failure.Reason)
		case http.StatusBadRequest, http.StatusUnprocessableEntity:
			return mcpErr("INVALID_ARGUMENT", failure.Reason)
		}
	case errors.Is(err, errForbidden), errors.Is(err, policy.ErrDenied):
		return mcpErr("FORBIDDEN", "Finder permissions do not allow this operation")
	case errors.Is(err, errUnauthorized):
		return mcpErr("UNAUTHORIZED", "MCP grant is unavailable")
	case errors.Is(err, errNotFound), errors.Is(err, sql.ErrNoRows):
		return mcpErr("NOT_FOUND", "Requested item not found")
	case errors.Is(err, errJobInput), errors.Is(err, policy.ErrInvalidPath):
		return mcpErr("INVALID_ARGUMENT", "Invalid job arguments")
	case errors.Is(err, errJobKind):
		return mcpErr("UNSUPPORTED", "Unsupported job operation")
	case errors.Is(err, errJobState), errors.Is(err, errJobPayload), errors.Is(err, errConflict), errors.Is(err, jobs.ErrConflictToken):
		return mcpErr("CONFLICT", "Job request or state changed")
	}
	return err
}

func mcpJobOverwritePath(acl *policy.Snapshot, source, destination string) bool {
	canonical, err := acl.Resolve(source, destination, policy.View|policy.Create|policy.Modify|policy.Delete)
	return err == nil && jobPathAllowed(acl, source, canonical, policy.View|policy.Create|policy.Modify|policy.Delete) &&
		jobPathAllowed(acl, source, path.Dir(canonical), policy.View)
}

func authorizeMCPJobReceipt(acl *policy.Snapshot, kind string, rows []workspaceItemRow) error {
	for _, row := range rows {
		item := jobs.Item{FromSource: row.FromSource, FromPath: row.FromPath, ToSource: row.ToSource, ToPath: row.ToPath}
		if kind == "archive" || kind == "extract" {
			item.ArchiveFormat, item.Paths = row.ArchiveFormat, row.Paths
			if err := normalizeArchiveJobItem(acl, kind, &item); err != nil {
				return errForbidden
			}
			continue
		}
		if err := resolveJobItem(acl, kind, &item); err != nil {
			return errForbidden
		}
		if err := validateCanonicalJobItem(acl, kind, item); err != nil {
			return errForbidden
		}
	}
	return nil
}

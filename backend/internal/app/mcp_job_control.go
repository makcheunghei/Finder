package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
)

type mcpJobControlArgs struct {
	JobID       string `json:"job_id"`
	RequestID   string `json:"request_id"`
	Action      string `json:"action"`
	Token       string `json:"token"`
	Choice      string `json:"choice"`
	ApplyAll    bool   `json:"apply_all"`
	Ordinal     *int64 `json:"ordinal"`
	Destination string `json:"destination"`
}

func (a *App) mcpControlJob(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	var input mcpJobControlArgs
	if err := decodeMCPJobArgs(args, &input); err != nil {
		return nil, mcpJobError(err)
	}
	id, err := jobs.CanonicalID(input.JobID)
	if err != nil || input.Action == "dismiss" {
		return nil, mcpJobError(errJobInput)
	}
	action := jobs.Action{Token: input.Token, Choice: input.Choice, ApplyAll: input.ApplyAll,
		Ordinal: input.Ordinal, Destination: input.Destination}
	scopes := []string{mcpJobRead}
	if input.Action == "undo" {
		action.RequestID = input.RequestID
		scopes = append(scopes, mcpJobCreate)
	}
	if input.Action == "resolve" && input.Choice == "replace" {
		scopes = append(scopes, mcpJobCreate, mcpJobModify, mcpJobDelete)
	}
	if err := validateJobAction(input.Action, action); err != nil {
		return nil, mcpJobError(err)
	}
	var receiptJob string
	res, err := a.mcpJobWrite(ctx, grant, input.RequestID, "control_job", args, scopes,
		func(tx *sql.Tx, live mcpGrant, acl *policy.Snapshot) (string, map[string]any, error) {
			job, items, err := readWorkspaceOwnedJob(ctx, tx, acl, live.Actor.UserID, id)
			if err != nil {
				return "", nil, err
			}
			if input.Action == "undo" {
				undoID, err := a.insertMCPJob(ctx, tx, live, acl,
					jobs.Request{RequestID: jobs.NewID(), Kind: "restore", UndoJob: id}, scopes)
				if err != nil {
					return "", nil, err
				}
				job, items, err = readWorkspaceOwnedJob(ctx, tx, acl, live.Actor.UserID, id)
				if err != nil {
					return "", nil, err
				}
				result, err := a.mcpControlStatus(ctx, tx, live, job, items)
				if err == nil {
					result["restore_job_id"] = undoID
				}
				return id, result, err
			}
			origin, operationScopes, err := mcpControlledJobGrant(ctx, tx, id, job.Kind)
			if err != nil {
				return "", nil, err
			}
			if !mcpJobHasScopes(live, operationScopes...) {
				return "", nil, errForbidden
			}
			if input.Action != "pause" && input.Action != "cancel" {
				if origin != "" && origin != live.ID {
					return "", nil, errForbidden
				}
				if origin == "" {
					if job.Kind == "purge" || job.Kind == "empty" {
						return "", nil, errForbidden
					}
					if err := a.bindMCPJob(ctx, tx, id, live, operationScopes); err != nil {
						return "", nil, err
					}
				}
			}
			if err := a.applyJobControl(ctx, tx, acl, job, input.Action, action); err != nil {
				return "", nil, err
			}
			job, items, err = readWorkspaceOwnedJob(ctx, tx, acl, live.Actor.UserID, id)
			if err != nil {
				return "", nil, err
			}
			result, err := a.mcpControlStatus(ctx, tx, live, job, items)
			return id, result, err
		}, &receiptJob)
	return res, mcpJobError(err)
}

func (a *App) mcpControlStatus(ctx context.Context, tx *sql.Tx, grant mcpGrant, job workspaceJob, items []workspaceItemRow) (map[string]any, error) {
	return a.mcpJobStatus(ctx, tx, grant, mcpJobPageArgs{JobID: job.ID, Limit: 50}, mcpJobCursor{Key: -1}, job, items)
}

func mcpControlledJobGrant(ctx context.Context, tx *sql.Tx, id, kind string) (string, []string, error) {
	var grant, raw string
	var dismissed bool
	err := tx.QueryRowContext(ctx, `SELECT e.mcp_grant_id,e.mcp_job_scopes,j.dismissed FROM finder_job_execution e
		JOIN finder_jobs j ON j.id=e.job_id WHERE e.job_id=?`, id).Scan(&grant, &raw, &dismissed)
	if errors.Is(err, sql.ErrNoRows) || dismissed {
		return "", nil, errJobState
	}
	if err != nil {
		return "", nil, err
	}
	var scopes []string
	if grant != "" {
		err := json.Unmarshal([]byte(raw), &scopes)
		return grant, scopes, err
	}
	scopes = []string{mcpJobRead}
	switch kind {
	case "move", "rename":
		scopes = append(scopes, mcpJobCreate, mcpJobDelete)
	case "copy", "archive", "extract", "mkdir", "create", "upload", "restore":
		scopes = append(scopes, mcpJobCreate)
	case "trash":
		scopes = append(scopes, mcpJobDelete)
	case "empty", "purge":
		scopes = append(scopes, mcpJobPurge)
	case "reindex":
		scopes = append(scopes, mcpJobAdmin)
	default:
		scopes = append(scopes, mcpJobModify)
	}
	return grant, scopes, nil
}

func (a *App) reauthorizeMCPJobControl(ctx context.Context, tx *sql.Tx, acl *policy.Snapshot, live mcpGrant,
	job workspaceJob, receipt map[string]any,
) error {
	if restoreID, ok := receipt["restore_job_id"].(string); ok {
		_, _, err := readWorkspaceOwnedJob(ctx, tx, acl, live.Actor.UserID, restoreID)
		return err
	}
	_, scopes, err := mcpControlledJobGrant(ctx, tx, job.ID, job.Kind)
	if err != nil {
		return err
	}
	if !mcpJobHasScopes(live, scopes...) {
		return errForbidden
	}
	return nil
}

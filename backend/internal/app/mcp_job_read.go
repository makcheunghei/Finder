package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
)

type mcpJobPageArgs struct {
	JobID  string `json:"job_id"`
	Source string `json:"source"`
	Kind   string `json:"kind"`
	State  string `json:"state"`
	Limit  int    `json:"limit"`
	Cursor string `json:"cursor"`
}

type mcpJobCursor struct {
	Key     int64  `json:"key"`
	ID      string `json:"id"`
	Expires int64  `json:"exp"`
}

func (a *App) mcpJobMAC(purpose string, binding ...string) []byte {
	mac := hmac.New(sha256.New, a.key)
	data, _ := json.Marshal(binding)
	mac.Write([]byte("finder/mcp/jobs/" + purpose + "\x00"))
	mac.Write(data)
	return mac.Sum(nil)
}

func (a *App) mcpJobPageCursor(g mcpGrant, mode string, args mcpJobPageArgs, pos mcpJobCursor) string {
	pos.Expires = a.clock().Add(5 * time.Minute).Unix()
	body, _ := json.Marshal(pos)
	payload := base64.RawURLEncoding.EncodeToString(body)
	sig := a.mcpJobMAC("cursor", g.ID, g.Actor.UserID, mode, args.JobID, args.Source, args.Kind, args.State, payload)
	return payload + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func (a *App) mcpJobPageInput(g mcpGrant, mode string, args map[string]any) (mcpJobPageArgs, mcpJobCursor, error) {
	var input mcpJobPageArgs
	pos := mcpJobCursor{Key: -1}
	if err := decodeMCPJobArgs(args, &input); err != nil || input.Limit < 0 || input.Limit > 100 {
		return input, pos, errJobInput
	}
	if input.Limit == 0 {
		if _, present := args["limit"]; present {
			return input, pos, errJobInput
		}
		input.Limit = 50
	}
	if input.Cursor == "" {
		return input, pos, nil
	}
	payload, sig, ok := strings.Cut(input.Cursor, ".")
	binding := a.mcpJobMAC("cursor", g.ID, g.Actor.UserID, mode, input.JobID, input.Source, input.Kind, input.State, payload)
	signature, sigErr := base64.RawURLEncoding.DecodeString(sig)
	body, bodyErr := base64.RawURLEncoding.DecodeString(payload)
	if !ok || len(input.Cursor) > 1024 || sigErr != nil || bodyErr != nil ||
		!hmac.Equal(signature, binding) || json.Unmarshal(body, &pos) != nil || a.clock().Unix() >= pos.Expires {
		return input, pos, mcpErr("CURSOR_EXPIRED", "Start this listing again")
	}
	return input, pos, nil
}

func mcpJobPage(items []map[string]any, next string) map[string]any {
	var cursor any
	if next != "" {
		cursor = next
	}
	return map[string]any{"items": items, "truncated": cursor != nil, "next_cursor": cursor}
}

func mcpJobSummary(job workspaceJob) map[string]any {
	actions := make([]string, 0, len(job.Actions))
	for _, action := range job.Actions {
		if action != "dismiss" && action != "input" {
			actions = append(actions, action)
		}
	}
	return map[string]any{"job_id": job.ID, "kind": job.Kind, "state": job.State,
		"updated_at": time.Unix(job.Updated, 0).UTC(), "actions": actions}
}

func (a *App) mcpListJobs(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	return a.mcpReadJobPage(ctx, grant, "jobs", args)
}

func (a *App) mcpGetJobStatus(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	return a.mcpReadJobPage(ctx, grant, "status", args)
}

func (a *App) mcpJobResource(ctx context.Context, grant mcpGrant, jobID string) (map[string]any, error) {
	return a.mcpReadJobPage(ctx, grant, "resource", map[string]any{"job_id": jobID})
}

func (a *App) mcpListTrash(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	return a.mcpReadJobPage(ctx, grant, "trash", args)
}

func (a *App) mcpReadJobPage(ctx context.Context, grant mcpGrant, mode string, args map[string]any) (map[string]any, error) {
	input, pos, err := a.mcpJobPageInput(grant, mode, args)
	if err != nil {
		return nil, mcpJobError(err)
	}
	tx, err := a.db.Reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	live, err := a.mcpJobGrant(ctx, tx, grant.ID, grant.Actor.UserID, []string{mcpJobRead})
	if err != nil {
		return nil, mcpJobError(err)
	}
	acl, err := a.policy.SnapshotTx(ctx, tx, live.Actor)
	if err != nil {
		return nil, err
	}
	if input.Source != "" {
		if _, ok := acl.Scope(input.Source); !ok {
			return nil, mcpJobError(errNotFound)
		}
	}
	var page map[string]any
	switch mode {
	case "status", "resource":
		id, idErr := jobs.CanonicalID(input.JobID)
		if idErr != nil {
			return nil, mcpJobError(errJobInput)
		}
		job, items, readErr := readWorkspaceOwnedJob(ctx, tx, acl, live.Actor.UserID, id)
		if readErr != nil {
			return nil, mcpJobError(readErr)
		}
		if mode == "resource" {
			return mcpJobProgress(job), nil
		}
		page, err = a.mcpJobStatus(ctx, tx, live, input, pos, job, items)
	case "jobs":
		page, err = a.mcpJobListing(ctx, tx, acl, live, input, pos)
	case "trash":
		page, err = a.mcpTrashListing(ctx, tx, acl, live, input, pos)
	}
	return page, mcpJobError(err)
}

func mcpJobProgress(job workspaceJob) map[string]any {
	res := mcpJobSummary(job)
	res["completed_items"], res["total_items"], res["copied_bytes"] = job.Completed, job.Count, job.Copied
	res["total_bytes"], res["percent"], res["error"], res["conflict"] = nil, nil, nil, nil
	if job.Known {
		res["total_bytes"] = job.Total
	}
	switch {
	case job.State == "completed":
		res["percent"] = 100
	case job.Known && job.Total > 0:
		res["percent"] = min(float64(100), 100*float64(job.Copied)/float64(job.Total))
	}
	if job.Reason != "" {
		res["error"] = job.Reason
	}
	if c := job.Conflict; c != nil {
		res["conflict"] = map[string]any{"ordinal": c.Ordinal, "token": c.Token, "source": c.Source, "path": c.Path,
			"target_kind": c.TargetKind, "choices": c.Choices}
	}
	return res
}

func (a *App) mcpJobStatus(ctx context.Context, tx *sql.Tx, grant mcpGrant, args mcpJobPageArgs, pos mcpJobCursor,
	job workspaceJob, items []workspaceItemRow,
) (map[string]any, error) {
	index, _ := slices.BinarySearchFunc(items, pos.Key+1, func(item workspaceItemRow, k int64) int {
		switch {
		case item.ordinal < k:
			return -1
		case item.ordinal > k:
			return 1
		default:
			return 0
		}
	})
	end := min(len(items), index+args.Limit)
	rows := make([]map[string]any, 0, end-index)
	for _, item := range items[index:end] {
		var itemError sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT json_extract(failure, '$.reason') FROM finder_job_work WHERE job_id=? AND ordinal=?`,
			job.ID, item.ordinal).Scan(&itemError)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		out := map[string]any{"ordinal": item.ordinal, "state": item.state, "source": item.FromSource, "path": item.FromPath, "error": nil}
		if item.FromSource == "" {
			out["source"], out["path"] = item.ToSource, item.ToPath
		}
		if item.ToSource != "" {
			out["to_source"], out["to_path"] = item.ToSource, item.ToPath
		}
		if item.TrashID != "" {
			out["trash_id"] = item.TrashID
		}
		if itemError.Valid {
			out["error"] = itemError.String
		}
		rows = append(rows, out)
	}
	next := ""
	if end < len(items) {
		next = a.mcpJobPageCursor(grant, "status", args, mcpJobCursor{Key: items[end-1].ordinal})
	}
	res := mcpJobProgress(job)
	for key, value := range mcpJobPage(rows, next) {
		res[key] = value
	}
	return res, nil
}

func (a *App) mcpJobListing(ctx context.Context, tx *sql.Tx, acl *policy.Snapshot, grant mcpGrant,
	args mcpJobPageArgs, pos mcpJobCursor,
) (map[string]any, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+workspaceJobColumns+` FROM finder_jobs j WHERE user_id=? AND dismissed=0
		AND (?='' OR state=?) AND (?='' OR kind=?)
		AND (?='' OR source_name=? OR EXISTS(SELECT 1 FROM finder_job_items i WHERE i.job_id=j.id AND (i.from_source=? OR i.to_source=?)))
		AND (?='' OR (updated,id)<(?,?)) ORDER BY updated DESC,id DESC`,
		grant.Actor.UserID, args.State, args.State, args.Kind, args.Kind,
		args.Source, args.Source, args.Source, args.Source, pos.ID, pos.Key, pos.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]map[string]any, 0, args.Limit)
	var last mcpJobCursor
	var next string
	for rows.Next() {
		job, err := scanWorkspaceJob(rows)
		if err != nil {
			return nil, err
		}
		if err := job.resolvePaths(acl); err != nil {
			continue
		}
		_, err = loadWorkspaceJobItems(ctx, tx, acl, job.ID)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(items) == args.Limit {
			next = a.mcpJobPageCursor(grant, "jobs", args, last)
			break
		}
		items = append(items, mcpJobSummary(job))
		last = mcpJobCursor{Key: job.Updated, ID: job.ID}
	}
	return mcpJobPage(items, next), rows.Err()
}

func (a *App) mcpTrashListing(ctx context.Context, tx *sql.Tx, acl *policy.Snapshot, grant mcpGrant,
	args mcpJobPageArgs, pos mcpJobCursor,
) (map[string]any, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,source_name,original_path,deleted_ns,size,is_dir FROM finder_trash
		WHERE user_id=? AND state='trashed' AND (?='' OR source_name=?) AND (?='' OR (deleted_ns,id)<(?,?))
		ORDER BY deleted_ns DESC,id DESC`, grant.Actor.UserID, args.Source, args.Source, pos.ID, pos.Key, pos.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]map[string]any, 0, args.Limit)
	var last mcpJobCursor
	var next string
	for rows.Next() {
		var t workspaceTrashItem
		var deleted int64
		if err := rows.Scan(&t.ID, &t.Source, &t.OriginalPath, &deleted, &t.Size, &t.IsDir); err != nil {
			return nil, err
		}
		display, err := workspaceClientPath(acl, t.Source, t.OriginalPath)
		if err != nil {
			continue
		}
		if len(items) == args.Limit {
			next = a.mcpJobPageCursor(grant, "trash", args, last)
			break
		}
		items = append(items, map[string]any{"trash_id": t.ID, "source": t.Source, "original_path": display,
			"deleted_at": time.Unix(0, deleted).UTC(), "size": t.Size, "is_directory": t.IsDir})
		last = mcpJobCursor{Key: deleted, ID: t.ID}
	}
	return mcpJobPage(items, next), rows.Err()
}

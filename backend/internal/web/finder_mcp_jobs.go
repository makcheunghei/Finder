package web

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
)

func mcpJobsObject(props map[string]any, required ...string) map[string]any {
	schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func mcpJobsString() map[string]any { return map[string]any{"type": "string", "minLength": 1} }
func mcpJobsBool() map[string]any   { return map[string]any{"type": "boolean"} }
func mcpJobsInt() map[string]any    { return map[string]any{"type": "integer", "minimum": 0} }
func mcpJobsEnum(values ...string) map[string]any {
	return map[string]any{"type": "string", "enum": values}
}
func mcpJobsNullable(schema map[string]any) map[string]any {
	return map[string]any{"anyOf": []map[string]any{schema, {"type": "null"}}}
}
func mcpJobsArray(item map[string]any) map[string]any {
	return map[string]any{"type": "array", "items": item}
}
func mcpJobsBatch(item map[string]any) map[string]any {
	return map[string]any{"type": "array", "minItems": 1, "maxItems": 1000, "items": item}
}

var mcpJobsProblemSchema = mcpJobsObject(map[string]any{
	"code": mcpJobsString(), "message": mcpJobsString(), "retryable": mcpJobsBool(), "next_action": mcpJobsString(),
}, "code", "message", "retryable", "next_action")

var mcpJobsSummaryFields = map[string]any{
	"job_id": mcpJobsString(), "kind": mcpJobsString(), "state": mcpJobsString(), "updated_at": mcpJobsString(),
	"actions": mcpJobsArray(mcpJobsString()),
}

var mcpJobsSummarySchema = mcpJobsObject(mcpJobsSummaryFields, "job_id", "kind", "state", "updated_at", "actions")

var mcpJobsItemSchema = mcpJobsObject(map[string]any{
	"ordinal": mcpJobsInt(), "state": mcpJobsString(), "source": mcpJobsString(), "path": mcpJobsString(),
	"to_source": mcpJobsString(), "to_path": mcpJobsString(), "trash_id": mcpJobsString(),
	"error": mcpJobsNullable(mcpJobsProblemSchema),
}, "ordinal", "state", "source", "path", "error")

var mcpJobsConflictSchema = mcpJobsObject(map[string]any{
	"ordinal": mcpJobsInt(), "token": mcpJobsString(), "source": mcpJobsString(), "path": mcpJobsString(),
	"target_kind": mcpJobsString(), "choices": mcpJobsArray(mcpJobsString()),
}, "ordinal", "token", "source", "path", "target_kind", "choices")

func mcpJobsStatusSchema(control bool) map[string]any {
	props := make(map[string]any, len(mcpJobsSummaryFields)+12)
	for k, v := range mcpJobsSummaryFields {
		props[k] = v
	}
	props["completed_items"] = mcpJobsInt()
	props["total_items"] = mcpJobsNullable(mcpJobsInt())
	props["copied_bytes"] = mcpJobsInt()
	props["total_bytes"] = mcpJobsNullable(mcpJobsInt())
	props["percent"] = mcpJobsNullable(map[string]any{"type": "number", "minimum": 0, "maximum": 100})
	props["error"] = mcpJobsNullable(mcpJobsProblemSchema)
	props["conflict"] = mcpJobsNullable(mcpJobsConflictSchema)
	props["items"] = mcpJobsArray(mcpJobsItemSchema)
	props["truncated"] = mcpJobsBool()
	props["next_cursor"] = mcpJobsNullable(mcpJobsString())
	if control {
		props["restore_job_id"] = mcpJobsString()
	}
	return mcpJobsObject(props, "job_id", "kind", "state", "updated_at", "actions", "completed_items",
		"total_items", "copied_bytes", "total_bytes", "percent", "error", "conflict", "items", "truncated", "next_cursor")
}

var mcpJobsAcceptedSchema = mcpJobsObject(map[string]any{
	"job_id": mcpJobsString(), "state": mcpJobsString(),
}, "job_id", "state")

func mcpJobsPageSchema(item map[string]any) map[string]any {
	return mcpJobsObject(map[string]any{
		"items": mcpJobsArray(item), "truncated": mcpJobsBool(), "next_cursor": mcpJobsNullable(mcpJobsString()),
	}, "items", "truncated", "next_cursor")
}

func mcpJobsPageArgs(props map[string]any) map[string]any {
	props["limit"] = map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "default": 50}
	props["cursor"] = mcpJobsString()
	return props
}

type mcpJobPage struct {
	Limit  int    `json:"limit"`
	Cursor string `json:"cursor"`
}

type mcpJobQuery struct {
	mcpJobPage
	Source string `json:"source"`
	Kind   string `json:"kind"`
	State  string `json:"state"`
	JobID  string `json:"job_id"`
}

type mcpJobControlArgs struct {
	RequestID   string `json:"request_id"`
	JobID       string `json:"job_id"`
	Action      string `json:"action"`
	Token       string `json:"token"`
	Choice      string `json:"choice"`
	ApplyAll    *bool  `json:"apply_all"`
	Ordinal     *int   `json:"ordinal"`
	Destination string `json:"destination"`
}

func init() {
	read := []MCPScope{MCPScopeRead}
	RegisterMCPTool(MCPTool{
		Name: "list_jobs", Description: "List Finder jobs owned by your account and visible to this grant.",
		Scopes: read, Annotations: MCPToolAnnotations{ReadOnlyHint: true},
		InputSchema: mcpJobsObject(mcpJobsPageArgs(map[string]any{
			"state": mcpJobsString(), "kind": mcpJobsString(), "source": mcpJobsString(),
		})),
		OutputSchema: mcpJobsPageSchema(mcpJobsSummarySchema), Handler: mcpListJobs,
	})
	RegisterMCPTool(MCPTool{
		Name: "get_job_status", Description: "Get progress, available actions, conflicts and per-item Finder results.",
		Scopes: read, Annotations: MCPToolAnnotations{ReadOnlyHint: true},
		InputSchema:  mcpJobsObject(mcpJobsPageArgs(map[string]any{"job_id": mcpJobsString()}), "job_id"),
		OutputSchema: mcpJobsStatusSchema(false), Handler: mcpGetJob,
	})
	RegisterMCPTool(MCPTool{
		Name: "control_job",
		Description: "Control a Finder background job. Before cancelling, ask the human to confirm that the unfinished work should stop. Already committed items are retained. " +
			"Before restarting, explain which unfinished items will be redone from the beginning. Completed items are retained. " +
			"For a collision, have the human explicitly choose one of the current choices, then send that choice with the current conflict token. " +
			"Use apply_all only if the human also selected that option for matching collisions in this job.",
		Scopes: read, Annotations: MCPToolAnnotations{DestructiveHint: true},
		InputSchema: mcpJobsObject(map[string]any{
			"job_id": mcpJobsString(), "action": mcpJobsEnum("pause", "resume", "restart", "cancel", "resolve", "retarget", "undo"),
			"token": mcpJobsString(), "choice": mcpJobsEnum("keepBoth", "skip", "replace", "merge"),
			"apply_all": mcpJobsBool(), "ordinal": mcpJobsInt(), "destination": mcpJobsString(),
		}, "job_id", "action"),
		OutputSchema: mcpJobsStatusSchema(true), Authorize: mcpAuthorizeControlJob,
		ReplayAuthorize: mcpReplayJobControl, Handler: mcpControlJob,
	})
}

func mcpJobsFailure(err error) *MCPError {
	if err == nil {
		return nil
	}
	var mcpErr *MCPError
	if errors.As(err, &mcpErr) {
		return mcpErr
	}
	if errors.Is(err, state.ErrFinderPurgeConfirmation) {
		return &MCPError{Code: "CONFIRMATION_REQUIRED", Message: "Approve a fresh purge preview in Finder.", NextAction: "confirm_in_finder"}
	}
	if errors.Is(err, state.ErrCopyAction) {
		return &MCPError{Code: "CONFLICT", Message: "The Finder job state changed.", NextAction: "get_job_status"}
	}
	code, _ := state.FinderJobError(err)
	return mcpJobProblem(code)
}

func mcpJobProblem(code int) *MCPError {
	switch code {
	case 400:
		return &MCPError{Code: "PATH_INVALID", Message: "Use an available Finder path or identifier.", NextAction: "check_path"}
	case 403:
		return mcpPermissionDenied()
	case 404:
		return &MCPError{Code: "NOT_FOUND", Message: "Finder item or job is unavailable.", NextAction: "check_identifier"}
	case 409:
		return &MCPError{Code: "CONFLICT", Message: "A Finder item, request or job decision changed.", NextAction: "get_job_status"}
	case 413:
		return &MCPError{Code: "LIMIT_EXCEEDED", Message: "The operation exceeded a Finder limit.", NextAction: "reduce_operation"}
	case 422:
		return &MCPError{Code: "PATH_INVALID", Message: "Finder could not use the destination.", NextAction: "choose_destination"}
	case 461:
		return &MCPError{Code: "ARCHIVE_UNSAFE", Message: "Finder rejected an unsafe archive.", NextAction: "check_archive"}
	case 501:
		return &MCPError{Code: "UNSUPPORTED", Message: "The Finder executor is unavailable.", NextAction: "check_server"}
	case 503:
		return &MCPError{Code: "SOURCE_OFFLINE", Message: "Finder source is unavailable.", Retryable: true, NextAction: "check_source"}
	case 507:
		return &MCPError{Code: "QUOTA_EXCEEDED", Message: "Finder storage or quota is exhausted.", NextAction: "check_quota"}
	default:
		return mcpInternalError()
	}
}

func mcpJobsDigest(value any) string {
	b, _ := json.Marshal(value)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func mcpJobsPaginate[T any](p *MCPPrincipal, name string, q mcpJobQuery, snapshot string, rows []T) ([]T, *string, *MCPError) {
	cursor := q.Cursor
	q.Cursor = ""
	if q.Limit == 0 {
		q.Limit = 50
	}
	if q.Limit < 1 || q.Limit > 100 {
		return nil, nil, mcpInvalidArguments()
	}
	first, failure := p.DecodeCursor(name, q, snapshot, cursor)
	if failure != nil {
		return nil, nil, failure
	}
	if first < 0 || first > len(rows) {
		return nil, nil, &MCPError{Code: "CURSOR_EXPIRED", Message: "The Finder snapshot expired.", NextAction: "restart_pagination"}
	}
	last := first + q.Limit
	if last > len(rows) {
		last = len(rows)
	}
	if last == len(rows) {
		return rows[first:last], nil, nil
	}
	next, failure := p.EncodeCursor(name, q, snapshot, last)
	return rows[first:last], next, failure
}

func mcpJobLookup(ctx context.Context, p *MCPPrincipal, id, action string) (state.CopyJob, *MCPError) {
	if _, err := uuid.Parse(id); err != nil {
		return state.CopyJob{}, mcpInvalidArguments()
	}
	j, err := state.FinderJobByID(p.User.ID, id)
	if err == nil && action != "submission" {
		if e := state.AuthorizeFinderMCPJob(ctx, p.User.ID, p.GrantRef(), j, ""); e != nil {
			return j, mcpJobProblem(404)
		}
	}
	if err == nil && action != "" {
		err = state.AuthorizeFinderMCPJob(ctx, p.User.ID, p.GrantRef(), j, action)
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || action == "" {
			return j, mcpJobProblem(404)
		}
		return j, mcpJobsFailure(err)
	}
	return j, nil
}

func mcpJobActions(ctx context.Context, p *MCPPrincipal, j state.CopyJob) []string {
	actions := make([]string, 0, len(j.Actions))
	for _, a := range j.Actions {
		switch a {
		case "pause", "cancel":
			actions = append(actions, a)
		case "resume", "restart", "resolve", "retarget":
			if state.AuthorizeFinderMCPJob(ctx, p.User.ID, p.GrantRef(), j, a) == nil {
				actions = append(actions, a)
			}
		case "undo":
			if mcpCanUndoJob(p, j) == nil {
				actions = append(actions, a)
			}
		}
	}
	return actions
}

func mcpCanUndoJob(p *MCPPrincipal, j state.CopyJob) *MCPError {
	if j.Kind != "trash" {
		return mcpJobsFailure(state.ErrCopyAction)
	}
	for _, t := range state.JobTargets(j) {
		if fail := p.RequireSubtree(MCPScopeCreate, t.FromSource, t.FromPath); fail != nil {
			return fail
		}
	}
	return nil
}

func mcpJobSummary(ctx context.Context, p *MCPPrincipal, j state.CopyJob) map[string]any {
	return map[string]any{
		"job_id": j.ID, "kind": j.Kind, "state": j.State, "updated_at": time.UnixMilli(j.Updated).UTC().Format(time.RFC3339Nano),
		"actions": mcpJobActions(ctx, p, j),
	}
}

func mcpListJobs(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	var q mcpJobQuery
	if json.Unmarshal(raw, &q) != nil {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	if q.Source != "" && !p.CanSeeSource(q.Source) {
		return MCPToolResult{}, mcpPermissionDenied()
	}
	var err error
	ctx, err = state.FinderMCPJobContext(ctx, p.User.ID, p.GrantRef())
	if err != nil {
		return MCPToolResult{}, mcpJobsFailure(err)
	}
	jobs, err := state.FinderJobs(p.User.ID)
	if err != nil {
		return MCPToolResult{}, mcpJobsFailure(err)
	}
	rows := make([]map[string]any, 0)
	for _, j := range jobs {
		if q.State != "" && q.State != j.State || q.Kind != "" && q.Kind != j.Kind {
			continue
		}
		if q.Source != "" && !slices.ContainsFunc(state.JobTargets(j), func(t state.CopyTarget) bool {
			return t.FromSource == q.Source || t.ToSource == q.Source
		}) {
			continue
		}
		if state.AuthorizeFinderMCPJob(ctx, p.User.ID, p.GrantRef(), j, "") == nil {
			rows = append(rows, mcpJobSummary(ctx, p, j))
		}
	}
	page, next, failure := mcpJobsPaginate(p, "list_jobs", q, mcpJobsDigest(rows), rows)
	return MCPToolResult{StructuredContent: map[string]any{"items": page, "truncated": next != nil, "next_cursor": next}}, failure
}

func mcpGetJob(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	var q mcpJobQuery
	if json.Unmarshal(raw, &q) != nil {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	ctx, err := state.FinderMCPJobContext(ctx, p.User.ID, p.GrantRef())
	if err != nil {
		return MCPToolResult{}, mcpJobsFailure(err)
	}
	j, failure := mcpJobLookup(ctx, p, q.JobID, "")
	if failure != nil {
		return MCPToolResult{}, failure
	}
	return mcpJobStatus(ctx, p, j, q)
}

func mcpJobStatus(ctx context.Context, p *MCPPrincipal, j state.CopyJob, q mcpJobQuery) (MCPToolResult, *MCPError) {
	result := mcpJobSummary(ctx, p, j)
	result["completed_items"], result["total_items"] = j.Completed, j.Count
	result["copied_bytes"], result["total_bytes"] = int64(0), nil
	result["percent"], result["error"], result["conflict"] = nil, nil, nil
	if j.Kind == "copy" {
		result["copied_bytes"] = j.Copied
		if j.Known {
			result["total_bytes"] = j.Total
			if j.Total > 0 {
				result["percent"] = math.Min(100.0, 100*float64(j.Copied)/float64(j.Total))
			}
		}
	} else if j.Count > 0 {
		result["percent"] = math.Min(100.0, 100*float64(j.Completed)/float64(j.Count))
	}
	if j.State == "completed" {
		result["percent"] = 100
	}
	var problem *MCPError
	if j.State == "failed" {
		problem = mcpJobProblem(j.Code)
		if j.Conflict != nil {
			problem = mcpJobProblem(409)
		}
		if j.Code == 0 {
			switch {
			case j.Restart:
				problem = &MCPError{Code: "CONFLICT", Message: "The incomplete copy must restart.", NextAction: "restart", Retryable: true}
			case strings.Contains(j.Reason, state.ErrFinderPermission.Error()):
				problem = mcpPermissionDenied()
			}
		}
		result["error"] = problem
	}
	if c := j.Conflict; c != nil {
		choices := slices.DeleteFunc(slices.Clone(c.Choices), func(choice string) bool {
			return choice == "replace" && (p.RequireSubtree(MCPScopeDelete, c.Source, c.Path) != nil ||
				p.RequireSubtree(MCPScopeModify, c.Source, c.Path) != nil)
		})
		result["conflict"] = map[string]any{
			"ordinal": c.Ordinal, "token": c.Token, "source": c.Source, "path": c.Path,
			"target_kind": c.TargetKind, "choices": choices,
		}
	}
	rows := make([]map[string]any, 0)
	for first := 0; ; {
		page, err := state.FinderJobItems(p.User.ID, j.ID, first)
		if err != nil {
			return MCPToolResult{}, mcpJobsFailure(err)
		}
		for _, item := range page.Items {
			if p.RequireSubtree(MCPScopeRead, item.Source, item.Path) != nil ||
				item.ToPath != "" && p.RequireSubtree(MCPScopeRead, item.ToSource, item.ToPath) != nil {
				return MCPToolResult{}, mcpJobProblem(404)
			}
			row := map[string]any{"ordinal": item.Ordinal, "state": item.State, "source": item.Source, "path": item.Path, "error": nil}
			if item.ToPath != "" {
				row["to_source"], row["to_path"] = item.ToSource, item.ToPath
			}
			if item.TrashID != "" {
				row["trash_id"] = item.TrashID
			}
			if item.Error {
				row["error"] = problem
			}
			rows = append(rows, row)
		}
		if page.Next == nil {
			break
		}
		first = *page.Next
	}
	current, err := state.FinderJobByID(p.User.ID, j.ID)
	if err != nil {
		return MCPToolResult{}, mcpJobsFailure(err)
	}
	if current.Updated != j.Updated || current.Count != j.Count || current.State != j.State || current.Completed != j.Completed {
		code := "CONFLICT"
		if q.Cursor != "" {
			code = "CURSOR_EXPIRED"
		}
		return MCPToolResult{}, &MCPError{Code: code, Message: "The Finder job changed during this read.", Retryable: true, NextAction: "get_job_status"}
	}
	page, next, failure := mcpJobsPaginate(p, "get_job_status", q, mcpJobsDigest([]any{result, rows}), rows)
	result["items"], result["truncated"], result["next_cursor"] = page, next != nil, next
	return MCPToolResult{StructuredContent: result}, failure
}

func mcpDecodeControl(raw json.RawMessage) (mcpJobControlArgs, *MCPError) {
	var a mcpJobControlArgs
	if json.Unmarshal(raw, &a) != nil {
		return a, mcpInvalidArguments()
	}
	switch a.Action {
	case "resolve":
		if a.Token == "" || a.Choice == "" || a.Ordinal != nil || a.Destination != "" {
			return a, mcpInvalidArguments()
		}
	case "retarget":
		if a.Ordinal == nil || a.Destination == "" || a.Token != "" || a.Choice != "" || a.ApplyAll != nil {
			return a, mcpInvalidArguments()
		}
	case "pause", "resume", "restart", "cancel", "undo":
		if a.Token != "" || a.Choice != "" || a.ApplyAll != nil || a.Ordinal != nil || a.Destination != "" {
			return a, mcpInvalidArguments()
		}
	default:
		return a, mcpInvalidArguments()
	}
	return a, nil
}

func mcpControlChecks(p *MCPPrincipal, j state.CopyJob, a mcpJobControlArgs) *MCPError {
	if a.Action == "undo" {
		return mcpCanUndoJob(p, j)
	}
	if a.Action == "retarget" {
		targets := state.JobTargets(j)
		if *a.Ordinal < 0 || *a.Ordinal >= len(targets) || j.Kind != "restore" {
			return mcpJobsFailure(state.ErrCopyAction)
		}
		return p.RequireSubtree(MCPScopeCreate, targets[*a.Ordinal].ToSource, a.Destination)
	}
	if a.Action == "resolve" && a.Choice == "replace" && j.Conflict != nil {
		if failure := p.RequireSubtree(MCPScopeDelete, j.Conflict.Source, j.Conflict.Path); failure != nil {
			return failure
		}
		return p.RequireSubtree(MCPScopeModify, j.Conflict.Source, j.Conflict.Path)
	}
	return nil
}

func mcpControlJobLookup(ctx context.Context, p *MCPPrincipal, a mcpJobControlArgs) (state.CopyJob, *MCPError) {
	action := a.Action
	if action == "undo" {
		action = ""
	}
	j, failure := mcpJobLookup(ctx, p, a.JobID, action)
	if failure != nil {
		return j, failure
	}
	return j, mcpControlChecks(p, j, a)
}

func mcpAuthorizeControlJob(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) *MCPError {
	a, failure := mcpDecodeControl(raw)
	if failure != nil {
		return failure
	}
	_, failure = mcpControlJobLookup(ctx, p, a)
	return failure
}

func mcpReplayJobControl(ctx context.Context, p *MCPPrincipal, raw json.RawMessage, saved MCPToolResult) *MCPError {
	if failure := mcpAuthorizeControlJob(ctx, p, raw); failure != nil {
		return failure
	}
	if savedRows, ok := saved.StructuredContent["items"].([]any); ok {
		for _, value := range savedRows {
			row, ok := value.(map[string]any)
			if !ok {
				return mcpPermissionDenied()
			}
			source, _ := row["source"].(string)
			path, _ := row["path"].(string)
			toSource, _ := row["to_source"].(string)
			toPath, _ := row["to_path"].(string)
			if p.RequireSubtree(MCPScopeRead, source, path) != nil ||
				toPath != "" && p.RequireSubtree(MCPScopeRead, toSource, toPath) != nil {
				return mcpPermissionDenied()
			}
		}
	}
	if conflict, ok := saved.StructuredContent["conflict"].(map[string]any); ok {
		source, _ := conflict["source"].(string)
		path, _ := conflict["path"].(string)
		if p.RequireSubtree(MCPScopeRead, source, path) != nil {
			return mcpPermissionDenied()
		}
	}
	if id, ok := saved.StructuredContent["restore_job_id"].(string); ok {
		_, failure := mcpJobLookup(ctx, p, id, "submission")
		return failure
	}
	return nil
}

func mcpControlJob(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	a, failure := mcpDecodeControl(raw)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	ctx, err := state.FinderMCPJobContext(ctx, p.User.ID, p.GrantRef())
	if err != nil {
		return MCPToolResult{}, mcpJobsFailure(err)
	}
	j, failure := mcpControlJobLookup(ctx, p, a)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	var restoreID string
	switch a.Action {
	case "undo":
		if !j.Undoable {
			return MCPToolResult{}, mcpJobsFailure(state.ErrCopyAction)
		}
		undo, e := state.CreateFinderJobContext(ctx, p.User, state.FinderJobRequest{
			Kind: "restore", RequestID: a.RequestID, UndoJob: j.ID, GrantRef: p.GrantRef(),
		})
		err, restoreID = e, undo.ID
	case "resolve":
		j, err = state.ResolveFinderMCPConflict(ctx, p.User, p.GrantRef(), j.ID, state.TransferResolution{
			Token: a.Token, Choice: a.Choice, ApplyAll: a.ApplyAll != nil && *a.ApplyAll,
		})
	case "retarget":
		j, err = state.RetargetFinderMCPJob(ctx, p.User, p.GrantRef(), j.ID, *a.Ordinal, a.Destination)
	default:
		j, err = state.ControlFinderMCPJob(ctx, p.User.ID, p.GrantRef(), j.ID, a.Action)
	}
	if err != nil {
		return MCPToolResult{}, mcpJobsFailure(err)
	}
	// The action has committed even if the worker advances while the response is
	// built. Persist a progress response so retry never repeats the control.
	q := mcpJobQuery{JobID: j.ID}
	result, failure := mcpJobStatus(ctx, p, j, q)
	if failure != nil {
		current, e := state.FinderJobByID(p.User.ID, j.ID)
		if e == nil {
			j = current
		}
		result.StructuredContent = mcpJobSummary(ctx, p, j)
		for key, value := range map[string]any{
			"completed_items": j.Completed, "total_items": j.Count, "copied_bytes": int64(0), "total_bytes": nil,
			"percent": nil, "error": nil, "conflict": nil, "items": []any{}, "truncated": false, "next_cursor": nil,
		} {
			result.StructuredContent[key] = value
		}
	}
	if restoreID != "" {
		result.StructuredContent["restore_job_id"] = restoreID
	}
	return result, nil
}

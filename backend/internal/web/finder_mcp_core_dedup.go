package web

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
)

const mcpRetryWindow = 24 * time.Hour

func mcpToolFailure(failure *MCPError) MCPToolResult {
	data, _ := json.Marshal(failure)
	var content map[string]any
	_ = json.Unmarshal(data, &content)
	return MCPToolResult{ResultType: "complete", StructuredContent: content, IsError: true,
		Content: []MCPContent{{Type: "text", Text: string(data)}}}
}

func mcpCompleteTool(tool MCPTool, result MCPToolResult, failure *MCPError) MCPToolResult {
	if failure != nil {
		return mcpToolFailure(failure)
	}
	data, err := json.Marshal(result.StructuredContent)
	var structured map[string]any
	if err != nil || mcpDecodeJSON(data, &structured) != nil || structured == nil || tool.outputValidator.Validate(structured) != nil {
		return mcpToolFailure(mcpInternalError())
	}
	result.ResultType = "complete"
	if len(result.Content) == 0 {
		result.Content = []MCPContent{{Type: "text", Text: string(data)}}
	}
	return result
}

func mcpCheckToolScopes(p *MCPPrincipal, tool MCPTool) *MCPError {
	allScopes, anyScopes := tool.requiredScopes(p)
	if failure := p.RequireScopes(allScopes...); failure != nil {
		return failure
	}
	var failure *MCPError
	for _, scope := range anyScopes {
		failure = p.RequireScopes(scope)
		if failure == nil {
			return nil
		}
	}
	return failure
}

func mcpRunTool(r *http.Request, p *MCPPrincipal, tool MCPTool, arguments json.RawMessage) (MCPToolResult, *MCPError) {
	if failure := mcpCheckToolScopes(p, tool); failure != nil {
		return MCPToolResult{}, failure
	}
	if len(arguments) == 0 {
		arguments = json.RawMessage("{}")
	}
	var args map[string]any
	if mcpDecodeJSON(arguments, &args) != nil || args == nil || tool.inputValidator.Validate(args) != nil {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	if tool.Annotations.ReadOnlyHint {
		if tool.Authorize != nil {
			if failure := tool.Authorize(r.Context(), p, arguments); failure != nil {
				return MCPToolResult{}, failure
			}
		}
		result, failure := tool.Handler(r.Context(), p, arguments)
		return mcpCompleteTool(tool, result, failure), nil
	}

	needID := tool.RequiresRequestID == nil || tool.RequiresRequestID(arguments)
	inputID, hasID := args["request_id"]
	if !hasID && needID {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	if !needID && !hasID {
		if tool.Authorize != nil {
			if failure := tool.Authorize(r.Context(), p, arguments); failure != nil {
				return MCPToolResult{}, failure
			}
		}
		result, failure := tool.Handler(r.Context(), p, arguments)
		return mcpCompleteTool(tool, result, failure), nil
	}
	id, ok := inputID.(string)
	requestUUID, err := uuid.Parse(id)
	if !ok || err != nil || requestUUID == uuid.Nil || len(id) != 36 || !strings.EqualFold(id, requestUUID.String()) {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	args["request_id"] = requestUUID.String()
	canonical, err := json.Marshal(args)
	if err != nil {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	return mcpDeduplicateTool(r, p, tool, canonical, requestUUID.String())
}

func mcpDeduplicateTool(r *http.Request, p *MCPPrincipal, tool MCPTool, arguments json.RawMessage, id string) (MCPToolResult, *MCPError) {
	ctx := r.Context()
	aead, err := mcpCipher("request-result")
	if err != nil {
		return MCPToolResult{}, mcpInternalError()
	}
	record := state.FinderMCPRequest{
		Owner: p.User.ID, ID: id, Tool: tool.Name, Binding: p.mcpGrantBinding(),
		Digest:  base64.RawURLEncoding.EncodeToString(mcpMAC(mcpKey("request-arguments"), arguments)),
		Updated: time.Now().Unix(),
	}
	event := state.FinderMCPAuditEvent{
		Owner: p.User.ID, ClientID: p.clientID, Tool: tool.Name, RequestID: id, At: record.Updated,
	}
	if ip := GetRemoteIP(r); ip != "" {
		event.SourceIP = ip
	}
	previous, err := state.FinderMCPPreviousRequest(ctx, p.User.ID, id)
	if err == nil {
		return mcpReplayRequest(ctx, p, tool, arguments, record, previous, event)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return MCPToolResult{}, mcpInternalError()
	}
	if tool.Authorize != nil {
		if failure := tool.Authorize(ctx, p, arguments); failure != nil {
			event.Outcome = "denied"
			_ = state.RecordFinderMCPAudit(ctx, event)
			return MCPToolResult{}, failure
		}
	}
	event.Outcome = "started"
	reserved, err := state.ReserveFinderMCPRequest(ctx, record, event)
	if err != nil {
		return MCPToolResult{}, mcpInternalError()
	}
	if !reserved {
		previous, err := state.FinderMCPPreviousRequest(ctx, p.User.ID, id)
		if err != nil {
			return MCPToolResult{}, mcpInternalError()
		}
		return mcpReplayRequest(ctx, p, tool, arguments, record, previous, event)
	}
	handlerResult, handlerFailure := tool.Handler(ctx, p, arguments)
	result := mcpCompleteTool(tool, handlerResult, handlerFailure)
	wire, err := json.Marshal(result)
	if err != nil {
		return MCPToolResult{}, mcpInternalError()
	}
	record.Result = aead.Seal(nil, nil, wire, mcpResultAAD(record))
	record.JobID = mcpResultJobID(result)
	record.Updated = time.Now().Unix()
	event.JobID, event.At, event.Outcome = record.JobID, record.Updated, "success"
	if result.IsError {
		event.Outcome = "error"
	}
	// A response may have been dropped after the side effect. Persist the
	// original outcome even if the HTTP request has since been cancelled.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := state.FinishFinderMCPRequest(saveCtx, record, event); err != nil {
		return MCPToolResult{}, mcpInternalError()
	}
	return result, nil
}

func mcpReplayRequest(ctx context.Context, p *MCPPrincipal, tool MCPTool, arguments json.RawMessage,
	wanted, previous state.FinderMCPRequest, event state.FinderMCPAuditEvent) (MCPToolResult, *MCPError) {
	conflict := &MCPError{Code: "CONFLICT", Message: "This request ID was already used for a different operation.", NextAction: "check_status"}
	event.At = time.Now().Unix()
	if previous.Binding != wanted.Binding {
		return MCPToolResult{}, mcpPermissionDenied()
	}
	if previous.Tool != wanted.Tool || previous.Digest != wanted.Digest {
		event.Outcome = "conflict"
		_ = state.RecordFinderMCPAudit(ctx, event)
		return MCPToolResult{}, conflict
	}
	if len(previous.Result) == 0 {
		return MCPToolResult{}, &MCPError{Code: "CONFLICT", Message: "The original result is pending or unknown.", NextAction: "check_status"}
	}
	if mcpRequestExpired(previous) {
		return MCPToolResult{}, &MCPError{Code: "CONFLICT", Message: "The recovery window has expired.", NextAction: "check_status"}
	}
	aead, err := mcpCipher("request-result")
	if err != nil {
		return MCPToolResult{}, mcpInternalError()
	}
	data, err := aead.Open(nil, nil, previous.Result, mcpResultAAD(previous))
	var result MCPToolResult
	if err != nil || mcpDecodeJSON(data, &result) != nil {
		return MCPToolResult{}, mcpInternalError()
	}
	var failure *MCPError
	switch {
	case tool.ReplayAuthorize != nil:
		failure = tool.ReplayAuthorize(ctx, p, arguments, result)
	case tool.Authorize != nil:
		failure = tool.Authorize(ctx, p, arguments)
	default:
		failure = mcpPermissionDenied()
	}
	if failure != nil {
		event.Outcome = "denied"
		_ = state.RecordFinderMCPAudit(ctx, event)
		return MCPToolResult{}, failure
	}
	event.JobID, event.Outcome = previous.JobID, "replayed"
	if err := state.RecordFinderMCPAudit(ctx, event); err != nil {
		return MCPToolResult{}, mcpInternalError()
	}
	return result, nil
}

func mcpResultAAD(record state.FinderMCPRequest) []byte {
	return fmt.Appendf(nil, "%d/%s/%s/%s/%s", record.Owner, record.ID, record.Tool, record.Binding, record.Digest)
}

func mcpResultJobID(result MCPToolResult) string {
	for _, field := range []string{"restore_job_id", "job_id"} {
		if id, ok := result.StructuredContent[field].(string); ok {
			if parsed, err := uuid.Parse(id); err == nil && parsed.String() == id {
				return id
			}
		}
	}
	return ""
}

func mcpRequestExpired(record state.FinderMCPRequest) bool {
	cutoff := time.Now().Add(-mcpRetryWindow).Unix()
	if record.Updated >= cutoff {
		return false
	}
	if record.JobID == "" {
		return true
	}
	job, err := state.FinderJobByID(record.Owner, record.JobID)
	if err != nil {
		return false
	}
	// Failed jobs can still expose retry, conflict resolution or retargeting.
	return (job.State == "completed" || job.State == "cancelled") && job.Updated < cutoff*1000
}

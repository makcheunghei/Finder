package web

import (
	"bytes"
	"context"
	"encoding/json"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
)

const (
	mcpMaxStreams        = 64
	mcpMaxStreamsPerUser = 4
	mcpStreamWriteLimit  = 5 * time.Second
	mcpToolStreamLimit   = 2 * time.Minute
)

var mcpStreams = struct {
	sync.Mutex
	total  int
	owners map[uint64]int
}{owners: make(map[uint64]int)}

func mcpAcquireStream(owner uint64) bool {
	mcpStreams.Lock()
	defer mcpStreams.Unlock()
	if mcpStreams.total >= mcpMaxStreams || mcpStreams.owners[owner] >= mcpMaxStreamsPerUser {
		return false
	}
	mcpStreams.total++
	mcpStreams.owners[owner]++
	return true
}

func mcpReleaseStream(owner uint64) {
	mcpStreams.Lock()
	defer mcpStreams.Unlock()
	mcpStreams.total--
	mcpStreams.owners[owner]--
	if mcpStreams.owners[owner] == 0 {
		delete(mcpStreams.owners, owner)
	}
}

func mcpAcceptsSSE(headers []string) bool {
	for _, header := range headers {
		for _, part := range strings.Split(header, ",") {
			media, parameters, err := mime.ParseMediaType(strings.TrimSpace(part))
			if err != nil || media != "text/event-stream" {
				continue
			}
			if quality, exists := parameters["q"]; !exists {
				return true
			} else if q, err := strconv.ParseFloat(quality, 64); err == nil && q > 0 && q <= 1 {
				return true
			}
		}
	}
	return false
}

type mcpEventStream struct {
	ctx        context.Context
	writer     http.ResponseWriter
	controller *http.ResponseController
	started    bool
}

func mcpNewEventStream(w http.ResponseWriter, ctx context.Context) *mcpEventStream {
	underlying := w
	if logged, ok := w.(*ResponseWriterWrapper); ok {
		// Use the original controller so deadlines and flush errors survive logging.
		underlying = logged.ResponseWriter
	}
	if _, ok := underlying.(http.Flusher); !ok {
		return nil
	}
	return &mcpEventStream{ctx: ctx, writer: w, controller: http.NewResponseController(underlying)}
}

func (s *mcpEventStream) frame(frame []byte) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if !s.started {
		header := s.writer.Header()
		header.Set("Content-Type", "text/event-stream")
		header.Set("Cache-Control", "private, no-store, no-transform")
		header.Set("X-Accel-Buffering", "no")
		header.Add("Vary", "Accept")
		s.started = true
	}
	if err := s.controller.SetWriteDeadline(time.Now().Add(mcpStreamWriteLimit)); err == nil {
		defer func() { _ = s.controller.SetWriteDeadline(time.Time{}) }()
	}
	if _, err := s.writer.Write(frame); err != nil {
		return err
	}
	return s.controller.Flush()
}

func (s *mcpEventStream) send(data any) error {
	wire, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return s.sendJSON(wire)
}

func (s *mcpEventStream) sendJSON(wire []byte) error {
	var frame bytes.Buffer
	frame.WriteString("event: message\n")
	for _, line := range bytes.Split(bytes.TrimSpace(wire), []byte{'\n'}) {
		frame.WriteString("data: ")
		frame.Write(line)
		frame.WriteByte('\n')
	}
	frame.WriteByte('\n')
	return s.frame(frame.Bytes())
}

func (s *mcpEventStream) notify(method string, params map[string]any) error {
	return s.send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

// mcpStreamResultWriter frames the same JSON-RPC result as a normal tool response.
type mcpStreamResultWriter struct {
	stream *mcpEventStream
	header http.Header
}

func (w mcpStreamResultWriter) Header() http.Header { return w.header }
func (mcpStreamResultWriter) WriteHeader(int)       {}
func (w mcpStreamResultWriter) Write(wire []byte) (int, error) {
	if err := w.stream.sendJSON(wire); err != nil {
		return 0, err
	}
	return len(wire), nil
}

func mcpStreamPrincipal(ctx context.Context, r *http.Request, initial *MCPPrincipal) (*MCPPrincipal, *MCPError) {
	token, _ := mcpBearer(r)
	fresh, failure := mcpAuthenticate(ctx, token)
	if failure != nil {
		return nil, failure
	}
	if fresh.mcpGrantBinding() != initial.mcpGrantBinding() {
		return nil, mcpPermissionDenied()
	}
	return fresh, nil
}

func mcpStreamPolicy(p *MCPPrincipal) (string, error) {
	acl, err := state.FinderMCPACLRevision(p.User)
	if err != nil {
		return "", err
	}
	return mcpGrantDigest(p.mcpGrantPolicy(), p.User.Permissions, p.User.BackendScopes, p.User.BackendSourcePermissions, acl), nil
}

func mcpStreamContext(ctx context.Context, expires time.Time, limit time.Duration) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(limit)
	if !expires.IsZero() && expires.Before(deadline) {
		deadline = expires
	}
	return context.WithDeadline(ctx, deadline)
}

func mcpDispatchStreamTool(w http.ResponseWriter, r *http.Request, request mcpRPCRequest, params mcpRPCParams, p *MCPPrincipal, tool MCPTool, protocol string) bool {
	raw, hasToken := params.Meta["progressToken"]
	if !hasToken {
		return false
	}
	if len(raw) == 0 || !mcpValidRPCID(raw) {
		mcpWriteRPCError(w, http.StatusBadRequest, request.ID, -32602, "Invalid progress token", nil)
		return true
	}
	if !mcpAcceptsSSE(r.Header.Values("Accept")) {
		return false
	}
	stream := mcpNewEventStream(w, r.Context())
	if stream == nil || !mcpAcquireStream(p.User.ID) {
		return false
	}
	defer mcpReleaseStream(p.User.ID)
	policy, err := mcpStreamPolicy(p)
	if err != nil {
		return false
	}
	ctx, cancel := mcpStreamContext(r.Context(), p.expires, mcpToolStreamLimit)
	defer cancel()
	stream.ctx = ctx
	// This stage is reached after normal argument validation, authorization and
	// request ID handling. Background work is tracked separately after this call.
	handler := tool.Handler
	tool.Handler = func(ctx context.Context, principal *MCPPrincipal, args json.RawMessage) (MCPToolResult, *MCPError) {
		if ctx.Err() == nil && stream.notify("notifications/progress", map[string]any{
			"progressToken": raw, "progress": 1, "message": "Finder is executing the tool.",
		}) != nil {
			cancel()
		}
		return handler(ctx, principal, args)
	}
	value, failure := mcpRunTool(r.WithContext(ctx), p, tool, params.Arguments)
	if ctx.Err() != nil {
		if r.Context().Err() == nil && !stream.started {
			mcpWriteRPCError(w, http.StatusServiceUnavailable, request.ID, -32603, "Finder tool stream ended", nil)
		}
		return true
	}
	if failure != nil {
		if failure.missingScope != "" && !stream.started {
			mcpChallenge(w, http.StatusForbidden, "insufficient_scope", failure.missingScope)
			return true
		}
		value = mcpToolFailure(failure)
	}
	fresh, failure := mcpStreamPrincipal(ctx, r, p)
	if failure != nil {
		if !stream.started && r.Context().Err() == nil {
			if failure.Code == "AUTH_UNAVAILABLE" {
				http.Error(w, failure.Message, http.StatusServiceUnavailable)
			} else {
				mcpChallenge(w, http.StatusUnauthorized, "invalid_token", mcpInitialScope)
			}
		}
		return true
	}
	if current, err := mcpStreamPolicy(fresh); err != nil || current != policy {
		// A successful mutation can itself change the ACL. Reuse the same
		// authorization used when returning its persisted result on a retry.
		if err != nil || !mcpCanReturnChangedToolResult(ctx, fresh, tool, params.Arguments, value) {
			_ = stream.send(map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": mcpRPCError{
				Code: -32603, Message: "Finder authorization changed during the tool call.",
			}})
			return true
		}
	}
	if ctx.Err() == nil {
		mcpWriteToolResult(mcpStreamResultWriter{stream, make(http.Header)}, request.ID, &value, protocol)
	} else if !stream.started && r.Context().Err() == nil {
		mcpWriteRPCError(w, http.StatusServiceUnavailable, request.ID, -32603, "Finder tool stream ended", nil)
	}
	return true
}

func mcpCanReturnChangedToolResult(ctx context.Context, p *MCPPrincipal, tool MCPTool, args json.RawMessage, value MCPToolResult) bool {
	if ctx.Err() != nil || tool.Annotations.ReadOnlyHint || mcpCheckToolScopes(p, tool) != nil {
		return false
	}
	if tool.ReplayAuthorize != nil {
		return tool.ReplayAuthorize(ctx, p, args, value) == nil
	}
	return tool.Authorize != nil && tool.Authorize(ctx, p, args) == nil
}

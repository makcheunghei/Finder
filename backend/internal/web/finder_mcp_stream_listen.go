package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
)

const (
	mcpListenLimit     = 5 * time.Minute
	mcpListenInterval  = 2 * time.Second
	mcpListenKeepAlive = 15 * time.Second
	mcpMaxResourceURIs = 8
	mcpSubscriptionID  = "io.modelcontextprotocol/subscriptionId"
)

type mcpListenFilter struct {
	ToolsListChanged      bool     `json:"toolsListChanged,omitempty"`
	ResourceSubscriptions []string `json:"resourceSubscriptions,omitempty"`
}

type mcpWatchedJob struct {
	uri, id, fingerprint string
}

type mcpSubscription struct {
	stream *mcpEventStream
	id     json.RawMessage
	tools  []string
	jobs   []mcpWatchedJob
	policy string
	closed bool
}

func mcpListen(w http.ResponseWriter, r *http.Request, request mcpRPCRequest, initial *MCPPrincipal) {
	if !mcpAcceptsSSE(r.Header.Values("Accept")) {
		w.WriteHeader(http.StatusNotAcceptable)
		return
	}
	var params struct {
		Notifications *mcpListenFilter `json:"notifications"`
	}
	if err := mcpDecodeJSON(request.Params, &params); err != nil || params.Notifications == nil ||
		len(params.Notifications.ResourceSubscriptions) > mcpMaxResourceURIs {
		mcpWriteRPCError(w, http.StatusBadRequest, request.ID, -32602, "Invalid subscription filters", nil)
		return
	}
	stream := mcpNewEventStream(w, r.Context())
	if stream == nil {
		w.WriteHeader(http.StatusNotAcceptable)
		return
	}
	if !mcpAcquireStream(initial.User.ID) {
		w.Header().Set("Retry-After", "2")
		mcpWriteRPCError(w, http.StatusTooManyRequests, request.ID, -32603, "Finder stream limit reached", nil)
		return
	}
	defer mcpReleaseStream(initial.User.ID)
	ctx, cancel := mcpStreamContext(r.Context(), initial.expires, mcpListenLimit)
	defer cancel()
	subscription := mcpSubscription{stream: stream, id: request.ID}
	filter, err := subscription.open(ctx, initial, *params.Notifications)
	if err != nil {
		mcpWriteRPCError(w, http.StatusServiceUnavailable, request.ID, -32603, "Finder subscription unavailable", nil)
		return
	}
	if ctx.Err() != nil || !time.Now().Before(initial.expires) || subscription.notify("notifications/subscriptions/acknowledged", map[string]any{"notifications": filter}) != nil {
		return
	}
	defer func() {
		if errors.Is(context.Cause(r.Context()), http.ErrServerClosed) && time.Now().Before(initial.expires) {
			// The server cancelled the request's work, but can still signal a
			// clean end while the HTTP connection is draining.
			stream.ctx = context.WithoutCancel(r.Context())
			subscription.complete()
		}
	}()
	if !filter.ToolsListChanged && len(filter.ResourceSubscriptions) == 0 {
		subscription.complete()
		return
	}
	poll := time.NewTicker(mcpListenInterval)
	defer poll.Stop()
	lastKeepAlive := time.Now()
	for {
		select {
		case <-ctx.Done():
			if r.Context().Err() == nil && time.Now().Before(initial.expires) {
				subscription.complete()
			}
			return
		case <-poll.C:
			fresh, failure := mcpStreamPrincipal(ctx, r, initial)
			if failure != nil || ctx.Err() != nil {
				return
			}
			if !subscription.refresh(ctx, fresh, filter.ToolsListChanged) {
				return
			}
			if time.Since(lastKeepAlive) >= mcpListenKeepAlive {
				if stream.frame([]byte(": keep-alive\n\n")) != nil {
					return
				}
				lastKeepAlive = time.Now()
			}
		}
	}
}

func (s *mcpSubscription) open(ctx context.Context, p *MCPPrincipal, wanted mcpListenFilter) (mcpListenFilter, error) {
	granted := mcpListenFilter{ToolsListChanged: wanted.ToolsListChanged}
	if granted.ToolsListChanged {
		s.tools = mcpSubscribedTools(p)
	}
	if len(wanted.ResourceSubscriptions) == 0 || p.RequireScopes(MCPScopeRead) != nil {
		return granted, nil
	}
	policy, err := mcpStreamPolicy(p)
	if err != nil {
		return granted, err
	}
	s.policy = policy
	ctx, err = state.FinderMCPJobContext(ctx, p.User.ID, p.GrantRef())
	if err != nil {
		return granted, err
	}
	for _, uri := range wanted.ResourceSubscriptions {
		id, ok := mcpJobResourceID(uri)
		if !ok || slices.Contains(granted.ResourceSubscriptions, uri) {
			continue
		}
		job, failure := mcpJobLookup(ctx, p, id, "")
		if failure == nil {
			s.jobs = append(s.jobs, mcpWatchedJob{uri: uri, id: id, fingerprint: mcpJobsDigest(mcpJobResourceValue(job))})
			granted.ResourceSubscriptions = append(granted.ResourceSubscriptions, uri)
		}
	}
	return granted, ctx.Err()
}

func (s *mcpSubscription) refresh(ctx context.Context, p *MCPPrincipal, watchTools bool) bool {
	if watchTools {
		current := mcpSubscribedTools(p)
		if !slices.Equal(s.tools, current) {
			if ctx.Err() != nil || !time.Now().Before(p.expires) || s.notify("notifications/tools/list_changed", map[string]any{}) != nil {
				return false
			}
			s.tools = current
		}
	}
	if len(s.jobs) == 0 {
		return true
	}
	if p.RequireScopes(MCPScopeRead) != nil {
		s.complete()
		return false
	}
	policy, err := mcpStreamPolicy(p)
	if err != nil {
		return false
	}
	for i := range s.jobs {
		watched := &s.jobs[i]
		job, err := state.FinderJobByID(p.User.ID, watched.id)
		if err != nil {
			s.complete()
			return false
		}
		current := mcpJobsDigest(mcpJobResourceValue(job))
		if s.policy == policy && watched.fingerprint == current {
			continue
		}
		ctx, err = state.FinderMCPJobContext(ctx, p.User.ID, p.GrantRef())
		if err != nil {
			return false
		}
		if state.AuthorizeFinderMCPJob(ctx, p.User.ID, p.GrantRef(), job, "") != nil {
			s.complete()
			return false
		}
		if current != watched.fingerprint {
			if ctx.Err() != nil || !time.Now().Before(p.expires) || s.notify("notifications/resources/updated", map[string]any{"uri": watched.uri}) != nil {
				return false
			}
			watched.fingerprint = current
		}
	}
	s.policy = policy
	return true
}

func mcpSubscribedTools(p *MCPPrincipal) []string {
	var visible []string
	for name, tool := range mcpTools {
		if p.mcpToolVisible(tool) {
			visible = append(visible, name)
		}
	}
	slices.Sort(visible)
	return visible
}

func (s *mcpSubscription) notify(method string, params map[string]any) error {
	params["_meta"] = map[string]any{mcpSubscriptionID: s.id}
	return s.stream.notify(method, params)
}

func (s *mcpSubscription) complete() {
	if s.closed || s.stream.ctx.Err() != nil {
		return
	}
	s.closed = true
	_ = s.stream.send(map[string]any{"jsonrpc": "2.0", "id": s.id, "result": map[string]any{
		"resultType": "complete", "_meta": map[string]any{
			mcpSubscriptionID:                    s.id,
			"io.modelcontextprotocol/serverInfo": mcpServerInfo(),
		},
	}})
}

package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

const (
	mcpStreamPerAccount = 4
	mcpStreamTotal      = 64
	mcpStreamLifetime   = 5 * time.Minute
	mcpStreamPoll       = 2 * time.Second
	mcpStreamKeepalive  = 10 * time.Second
)

func (m *mcpRuntime) stream(owner string) (func(), bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.ctx.Err() != nil || m.streams >= mcpStreamTotal || m.users[owner] >= mcpStreamPerAccount {
		return nil, false
	}
	m.streams++
	m.users[owner]++
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.streams--
		m.users[owner]--
		if m.users[owner] == 0 {
			delete(m.users, owner)
		}
	}, true
}

type mcpStreamWriter struct {
	http.ResponseWriter
	controller *http.ResponseController
}

func mcpOpenStream(w http.ResponseWriter) mcpStreamWriter {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	return mcpStreamWriter{ResponseWriter: w, controller: http.NewResponseController(w)}
}

func (w mcpStreamWriter) write(payload string) error {
	// Refresh the HTTP server's write deadline when a stream emits data.
	// Each individual flush remains bounded if the client stops reading.
	_ = w.controller.SetWriteDeadline(time.Now().Add(2 * mcpStreamKeepalive))
	if _, err := fmt.Fprint(w, payload); err != nil {
		return err
	}
	return w.controller.Flush()
}

func (w mcpStreamWriter) message(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return w.write("event: message\ndata: " + string(raw) + "\n\n")
}

func mcpNotification(method string, params map[string]any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
}

func (a *App) mcpStreamGrant(ctx context.Context, raw string, original mcpGrant) (mcpGrant, bool) {
	live, err := a.mcpBearer(ctx, raw)
	return live, err == nil && live.ID == original.ID && live.Actor.UserID == original.Actor.UserID
}

func (a *App) mcpStartProgress(w http.ResponseWriter, r *http.Request, g mcpGrant, raw, version string, req mcpRPCRequest) bool {
	if _, ok := w.(http.Flusher); !ok {
		return false
	}
	// Resolve static scope failures before writing a successful HTTP stream.
	name, _ := req.params["name"].(string)
	args, _ := req.params["arguments"].(map[string]any)
	for _, tool := range a.mcpTools() {
		if tool.Name == name {
			if allowed, _ := mcpAllowedScopes(g.Scopes, mcpToolRequirements(tool, args)); !allowed {
				return false
			}
			break
		}
	}
	release, ok := a.mcp.stream(g.Actor.UserID)
	if !ok {
		return false
	}
	defer release()
	stream := mcpOpenStream(w)
	token := req.meta["progressToken"]
	started := mcpNotification("notifications/progress", map[string]any{"progressToken": token, "progress": 0})
	if err := stream.message(started); err != nil {
		return true
	}
	ctx, cancel := context.WithCancel(r.Context())
	results := make(chan mcpRPCReply, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		reply, _, _ := a.mcpDispatch(ctx, g, version, req)
		results <- reply
	}()
	defer func() {
		cancel()
		<-done
	}()
	poll := time.NewTicker(mcpStreamPoll)
	defer poll.Stop()
	heartbeat := time.NewTicker(mcpStreamKeepalive)
	defer heartbeat.Stop()
	for {
		select {
		case <-ctx.Done():
			return true
		case <-poll.C:
			if _, ok := a.mcpStreamGrant(ctx, raw, g); !ok {
				return true
			}
		case <-heartbeat.C:
			if err := stream.write(": keep-alive\n\n"); err != nil {
				return true
			}
		case reply := <-results:
			if _, ok := a.mcpStreamGrant(ctx, raw, g); ok {
				_ = stream.message(reply)
			}
			return true
		}
	}
}

func mcpSubscriptionFilter(params map[string]any) (bool, []string, bool) {
	filter, ok := params["notifications"].(map[string]any)
	if !ok {
		return false, nil, false
	}
	var tools bool
	if value, found := filter["toolsListChanged"]; found {
		tools, ok = value.(bool)
		if !ok {
			return false, nil, false
		}
	}
	uris := []string{}
	if value, found := filter["resourceSubscriptions"]; found {
		options, ok := value.([]any)
		if !ok || len(options) > 8 {
			return false, nil, false
		}
		seen := make(map[string]bool, len(options))
		for _, option := range options {
			uri, ok := option.(string)
			if !ok || uri == "" {
				return false, nil, false
			}
			if !seen[uri] {
				seen[uri] = true
				uris = append(uris, uri)
			}
		}
	}
	return tools, uris, true
}

func mcpEventDigest(value any) ([sha256.Size]byte, error) {
	data, err := json.Marshal(value)
	return sha256.Sum256(data), err
}

func (a *App) mcpListen(w http.ResponseWriter, r *http.Request, g mcpGrant, raw string, req mcpRPCRequest, acceptsSSE bool) {
	if _, ok := w.(http.Flusher); !ok || !acceptsSSE {
		fail(w, http.StatusNotAcceptable, "subscriptions require text/event-stream")
		return
	}
	toolsChanged, uris, ok := mcpSubscriptionFilter(req.params)
	if !ok {
		writeJSON(w, http.StatusBadRequest, mcpRPCFailure(req.id, -32602, "invalid subscription filter"))
		return
	}
	if len(uris) != 0 && !g.Scopes["finder:read"] {
		a.mcpWriteReply(w, mcpRPCFailure(req.id, -32602, "insufficient scope"), http.StatusForbidden, []string{"finder:read"})
		return
	}
	release, ok := a.mcp.stream(g.Actor.UserID)
	if !ok {
		mcpRetryAfter(w)
		fail(w, http.StatusTooManyRequests, "too many MCP streams")
		return
	}
	defer release()
	ctx := r.Context()
	last := make(map[string][sha256.Size]byte, len(uris))
	for _, uri := range uris {
		if _, ok := mcpJobResourceID(uri); !ok {
			writeJSON(w, http.StatusOK, mcpRPCFailure(req.id, -32602, "job resource unavailable"))
			return
		}
		result, err := a.mcpResourceRead(ctx, g, uri)
		if err != nil {
			writeJSON(w, http.StatusOK, mcpRPCFailure(req.id, -32602, "job resource unavailable"))
			return
		}
		digest, err := mcpEventDigest(result)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, mcpRPCFailure(req.id, -32603, "unable to subscribe to job"))
			return
		}
		last[uri] = digest
	}
	var catalog [sha256.Size]byte
	if toolsChanged {
		tools, err := a.mcpVisibleTools(ctx, g)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, mcpRPCFailure(req.id, -32603, "unable to subscribe to tool changes"))
			return
		}
		catalog, _ = mcpEventDigest(tools)
	}
	accepted := map[string]any{}
	if toolsChanged {
		accepted["toolsListChanged"] = true
	}
	if len(uris) != 0 {
		accepted["resourceSubscriptions"] = uris
	}
	if _, ok := a.mcpStreamGrant(ctx, raw, g); !ok {
		a.mcpChallenge(w, http.StatusUnauthorized, "")
		fail(w, http.StatusUnauthorized, "authentication required")
		return
	}
	meta := map[string]any{mcpMetadataKey + "subscriptionId": req.id}
	stream := mcpOpenStream(w)
	if err := stream.message(mcpNotification("notifications/subscriptions/acknowledged", map[string]any{"_meta": meta, "notifications": accepted})); err != nil {
		return
	}
	complete := func() {
		_ = stream.message(mcpRPCResult(req.id, mcpCurrentVersion, map[string]any{"_meta": meta}))
	}
	poll := time.NewTicker(mcpStreamPoll)
	defer poll.Stop()
	heartbeat := time.NewTicker(mcpStreamKeepalive)
	defer heartbeat.Stop()
	lifetime := time.NewTimer(mcpStreamLifetime)
	defer lifetime.Stop()
	for {
		select {
		case <-ctx.Done():
			if a.mcp.ctx.Err() != nil {
				complete()
			}
			return
		case <-lifetime.C:
			complete()
			return
		case <-heartbeat.C:
			if err := stream.write(": keep-alive\n\n"); err != nil {
				return
			}
		case <-poll.C:
			live, ok := a.mcpStreamGrant(ctx, raw, g)
			if !ok {
				return
			}
			for _, uri := range uris {
				result, err := a.mcpResourceRead(ctx, live, uri)
				if err != nil {
					return
				}
				next, err := mcpEventDigest(result)
				if err != nil {
					return
				}
				if next != last[uri] {
					if err := stream.message(mcpNotification("notifications/resources/updated", map[string]any{"_meta": meta, "uri": uri})); err != nil {
						return
					}
					last[uri] = next
				}
			}
			if toolsChanged {
				tools, err := a.mcpVisibleTools(ctx, live)
				if err != nil {
					return
				}
				next, err := mcpEventDigest(tools)
				if err != nil {
					return
				}
				if next != catalog {
					if err := stream.message(mcpNotification("notifications/tools/list_changed", map[string]any{"_meta": meta})); err != nil {
						return
					}
					catalog = next
				}
			}
		}
	}
}

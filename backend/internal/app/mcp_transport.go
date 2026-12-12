package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

const (
	mcpCurrentVersion    = "2026-07-28"
	mcpLegacyVersion     = "2025-11-25"
	mcpProtocolHeader    = "MCP-Protocol-Version"
	mcpMetadataKey       = "io.modelcontextprotocol/"
	mcpProtectedResource = "/.well-known/oauth-protected-resource/mcp"
	mcpAuthMetadata      = "/.well-known/oauth-authorization-server"
	mcpBodyLimit         = 32 << 20 // Allows JSON escaping of a 4 MiB text input.
)

type mcpRuntime struct {
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	closed   bool
	requests sync.WaitGroup
	streams  int
	users    map[string]int
}

func newMCPRuntime(parent context.Context) *mcpRuntime {
	ctx, cancel := context.WithCancel(parent)
	return &mcpRuntime{ctx: ctx, cancel: cancel, users: make(map[string]int)}
}

func (m *mcpRuntime) begin(parent context.Context) (context.Context, func(), bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.ctx.Err() != nil {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(m.ctx, cancel)
	m.requests.Add(1)
	return ctx, func() {
		stop()
		cancel()
		m.requests.Done()
	}, true
}

func (m *mcpRuntime) close() {
	m.mu.Lock()
	m.closed = true
	m.cancel()
	m.mu.Unlock()
	m.requests.Wait()
}

func mcpOriginPath(path string) bool {
	return path == "/mcp" || strings.HasPrefix(path, "/mcp/") ||
		path == mcpProtectedResource || path == mcpAuthMetadata
}

func (a *App) mcpIssuer() string {
	if a.public == nil {
		return ""
	}
	return canonicalOrigin(a.public)
}

func (a *App) mcpResourceURL() string { return a.cfg.MCP.ResourceURL }

func (a *App) mcpChallenge(w http.ResponseWriter, status int, scope string) {
	value := `Bearer resource_metadata="` + a.mcpIssuer() + mcpProtectedResource + `"`
	if status == http.StatusForbidden {
		value += `, error="insufficient_scope", scope="` + scope + `"`
	}
	w.Header().Set("WWW-Authenticate", value)
}

func mcpBearerHeader(r *http.Request) string {
	authorization := r.Header.Values("Authorization")
	if len(authorization) != 1 {
		return ""
	}
	fields := strings.Fields(authorization[0])
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") || strings.Contains(fields[1], ",") {
		return ""
	}
	return fields[1]
}

func (a *App) mcpCredentials(w http.ResponseWriter, r *http.Request, raw string) (mcpGrant, bool) {
	if raw != "" {
		grant, err := a.mcpBearer(r.Context(), raw)
		if err == nil && grant.ID != "" && grant.Actor.UserID != "" {
			return grant, true
		}
		if err != nil && !errors.Is(err, errUnauthorized) && !errors.Is(err, errForbidden) && !errors.Is(err, errNotFound) {
			a.log.Printf("MCP bearer validation failed")
			fail(w, http.StatusServiceUnavailable, "MCP authentication unavailable")
			return mcpGrant{}, false
		}
	}
	a.mcpChallenge(w, http.StatusUnauthorized, "")
	fail(w, http.StatusUnauthorized, "authentication required")
	return mcpGrant{}, false
}

func mcpAccept(r *http.Request) (applicationJSON, eventStream bool) {
	values := r.Header.Values("Accept")
	if len(values) == 0 {
		return true, false
	}
	var jsonQuality, sseQuality float64
	jsonSpecificity, sseSpecificity := -1, -1
	for part := range strings.SplitSeq(strings.Join(values, ","), ",") {
		media, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		quality := 1.0
		if raw, ok := params["q"]; ok {
			quality, err = strconv.ParseFloat(raw, 64)
			if err != nil || !(quality >= 0 && quality <= 1) {
				continue
			}
		}
		switch media {
		case "application/json":
			jsonQuality, jsonSpecificity = quality, 2
		case "application/*":
			if jsonSpecificity < 2 {
				jsonQuality, jsonSpecificity = quality, 1
			}
		case "*/*":
			if jsonSpecificity < 1 {
				jsonQuality, jsonSpecificity = quality, 0
			}
		case "text/event-stream":
			sseQuality, sseSpecificity = quality, 2
		}
	}
	return jsonQuality > 0, sseSpecificity == 2 && sseQuality > 0
}

func mcpDecode(r io.Reader, data any) error {
	decoder := json.NewDecoder(r)
	decoder.UseNumber()
	if err := decoder.Decode(data); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err != nil {
			return err
		}
		return errors.New("multiple JSON values")
	}
	return nil
}

func mcpHeader(r *http.Request, key string) (string, bool) {
	values := r.Header.Values(key)
	if len(values) > 1 {
		return "", false
	}
	if len(values) == 0 {
		return "", true
	}
	return values[0], values[0] != "" && !strings.Contains(values[0], ",")
}

func (a *App) serveMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		fail(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !a.acceptOrigin(r, false) {
		fail(w, http.StatusForbidden, "origin rejected")
		return
	}
	ctx, finish, ok := a.mcp.begin(r.Context())
	if !ok {
		fail(w, http.StatusServiceUnavailable, "MCP is shutting down")
		return
	}
	defer finish()
	r = r.WithContext(ctx)
	raw := mcpBearerHeader(r)
	grant, ok := a.mcpCredentials(w, r, raw)
	if !ok {
		return
	}
	contentType := r.Header.Values("Content-Type")
	if len(contentType) != 1 {
		fail(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	media, _, err := mime.ParseMediaType(contentType[0])
	if err != nil || media != "application/json" {
		fail(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	jsonAccept, sse := mcpAccept(r)
	if !jsonAccept {
		fail(w, http.StatusNotAcceptable, "Accept must allow application/json")
		return
	}
	version, ok := mcpHeader(r, mcpProtocolHeader)
	if !ok {
		writeJSON(w, http.StatusBadRequest, mcpRPCFailure(nil, -32020, "malformed MCP protocol header"))
		return
	}
	var envelope any
	if err := mcpDecode(http.MaxBytesReader(w, r.Body, mcpBodyLimit), &envelope); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			fail(w, http.StatusRequestEntityTooLarge, "MCP request is too large")
			return
		}
		writeJSON(w, http.StatusBadRequest, mcpRPCFailure(nil, -32700, "parse error"))
		return
	}
	a.mcpServeRPC(w, r, grant, raw, version, envelope, sse)
}

func mcpSupportedVersions() []string {
	return []string{mcpCurrentVersion, mcpLegacyVersion}
}

func mcpRetryAfter(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "2")
}

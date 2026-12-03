package web

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/internal/version"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
	"github.com/gtsteffaniak/filebrowser/backend/internal/logger"
)

const (
	mcpProtocolVersion = "2026-07-28"
	mcpMetadataPath    = "/.well-known/oauth-protected-resource/mcp"
	mcpInitialScope    = MCPScopeRead
	mcpRequestLimit    = 8 * 1024 * 1024
)

type mcpRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type mcpRPCParams struct {
	Name      string                     `json:"name"`
	URI       string                     `json:"uri"`
	Cursor    string                     `json:"cursor"`
	Arguments json.RawMessage            `json:"arguments"`
	Meta      map[string]json.RawMessage `json:"_meta"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func registerFinderMCPRoutes(router, api *http.ServeMux) {
	config := settings.Config.MCP
	if !config.Enabled {
		registerFinderMCPOAuthRoutes(router, false)
		router.HandleFunc("/mcp", http.NotFound)
		router.HandleFunc("/mcp/", http.NotFound)
		router.HandleFunc(mcpMetadataPath, http.NotFound)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ready := config.Validate() == nil && state.InitFinderMCPStore(ctx) == nil
	if ready && config.LocalAuthEnabled() {
		ready = state.InitFinderMCPLocalPATStore(ctx) == nil && state.InitFinderMCPOAuthStore(ctx) == nil
	}
	localReady := ready && config.LocalAuthEnabled()
	registerFinderMCPOAuthRoutes(router, localReady)
	if !ready {
		logger.Errorf("Finder MCP configuration or storage is unavailable")
	}
	router.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if !ready {
			http.Error(w, "Finder MCP is unavailable", http.StatusServiceUnavailable)
			return
		}
		finderMCP(w, r)
	})
	router.HandleFunc(mcpMetadataPath, func(w http.ResponseWriter, r *http.Request) {
		if !ready {
			http.Error(w, "Finder MCP is unavailable", http.StatusServiceUnavailable)
			return
		}
		finderMCPMetadata(w, r)
	})
	router.HandleFunc("/mcp/", http.NotFound)
	if !ready {
		return
	}
	if localReady {
		finderMCPLocalAccountRoutes(api)
	}
	// Extension endpoints share the same external TLS and host/origin policy.
	public := http.NewServeMux()
	for _, register := range mcpPublicRoutes {
		register(public)
	}
	// The exact /mcp route remains on the main mux.
	router.HandleFunc("/mcp/download", func(w http.ResponseWriter, r *http.Request) {
		if !mcpSecureEndpoint(w, r) {
			return
		}
		public.ServeHTTP(w, r)
	})
	for _, register := range mcpWebRoutes {
		register(api)
	}
}

func mcpSecureEndpoint(w http.ResponseWriter, r *http.Request) bool {
	resource, err := url.Parse(settings.Config.MCP.ResourceURL)
	if err != nil || resource.Host == "" {
		http.NotFound(w, r)
		return false
	}
	trusted := settings.Config.Http.TrustProxyHeaders && settings.IsTrustedProxyPeer(r)
	secure := r.TLS != nil || trusted && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	origins := r.Header.Values("Origin")
	validOrigin := len(origins) == 0 || len(origins) == 1 && mcpSameHTTPSOrigin(origins[0], resource.Host)
	if !secure || !mcpSameHTTPSHost(r.Host, resource.Host) || !validOrigin {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return false
	}
	return true
}

func mcpSameHTTPSOrigin(origin, host string) bool {
	u, err := url.Parse(origin)
	return err == nil && u.Scheme == "https" && u.User == nil && u.Path == "" &&
		u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && !strings.Contains(origin, "#") &&
		mcpSameHTTPSHost(u.Host, host)
}

func mcpSameHTTPSHost(left, right string) bool {
	normalize := func(host string) string {
		name, port, err := net.SplitHostPort(host)
		if err == nil && port == "443" {
			host = name
		}
		return strings.ToLower(strings.Trim(host, "[]"))
	}
	return normalize(left) == normalize(right)
}

func finderMCPMetadata(w http.ResponseWriter, r *http.Request) {
	if !settings.Config.MCP.Enabled || !mcpSecureEndpoint(w, r) {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	config := settings.Config.MCP
	scopes := []MCPScope{mcpInitialScope}
	if config.LocalAuthEnabled() {
		scopes = mcpScopes
	}
	w.Header().Set("Cache-Control", "public, max-age=300")
	mcpWriteJSON(w, http.StatusOK, map[string]any{
		"resource":                 config.ResourceURL,
		"authorization_servers":    []string{config.AuthorizationIssuer()},
		"scopes_supported":         scopes,
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "Finder",
	})
}

func mcpBearer(r *http.Request) (token string, present bool) {
	headers := r.Header.Values("Authorization")
	if len(headers) == 0 {
		return "", false
	}
	if len(headers) != 1 {
		return "", true
	}
	scheme, data, ok := strings.Cut(headers[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", true
	}
	return strings.TrimLeft(data, " "), true
}

func mcpChallenge(w http.ResponseWriter, status int, code string, scope MCPScope) {
	u, _ := url.Parse(settings.Config.MCP.ResourceURL)
	challenge := "Bearer resource_metadata=" + strconv.Quote(u.Scheme+"://"+u.Host+mcpMetadataPath)
	if code != "" {
		challenge += ", error=" + strconv.Quote(code)
	}
	if scope != "" {
		challenge += ", scope=" + strconv.Quote(string(scope))
	}
	w.Header().Set("WWW-Authenticate", challenge)
	w.WriteHeader(status)
}

func finderMCP(w http.ResponseWriter, r *http.Request) {
	if !settings.Config.MCP.Enabled {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !mcpSecureEndpoint(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.URL.RawQuery != "" {
		mcpWriteRPCError(w, http.StatusBadRequest, nil, -32600, "Invalid request", nil)
		return
	}
	token, present := mcpBearer(r)
	if !present {
		mcpChallenge(w, http.StatusUnauthorized, "", mcpInitialScope)
		return
	}
	p, failure := mcpAuthenticate(r.Context(), token)
	if failure != nil {
		if failure.Code == "AUTH_UNAVAILABLE" {
			http.Error(w, failure.Message, http.StatusServiceUnavailable)
		} else {
			mcpChallenge(w, http.StatusUnauthorized, "invalid_token", mcpInitialScope)
		}
		return
	}
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != "application/json" {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}
	if !mcpAcceptsJSON(r.Header.Values("Accept")) {
		w.WriteHeader(http.StatusNotAcceptable)
		return
	}
	wire, err := io.ReadAll(http.MaxBytesReader(w, r.Body, mcpRequestLimit))
	if err != nil {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	wire = bytes.Trim(wire, " \t\r\n")
	if len(wire) > 0 && wire[0] == '[' {
		mcpCompatBatch(w, r, wire, p)
		return
	}
	var request mcpRPCRequest
	if err := mcpDecodeJSON(wire, &request); err != nil {
		code, message := -32700, "Parse error"
		if json.Valid(wire) {
			code, message = -32600, "Invalid request"
		}
		mcpWriteRPCError(w, http.StatusBadRequest, nil, code, message, nil)
		return
	}
	if request.JSONRPC != "2.0" || request.Method == "" || !mcpValidRPCID(request.ID) {
		mcpWriteRPCError(w, http.StatusBadRequest, nil, -32600, "Invalid request", nil)
		return
	}
	versions := r.Header.Values("MCP-Protocol-Version")
	if len(versions) > 1 || len(versions) == 1 && versions[0] == "" {
		mcpHeaderError(w, request.ID, "MCP-Protocol-Version")
		return
	}
	headerVersion := r.Header.Get("MCP-Protocol-Version")
	if headerVersion != "" && !slices.Contains(mcpSupportedProtocolVersions, headerVersion) {
		mcpUnsupportedVersion(w, request.ID, headerVersion, mcpSupportedProtocolVersions)
		return
	}
	if headerVersion != mcpProtocolVersion && !mcpHasModernHeaders(r) && !mcpHasModernMetadata(request.Params) {
		mcpCompatRequest(w, r, request, p, headerVersion)
		return
	}
	mcpModernRequest(w, r, request, p, headerVersion)
}

func mcpUnsupportedVersion(w http.ResponseWriter, id json.RawMessage, requested string, supported []string) {
	mcpWriteRPCError(w, http.StatusBadRequest, id, -32022, "Unsupported protocol version",
		map[string]any{"supported": supported, "requested": requested})
}

func mcpModernRequest(w http.ResponseWriter, r *http.Request, request mcpRPCRequest, p *MCPPrincipal, headerVersion string) {
	if len(request.ID) == 0 {
		// This protocol revision defines no client notifications over HTTP.
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if headerVersion != "" && headerVersion != mcpProtocolVersion {
		mcpUnsupportedVersion(w, request.ID, headerVersion, []string{mcpProtocolVersion})
		return
	}
	var params mcpRPCParams
	if err := mcpDecodeJSON(request.Params, &params); err != nil {
		mcpWriteRPCError(w, http.StatusBadRequest, request.ID, -32602, "Invalid params", nil)
		return
	}
	var version string
	var capabilities map[string]json.RawMessage
	if json.Unmarshal(params.Meta["io.modelcontextprotocol/protocolVersion"], &version) != nil || version == "" ||
		json.Unmarshal(params.Meta["io.modelcontextprotocol/clientCapabilities"], &capabilities) != nil || capabilities == nil {
		mcpWriteRPCError(w, http.StatusBadRequest, request.ID, -32602, "Required MCP metadata is missing or invalid", nil)
		return
	}
	usesName := slices.Contains([]string{"tools/call", "resources/read", "prompts/get"}, request.Method)
	expectedName := params.Name
	if request.Method == "resources/read" {
		expectedName = params.URI
	}
	switch {
	case !mcpHeaderMatches(r, "MCP-Protocol-Version", version, false):
		mcpHeaderError(w, request.ID, "MCP-Protocol-Version")
	case !mcpHeaderMatches(r, "Mcp-Method", request.Method, false):
		mcpHeaderError(w, request.ID, "Mcp-Method")
	case usesName && !mcpHeaderMatches(r, "Mcp-Name", expectedName, true):
		mcpHeaderError(w, request.ID, "Mcp-Name")
	default:
		w.Header().Set("MCP-Protocol-Version", mcpProtocolVersion)
		if request.Method == "subscriptions/listen" {
			mcpListen(w, r, request, p)
			return
		}
		mcpDispatch(w, r, request, params, p, mcpProtocolVersion)
	}
}

func mcpValidRPCID(id json.RawMessage) bool {
	if len(id) == 0 || id[0] == '"' {
		return true
	}
	if string(id) == "null" {
		return false
	}
	value := string(id)
	if strings.HasPrefix(value, "-") {
		value = value[1:]
	}
	return value != "" && strings.IndexFunc(value, func(r rune) bool { return r < '0' || r > '9' }) < 0
}

func mcpAcceptsJSON(headers []string) bool {
	for _, part := range strings.Split(strings.Join(headers, ","), ",") {
		media, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err == nil && (media == "application/json" || media == "application/*" || media == "*/*") {
			if quality, exists := params["q"]; !exists {
				return true
			} else if q, err := strconv.ParseFloat(quality, 64); err == nil && q > 0 && q <= 1 {
				return true
			}
		}
	}
	return false
}

func mcpHeaderMatches(r *http.Request, key, expected string, encoded bool) bool {
	values := r.Header.Values(key)
	if len(values) != 1 || expected == "" {
		return false
	}
	actual := values[0]
	if encoded && strings.HasPrefix(actual, "=?base64?") && strings.HasSuffix(actual, "?=") {
		data, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSuffix(strings.TrimPrefix(actual, "=?base64?"), "?="))
		if err != nil {
			return false
		}
		actual = string(data)
	}
	return actual == expected
}

func mcpHeaderError(w http.ResponseWriter, id json.RawMessage, header string) {
	mcpWriteRPCError(w, http.StatusBadRequest, id, -32020, "Header mismatch", map[string]string{"header": header})
}

func mcpDispatch(w http.ResponseWriter, r *http.Request, request mcpRPCRequest, params mcpRPCParams, p *MCPPrincipal, protocol string) {
	if request.Method == "tools/call" {
		if tool, ok := mcpTools[params.Name]; ok && mcpDispatchStreamTool(w, r, request, params, p, tool, protocol) {
			return
		}
	}
	mcpExecute(r, request, params, p, protocol).write(w, request.ID, protocol)
}

type mcpRPCReply struct {
	result       map[string]any
	rpcError     *mcpRPCError
	missingScope MCPScope
	status       int
}

func (reply mcpRPCReply) write(w http.ResponseWriter, id json.RawMessage, protocol string) {
	switch {
	case reply.missingScope != "":
		mcpChallenge(w, http.StatusForbidden, "insufficient_scope", reply.missingScope)
	case reply.rpcError != nil:
		mcpWriteJSON(w, reply.status, reply.envelope(id))
	case protocol == mcpProtocolVersion:
		mcpWriteResult(w, id, reply.result)
	default:
		mcpWriteJSON(w, http.StatusOK, reply.envelope(id))
	}
}

func (reply mcpRPCReply) envelope(id json.RawMessage) map[string]any {
	response := map[string]any{"jsonrpc": "2.0", "id": id}
	if reply.rpcError != nil {
		response["error"] = reply.rpcError
	} else {
		response["result"] = reply.result
	}
	return response
}

func mcpReplyError(status, code int, message string, data any) mcpRPCReply {
	return mcpRPCReply{rpcError: &mcpRPCError{Code: code, Message: message, Data: data}, status: status}
}

func mcpServerCapabilities(modern bool) map[string]any {
	tools := map[string]any{}
	capabilities := map[string]any{"tools": tools}
	if modern {
		tools["listChanged"] = true
	}
	if mcpResourceReader != nil {
		resources := map[string]any{}
		if modern {
			resources["subscribe"] = true
		}
		capabilities["resources"] = resources
	}
	return capabilities
}

func mcpExecute(r *http.Request, request mcpRPCRequest, params mcpRPCParams, p *MCPPrincipal, protocol string) mcpRPCReply {
	modern := protocol == mcpProtocolVersion
	methodNotFound := http.StatusOK
	result := map[string]any{}
	if modern {
		methodNotFound = http.StatusNotFound
		result["resultType"] = "complete"
	}
	cache := func() {
		if modern {
			result["cacheScope"], result["ttlMs"] = "private", 0
		}
	}
	switch request.Method {
	case "server/discover":
		if !modern {
			return mcpReplyError(methodNotFound, -32601, "Method not found", nil)
		}
		result["capabilities"] = mcpServerCapabilities(true)
		result["supportedVersions"] = mcpSupportedProtocolVersions
		cache()
	case "ping":
	case "tools/list":
		if params.Cursor != "" {
			return mcpReplyError(http.StatusBadRequest, -32602, "Invalid cursor", nil)
		}
		tools := make([]MCPTool, 0, len(mcpTools))
		for _, tool := range mcpTools {
			if p.mcpToolVisible(tool) {
				tools = append(tools, tool)
			}
		}
		slices.SortFunc(tools, func(a, b MCPTool) int { return strings.Compare(a.Name, b.Name) })
		result["tools"] = tools
		if protocol == mcpCompatOldestVersion {
			result["tools"] = mcpCompatToolDefinitions(tools)
		}
		cache()
	case "tools/call":
		tool, ok := mcpTools[params.Name]
		if !ok {
			return mcpReplyError(http.StatusOK, -32602, "Unknown tool", nil)
		}
		value, failure := mcpRunTool(r, p, tool, params.Arguments)
		if failure != nil {
			if failure.missingScope != "" {
				return mcpRPCReply{missingScope: failure.missingScope}
			}
			value = mcpToolFailure(failure)
		}
		return mcpRPCReply{result: mcpToolResultFields(&value, protocol)}
	case "resources/list", "resources/templates/list":
		if mcpResourceReader == nil {
			return mcpReplyError(methodNotFound, -32601, "Method not found", nil)
		}
		key := "resources"
		items := []any{}
		if request.Method == "resources/templates/list" {
			key = "resourceTemplates"
			if modern {
				items = append(items, mcpJobResourceTemplate())
			}
		}
		result[key] = items
		cache()
	case "resources/read":
		if mcpResourceReader == nil {
			return mcpReplyError(methodNotFound, -32601, "Method not found", nil)
		}
		if failure := p.RequireScopes(MCPScopeRead); failure != nil {
			return mcpRPCReply{missingScope: MCPScopeRead}
		}
		read := mcpResourceReader
		if modern {
			read = mcpReadResource
		}
		data, failure := read(r.Context(), p, params.URI)
		if failure != nil {
			if !modern && failure.Code == "NOT_FOUND" {
				return mcpReplyError(http.StatusOK, -32002, "Resource unavailable", failure)
			}
			return mcpReplyError(http.StatusOK, -32602, "Resource unavailable", failure)
		}
		result["contents"] = data["contents"]
		cache()
	default:
		return mcpReplyError(methodNotFound, -32601, "Method not found", nil)
	}
	return mcpRPCReply{result: result}
}

func mcpWriteToolResult(w http.ResponseWriter, id json.RawMessage, value *MCPToolResult, protocol string) {
	reply := mcpRPCReply{result: mcpToolResultFields(value, protocol)}
	reply.write(w, id, protocol)
}

func mcpToolResultFields(value *MCPToolResult, protocol string) map[string]any {
	if protocol == mcpCompatOldestVersion {
		return mcpCompatToolResult(value)
	}
	if protocol == mcpProtocolVersion {
		mcpAddJobResourceLink(value)
		return map[string]any{"resultType": "complete", "content": value.Content,
			"isError": value.IsError, "structuredContent": value.StructuredContent}
	}
	result := map[string]any{"content": value.Content, "isError": value.IsError}
	if value.StructuredContent != nil {
		result["structuredContent"] = value.StructuredContent
	}
	return result
}

func mcpServerInfo() map[string]string {
	return map[string]string{"name": "Finder", "version": version.Version}
}

func mcpWriteResult(w http.ResponseWriter, id json.RawMessage, result map[string]any) {
	result["_meta"] = map[string]any{"io.modelcontextprotocol/serverInfo": mcpServerInfo()}
	mcpWriteJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func mcpWriteRPCError(w http.ResponseWriter, status int, id json.RawMessage, code int, message string, data any) {
	mcpWriteJSON(w, status, map[string]any{"jsonrpc": "2.0", "id": id, "error": mcpRPCError{code, message, data}})
}

func mcpWriteJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

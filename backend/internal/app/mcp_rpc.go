package app

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
)

type mcpRPCRequest struct {
	id     any
	hasID  bool
	method string
	params map[string]any
	meta   map[string]any
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type mcpRPCReply struct {
	Version string       `json:"jsonrpc"`
	ID      any          `json:"id"`
	Result  any          `json:"result,omitempty"`
	Error   *mcpRPCError `json:"error,omitempty"`
}

func mcpRPCFailure(id any, code int, message string) mcpRPCReply {
	return mcpRPCReply{Version: "2.0", ID: id, Error: &mcpRPCError{Code: code, Message: message}}
}

func mcpRPCResult(id any, version string, result map[string]any) mcpRPCReply {
	if version == mcpCurrentVersion {
		result["resultType"] = "complete"
	}
	return mcpRPCReply{Version: "2.0", ID: id, Result: result}
}

func mcpRPCID(value any) bool {
	switch value := value.(type) {
	case string:
		return true
	case json.Number:
		_, err := value.Int64()
		return err == nil
	default:
		return false
	}
}

func mcpDecodeRPC(value any) (mcpRPCRequest, *mcpRPCReply) {
	object, ok := value.(map[string]any)
	method, methodOK := object["method"].(string)
	id, hasID := object["id"]
	if !ok || !methodOK || method == "" || object["jsonrpc"] != "2.0" || hasID && !mcpRPCID(id) {
		reply := mcpRPCFailure(nil, -32600, "invalid request")
		return mcpRPCRequest{}, &reply
	}
	request := mcpRPCRequest{id: id, hasID: hasID, method: method}
	if params, present := object["params"]; present {
		request.params, ok = params.(map[string]any)
		if !ok {
			reply := mcpRPCFailure(id, -32602, "params must be an object")
			return request, &reply
		}
	}
	if meta, present := request.params["_meta"]; present {
		request.meta, ok = meta.(map[string]any)
		if !ok {
			reply := mcpRPCFailure(id, -32602, "_meta must be an object")
			return request, &reply
		}
	}
	return request, nil
}

func mcpCheckRPCHeaders(r *http.Request, version string, request mcpRPCRequest) string {
	method, methodOK := mcpHeader(r, "Mcp-Method")
	name, nameOK := mcpHeader(r, "Mcp-Name")
	if version != mcpCurrentVersion {
		if !methodOK || !nameOK || method != "" || name != "" ||
			request.meta[mcpMetadataKey+"protocolVersion"] != nil {
			return "2026 metadata requires MCP-Protocol-Version: " + mcpCurrentVersion
		}
		return ""
	}
	if !methodOK || method != request.method {
		return "Mcp-Method must match the RPC method"
	}
	if metaVersion, _ := request.meta[mcpMetadataKey+"protocolVersion"].(string); metaVersion != version {
		return "protocolVersion metadata must match the request header"
	}
	if _, ok := request.meta[mcpMetadataKey+"clientCapabilities"].(map[string]any); !ok {
		return "clientCapabilities metadata must be an object"
	}
	if info, exists := request.meta[mcpMetadataKey+"clientInfo"]; exists {
		client, _ := info.(map[string]any)
		clientName, _ := client["name"].(string)
		clientVersion, _ := client["version"].(string)
		if clientName == "" || clientVersion == "" {
			return "clientInfo metadata must contain name and version"
		}
	}
	var targetField string
	switch request.method {
	case "tools/call", "prompts/get":
		targetField = "name"
	case "resources/read":
		targetField = "uri"
	}
	target, _ := request.params[targetField].(string)
	if raw, marked := strings.CutPrefix(name, "=?base64?"); marked && strings.HasSuffix(raw, "?=") {
		body, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSuffix(raw, "?="))
		nameOK = nameOK && err == nil && utf8.Valid(body)
		name = string(body)
	}
	if !nameOK || targetField != "" && (target == "" || name != target) || targetField == "" && name != "" {
		return "Mcp-Name must match the requested tool, resource or prompt"
	}
	return ""
}

func (a *App) mcpServeRPC(w http.ResponseWriter, r *http.Request, g mcpGrant, raw, version string, envelope any, sse bool) {
	if _, ok := envelope.([]any); ok {
		writeJSON(w, http.StatusBadRequest, mcpRPCFailure(nil, -32600, "MCP batches are not supported"))
		return
	}
	req, bad := mcpDecodeRPC(envelope)
	if bad != nil {
		writeJSON(w, http.StatusBadRequest, *bad)
		return
	}
	switch version {
	case mcpLegacyVersion, mcpCurrentVersion:
		w.Header().Set(mcpProtocolHeader, version)
	default:
		// An initialize proposal can name an older or unfamiliar version.
		// Every subsequent request must use a supported execution profile.
		if req.method != "initialize" {
			reply := mcpRPCFailure(req.id, -32022, "Unsupported protocol version")
			reply.Error.Data = map[string]any{"supported": mcpSupportedVersions(), "requested": version}
			if version == "" {
				reply = mcpRPCFailure(req.id, -32020, "MCP-Protocol-Version is required")
			}
			writeJSON(w, http.StatusBadRequest, reply)
			return
		}
	}
	if message := mcpCheckRPCHeaders(r, version, req); message != "" {
		writeJSON(w, http.StatusBadRequest, mcpRPCFailure(req.id, -32020, message))
		return
	}
	if !req.hasID {
		if !strings.HasPrefix(req.method, "notifications/") {
			writeJSON(w, http.StatusBadRequest, mcpRPCFailure(nil, -32600, "MCP request requires an ID"))
			return
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if strings.HasPrefix(req.method, "notifications/") {
		writeJSON(w, http.StatusBadRequest, mcpRPCFailure(req.id, -32600, "MCP notification must omit its ID"))
		return
	}
	if req.method == "initialize" {
		a.mcpInitialize(w, r, version, req)
		return
	}
	if req.method == "subscriptions/listen" && version == mcpCurrentVersion {
		a.mcpListen(w, r, g, raw, req, sse)
		return
	}
	if req.method == "tools/call" && req.meta["progressToken"] != nil {
		if !mcpRPCID(req.meta["progressToken"]) {
			writeJSON(w, http.StatusBadRequest, mcpRPCFailure(req.id, -32602, "progressToken must be a string or integer"))
			return
		}
		if sse && a.mcpStartProgress(w, r, g, raw, version, req) {
			return
		}
	}
	reply, status, scopes := a.mcpDispatch(r.Context(), g, version, req)
	a.mcpWriteReply(w, reply, status, scopes)
}

func (a *App) mcpWriteReply(w http.ResponseWriter, reply mcpRPCReply, status int, scopes []string) {
	if status == http.StatusForbidden && len(scopes) != 0 {
		a.mcpChallenge(w, status, strings.Join(scopes, " "))
	}
	if status == http.StatusUnauthorized {
		a.mcpChallenge(w, status, "")
	}
	writeJSON(w, status, reply)
}

func (a *App) mcpInitialize(w http.ResponseWriter, r *http.Request, version string, req mcpRPCRequest) {
	if version == mcpCurrentVersion {
		writeJSON(w, http.StatusNotFound, mcpRPCFailure(req.id, -32601, "use server/discover with this MCP version"))
		return
	}
	proposed, _ := req.params["protocolVersion"].(string)
	info, _ := req.params["clientInfo"].(map[string]any)
	name, _ := info["name"].(string)
	clientVersion, _ := info["version"].(string)
	_, hasCaps := req.params["capabilities"].(map[string]any)
	header := r.Header.Get(mcpProtocolHeader)
	if proposed == "" || name == "" || clientVersion == "" || !hasCaps || header != "" && header != proposed {
		writeJSON(w, http.StatusBadRequest, mcpRPCFailure(req.id, -32602, "invalid initialize parameters"))
		return
	}
	w.Header().Set(mcpProtocolHeader, mcpLegacyVersion)
	writeJSON(w, http.StatusOK, mcpRPCResult(req.id, mcpLegacyVersion, map[string]any{
		"protocolVersion": mcpLegacyVersion, "capabilities": mcpCapabilities(mcpLegacyVersion), "serverInfo": mcpServerInfo(),
	}))
}

func mcpServerInfo() map[string]any {
	return map[string]any{"name": "Finder", "version": "5"}
}

func mcpCapabilities(version string) map[string]any {
	tools, resources := map[string]any{}, map[string]any{}
	if version == mcpCurrentVersion {
		tools["listChanged"], resources["subscribe"] = true, true
	}
	return map[string]any{"tools": tools, "resources": resources}
}

func (a *App) mcpDispatch(ctx context.Context, g mcpGrant, version string, req mcpRPCRequest) (mcpRPCReply, int, []string) {
	switch req.method {
	case "ping":
		return mcpRPCResult(req.id, version, map[string]any{}), http.StatusOK, nil
	case "server/discover":
		if version == mcpCurrentVersion {
			return mcpRPCResult(req.id, version, map[string]any{
				"capabilities": mcpCapabilities(version), "_meta": map[string]any{mcpMetadataKey + "serverInfo": mcpServerInfo()},
				"supportedVersions": mcpSupportedVersions(),
			}), http.StatusOK, nil
		}
	case "tools/list":
		tools, err := a.mcpVisibleTools(ctx, g)
		if err != nil {
			return mcpRPCFailure(req.id, -32603, "unable to list Finder tools"), http.StatusServiceUnavailable, nil
		}
		return mcpRPCResult(req.id, version, map[string]any{"tools": tools}), http.StatusOK, nil
	case "tools/call":
		return a.mcpCall(ctx, g, version, req)
	case "resources/list", "resources/templates/list", "resources/read":
		if !g.Scopes["finder:read"] {
			return mcpRPCFailure(req.id, -32003, "insufficient scope"), http.StatusForbidden, []string{"finder:read"}
		}
		switch req.method {
		case "resources/list":
			return mcpRPCResult(req.id, version, map[string]any{
				"resources": []map[string]any{mcpBrowseInfoResource()},
			}), http.StatusOK, nil
		case "resources/templates/list":
			return mcpRPCResult(req.id, version, map[string]any{"resourceTemplates": a.mcpResourceTemplates(version)}), http.StatusOK, nil
		case "resources/read":
			uri, _ := req.params["uri"].(string)
			if uri == "" {
				return mcpRPCFailure(req.id, -32602, "uri is required"), http.StatusOK, nil
			}
			body, err := a.mcpResourceRead(ctx, g, uri)
			if err == nil {
				return mcpRPCResult(req.id, version, body), http.StatusOK, nil
			}
			code, _ := mcpErrorDetails(err)
			switch code {
			case "UNAUTHORIZED":
				return mcpRPCFailure(req.id, -32001, "MCP grant is unavailable"), http.StatusUnauthorized, nil
			case "FORBIDDEN", "NOT_FOUND", "INVALID_ARGUMENT", "CONFLICT", "UNSUPPORTED":
				rpcCode := -32002
				if version == mcpCurrentVersion {
					rpcCode = -32602
				}
				return mcpRPCFailure(req.id, rpcCode, "resource unavailable"), http.StatusOK, nil
			default:
				return mcpRPCFailure(req.id, -32603, "unable to read Finder resource"), http.StatusOK, nil
			}
		}
	}
	status := http.StatusOK
	if version == mcpCurrentVersion {
		status = http.StatusNotFound
	}
	return mcpRPCFailure(req.id, -32601, "method not found"), status, nil
}

func mcpJobResourceID(uri string) (string, bool) {
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Scheme != "finder-job" || parsed.Host != "status" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery ||
		parsed.Fragment != "" || parsed.RawPath != "" {
		return "", false
	}
	id, err := jobs.CanonicalID(strings.TrimPrefix(parsed.Path, "/"))
	return id, err == nil && uri == "finder-job://status/"+id
}

func (a *App) mcpResourceRead(ctx context.Context, g mcpGrant, uri string) (map[string]any, error) {
	if !g.Scopes["finder:read"] {
		return nil, errForbidden
	}
	if uri == mcpBrowseInfoURI {
		return a.mcpReadBrowseInfo(ctx, g)
	}
	if id, ok := mcpJobResourceID(uri); ok {
		state, err := a.mcpJobResource(ctx, g, id)
		if err != nil {
			return nil, err
		}
		body, err := json.Marshal(state)
		if err != nil {
			return nil, err
		}
		return map[string]any{"contents": []map[string]any{
			{"uri": uri, "mimeType": "application/json", "text": string(body)},
		}}, nil
	}
	if strings.HasPrefix(uri, "finder://") {
		return a.mcpReadFileResource(ctx, g, uri)
	}
	return nil, errNotFound
}

func (a *App) mcpResourceTemplates(version string) []map[string]any {
	resource, _ := url.Parse(a.mcpResourceURL())
	templates := []map[string]any{
		{"name": "Finder file", "uriTemplate": "finder://" + resource.Host + "/file/{reference}", "description": "A versioned file reference issued by read_file."},
	}
	if version == mcpCurrentVersion {
		templates = append(templates, map[string]any{
			"name": "Finder job status", "uriTemplate": "finder-job://status/{job_id}", "mimeType": "application/json",
		})
	}
	return templates
}

func mcpErrorDetails(err error) (string, string) {
	var toolErr *mcpToolError
	switch {
	case errors.As(err, &toolErr):
		return toolErr.code, toolErr.message
	case errors.Is(err, errUnauthorized):
		return "UNAUTHORIZED", "MCP grant is unavailable"
	case errors.Is(err, errForbidden), errors.Is(err, policy.ErrDenied):
		return "FORBIDDEN", "Finder permissions do not allow this operation"
	case errors.Is(err, errNotFound), errors.Is(err, sql.ErrNoRows):
		return "NOT_FOUND", "Requested item not found"
	case errors.Is(err, errConflict):
		return "CONFLICT", "Requested item already exists"
	case errors.Is(err, policy.ErrInvalidPath):
		return "INVALID_ARGUMENT", "Invalid Finder path"
	default:
		return "INTERNAL", "Unable to complete this Finder operation"
	}
}

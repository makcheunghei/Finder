package web

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
)

const (
	mcpCompatNewestVersion = "2025-11-25"
	mcpCompatOldestVersion = "2025-03-26"
	mcpCompatBatchLimit    = 32
)

var mcpSupportedProtocolVersions = []string{
	mcpProtocolVersion, mcpCompatNewestVersion, "2025-06-18", mcpCompatOldestVersion,
}

func mcpHasModernHeaders(r *http.Request) bool {
	for name := range r.Header {
		switch name = strings.ToLower(name); name {
		case "mcp-method", "mcp-name":
			return true
		}
		if strings.HasPrefix(name, "mcp-param-") {
			return true
		}
	}
	return false
}

func mcpHasModernMetadata(raw json.RawMessage) bool {
	var params struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	_ = json.Unmarshal(raw, &params)
	for _, name := range []string{"protocolVersion", "clientCapabilities", "clientInfo"} {
		if _, present := params.Meta["io.modelcontextprotocol/"+name]; present {
			return true
		}
	}
	return false
}

func mcpCompatRequest(w http.ResponseWriter, r *http.Request, request mcpRPCRequest, p *MCPPrincipal, protocol string) {
	if protocol == "" {
		protocol = mcpCompatOldestVersion
	}
	w.Header().Set("MCP-Protocol-Version", protocol)

	if len(request.ID) == 0 {
		if mcpCompatAcceptsNotification(request) {
			w.WriteHeader(http.StatusAccepted)
		} else {
			w.WriteHeader(http.StatusBadRequest)
		}
		return
	}
	if request.Method == "initialize" {
		mcpCompatInitialize(w, request)
		return
	}
	var params mcpRPCParams
	if failure := mcpCompatParams(request, &params); failure.rpcError != nil {
		failure.write(w, request.ID, protocol)
		return
	}
	mcpDispatch(w, r, request, params, p, protocol)
}

func mcpCompatInitialize(w http.ResponseWriter, request mcpRPCRequest) {
	var params struct {
		ProtocolVersion string                     `json:"protocolVersion"`
		Capabilities    map[string]json.RawMessage `json:"capabilities"`
		ClientInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"clientInfo"`
	}
	if mcpDecodeJSON(request.Params, &params) != nil || params.ProtocolVersion == "" ||
		params.Capabilities == nil || params.ClientInfo.Name == "" || params.ClientInfo.Version == "" {
		mcpWriteRPCError(w, http.StatusBadRequest, request.ID, -32602, "Invalid initialize params", nil)
		return
	}
	protocol := params.ProtocolVersion
	if !slices.Contains(mcpSupportedProtocolVersions[1:], protocol) {
		// The initialize handshake can negotiate only handshake-based revisions.
		protocol = mcpCompatNewestVersion
	}
	w.Header().Set("MCP-Protocol-Version", protocol)
	reply := mcpRPCReply{result: map[string]any{
		"protocolVersion": protocol,
		"capabilities":    mcpServerCapabilities(false),
		"serverInfo":      mcpServerInfo(),
	}}
	reply.write(w, request.ID, protocol)
}

func mcpCompatAcceptsNotification(request mcpRPCRequest) bool {
	switch request.Method {
	case "notifications/initialized":
		var params map[string]json.RawMessage
		return len(request.Params) == 0 || mcpDecodeJSON(request.Params, &params) == nil && params != nil
	case "notifications/cancelled":
		// No shared request IDs are allocated on this stateless transport.
		return true
	default:
		return false
	}
}

func mcpCompatParams(request mcpRPCRequest, params *mcpRPCParams) mcpRPCReply {
	if request.Method == "notifications/initialized" || request.Method == "notifications/cancelled" {
		return mcpReplyError(http.StatusBadRequest, -32600, "Notifications cannot have an ID", nil)
	}
	if len(request.Params) != 0 && (request.Params[0] != '{' || mcpDecodeJSON(request.Params, params) != nil) {
		return mcpReplyError(http.StatusBadRequest, -32602, "Invalid params", nil)
	}
	return mcpRPCReply{}
}

func mcpCompatBatch(w http.ResponseWriter, r *http.Request, wire []byte, p *MCPPrincipal) {
	var items []json.RawMessage
	if mcpDecodeJSON(wire, &items) != nil {
		if !json.Valid(wire) {
			mcpWriteRPCError(w, http.StatusBadRequest, nil, -32700, "Parse error", nil)
		} else {
			mcpWriteRPCError(w, http.StatusBadRequest, nil, -32600, "Invalid request", nil)
		}
		return
	}
	versions := r.Header.Values("MCP-Protocol-Version")
	if len(items) == 0 || len(items) > mcpCompatBatchLimit || mcpHasModernHeaders(r) ||
		len(versions) > 1 || len(versions) == 1 && versions[0] != mcpCompatOldestVersion {
		mcpWriteRPCError(w, http.StatusBadRequest, nil, -32600, "Invalid request", nil)
		return
	}

	type batchItem struct {
		request mcpRPCRequest
		params  mcpRPCParams
		reply   mcpRPCReply
	}
	calls := make([]batchItem, 0, len(items))
	invalidNotification := false
	for _, item := range items {
		var call batchItem
		request := &call.request
		if err := mcpDecodeJSON(item, request); err != nil || request.JSONRPC != "2.0" ||
			request.Method == "" || !mcpValidRPCID(request.ID) {
			call.request.ID = nil
			call.reply = mcpReplyError(http.StatusOK, -32600, "Invalid request", nil)
		} else if request.Method == "initialize" || mcpHasModernMetadata(request.Params) {
			mcpWriteRPCError(w, http.StatusBadRequest, nil, -32600, "Invalid request", nil)
			return
		} else if len(request.ID) == 0 {
			invalidNotification = invalidNotification || !mcpCompatAcceptsNotification(*request)
			continue
		} else {
			call.reply = mcpCompatParams(*request, &call.params)
			if call.reply.rpcError == nil {
				if scope := mcpCompatBatchMissingScope(p, request.Method, call.params); scope != "" {
					mcpChallenge(w, http.StatusForbidden, "insufficient_scope", scope)
					return
				}
			}
		}
		calls = append(calls, call)
	}
	w.Header().Set("MCP-Protocol-Version", mcpCompatOldestVersion)
	if len(calls) == 0 {
		if invalidNotification {
			w.WriteHeader(http.StatusBadRequest)
		} else {
			w.WriteHeader(http.StatusAccepted)
		}
		return
	}
	responses := make([]map[string]any, 0, len(calls))
	for _, call := range calls {
		reply := call.reply
		if reply.rpcError == nil {
			reply = mcpExecute(r, call.request, call.params, p, mcpCompatOldestVersion)
			if reply.missingScope != "" {
				mcpChallenge(w, http.StatusForbidden, "insufficient_scope", reply.missingScope)
				return
			}
		}
		responses = append(responses, reply.envelope(call.request.ID))
	}
	mcpWriteJSON(w, http.StatusOK, responses)
}

// Authorize all batch members before running any tool in the batch, since a
// missing scope requires a single HTTP challenge for the entire request.
func mcpCompatBatchMissingScope(p *MCPPrincipal, method string, params mcpRPCParams) MCPScope {
	switch method {
	case "tools/call":
		if tool, ok := mcpTools[params.Name]; ok {
			if failure := mcpCheckToolScopes(p, tool); failure != nil {
				return failure.missingScope
			}
		}
	case "resources/read":
		if mcpResourceReader != nil && p.RequireScopes(MCPScopeRead) != nil {
			return MCPScopeRead
		}
	}
	return ""
}

func mcpCompatToolDefinitions(tools []MCPTool) []map[string]any {
	definitions := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		definitions = append(definitions, map[string]any{
			"name": tool.Name, "description": tool.Description,
			"inputSchema": tool.InputSchema, "annotations": tool.Annotations,
		})
	}
	return definitions
}

func mcpCompatToolResult(value *MCPToolResult) map[string]any {
	content := make([]MCPContent, 0, len(value.Content))
	for _, block := range value.Content {
		if block.Type == "resource_link" {
			block = MCPContent{Type: "text", Text: block.URI}
		}
		content = append(content, block)
	}
	return map[string]any{"content": content, "isError": value.IsError}
}

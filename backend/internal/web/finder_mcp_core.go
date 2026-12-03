package web

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

type MCPScope string

const (
	MCPScopeRead     MCPScope = "finder:read"
	MCPScopeCreate   MCPScope = "finder:create"
	MCPScopeModify   MCPScope = "finder:modify"
	MCPScopeDelete   MCPScope = "finder:delete"
	MCPScopeShare    MCPScope = "finder:share"
	MCPScopeRevoke   MCPScope = "finder:revoke"
	MCPScopeDownload MCPScope = "finder:download"
	MCPScopePurge    MCPScope = "finder:purge"
	MCPScopeAdmin    MCPScope = "finder:admin"
)

var mcpScopes = []MCPScope{
	MCPScopeRead, MCPScopeCreate, MCPScopeModify, MCPScopeDelete,
	MCPScopeShare, MCPScopeRevoke, MCPScopeDownload, MCPScopePurge, MCPScopeAdmin,
}

type MCPPrincipal struct {
	User                           *users.User
	subject, clientID, issuer, ref string
	localKind, localGrantID        string
	expires                        time.Time
	scopes                         map[MCPScope]bool
	paths                          map[MCPScope]map[string][]string
	key                            []byte
}

func (p *MCPPrincipal) GrantRef() string { return p.ref }

func (p *MCPPrincipal) RequireScopes(scopes ...MCPScope) *MCPError {
	if p == nil || p.User == nil || !p.expires.IsZero() && !time.Now().Before(p.expires) {
		return mcpPermissionDenied()
	}
	for _, scope := range scopes {
		if !p.scopes[scope] {
			return &MCPError{Code: "PERMISSION_DENIED", Message: "Additional Finder MCP scope is required.", NextAction: "authorize", missingScope: scope}
		}
		if scope == MCPScopeAdmin && !p.User.Permissions.Admin ||
			(scope == MCPScopeShare || scope == MCPScopeRevoke) && !p.User.Permissions.Share {
			return mcpPermissionDenied()
		}
	}
	return nil
}

type MCPError struct {
	Code         string `json:"code"`
	Message      string `json:"message"`
	Retryable    bool   `json:"retryable"`
	NextAction   string `json:"next_action"`
	missingScope MCPScope
}

func (e *MCPError) Error() string { return e.Message }

func mcpPermissionDenied() *MCPError {
	return &MCPError{Code: "PERMISSION_DENIED", Message: "Finder access is denied.", NextAction: "check_permissions"}
}

func mcpInvalidArguments() *MCPError {
	return &MCPError{Code: "INVALID_ARGUMENT", Message: "Tool arguments do not match the required format.", NextAction: "correct_arguments"}
}

func mcpInternalError() *MCPError {
	return &MCPError{Code: "INTERNAL_ERROR", Message: "Finder could not complete the request.", NextAction: "check_status"}
}

type MCPContent struct {
	Type        string `json:"type"`
	Text        string `json:"text,omitempty"`
	URI         string `json:"uri,omitempty"`
	Name        string `json:"name,omitempty"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

type MCPToolResult struct {
	StructuredContent map[string]any `json:"structuredContent,omitempty"`
	Content           []MCPContent   `json:"content"`
	IsError           bool           `json:"isError"`
	ResultType        string         `json:"resultType"`
}

type MCPToolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

type MCPTool struct {
	inputValidator, outputValidator *jsonschema.Schema
	Name                            string                                                                           `json:"name"`
	Description                     string                                                                           `json:"description"`
	InputSchema                     map[string]any                                                                   `json:"inputSchema"`
	OutputSchema                    map[string]any                                                                   `json:"outputSchema"`
	Annotations                     MCPToolAnnotations                                                               `json:"annotations"`
	Scopes                          []MCPScope                                                                       `json:"-"`
	AnyScopes                       []MCPScope                                                                       `json:"-"`
	LocalScopes                     []MCPScope                                                                       `json:"-"`
	LocalAnyScopes                  []MCPScope                                                                       `json:"-"`
	Authorize                       func(context.Context, *MCPPrincipal, json.RawMessage) *MCPError                  `json:"-"`
	ReplayAuthorize                 func(context.Context, *MCPPrincipal, json.RawMessage, MCPToolResult) *MCPError   `json:"-"`
	RequiresRequestID               func(json.RawMessage) bool                                                       `json:"-"`
	Handler                         func(context.Context, *MCPPrincipal, json.RawMessage) (MCPToolResult, *MCPError) `json:"-"`
}

func (t MCPTool) requiredScopes(p *MCPPrincipal) (allScopes, anyScopes []MCPScope) {
	if p.localGrantID != "" && len(t.LocalScopes)+len(t.LocalAnyScopes) != 0 {
		return t.LocalScopes, t.LocalAnyScopes
	}
	return t.Scopes, t.AnyScopes
}

var (
	mcpToolName       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	mcpTools          = map[string]MCPTool{}
	mcpResourceReader func(context.Context, *MCPPrincipal, string) (map[string]any, *MCPError)
	mcpPublicRoutes   []func(*http.ServeMux)
	mcpWebRoutes      []func(*http.ServeMux)
)

// RegisterMCPTool registers a Finder tool during package initialization.
func RegisterMCPTool(tool MCPTool) {
	if !mcpToolName.MatchString(tool.Name) || tool.Handler == nil ||
		tool.InputSchema["type"] != "object" || tool.OutputSchema["type"] != "object" || len(tool.Scopes)+len(tool.AnyScopes) == 0 {
		panic("invalid Finder MCP tool registration: " + tool.Name)
	}
	if _, exists := mcpTools[tool.Name]; exists {
		panic("duplicate Finder MCP tool registration: " + tool.Name)
	}
	for _, scopes := range [][]MCPScope{tool.Scopes, tool.AnyScopes, tool.LocalScopes, tool.LocalAnyScopes} {
		for _, scope := range scopes {
			if !slices.Contains(mcpScopes, scope) {
				panic("invalid Finder MCP scope on tool: " + tool.Name)
			}
		}
	}
	var err error
	tool.InputSchema, tool.inputValidator, err = mcpCompileSchema(tool.InputSchema, !tool.Annotations.ReadOnlyHint, tool.RequiresRequestID == nil)
	if err != nil {
		panic("invalid Finder MCP input schema for " + tool.Name + ": " + err.Error())
	}
	tool.OutputSchema, tool.outputValidator, err = mcpCompileSchema(tool.OutputSchema, false, false)
	if err != nil {
		panic("invalid Finder MCP output schema for " + tool.Name + ": " + err.Error())
	}
	tool.Annotations.OpenWorldHint = false
	mcpTools[tool.Name] = tool
}

func RegisterMCPResourceReader(read func(context.Context, *MCPPrincipal, string) (map[string]any, *MCPError)) {
	if read == nil || mcpResourceReader != nil {
		panic("invalid Finder MCP resource reader registration")
	}
	mcpResourceReader = read
}

func RegisterMCPPublicRoutes(register func(*http.ServeMux)) {
	mcpPublicRoutes = append(mcpPublicRoutes, register)
}

func RegisterMCPWebRoutes(register func(*http.ServeMux)) {
	mcpWebRoutes = append(mcpWebRoutes, register)
}

type mcpLocalSchemaLoader struct{}

func (mcpLocalSchemaLoader) Load(string) (any, error) {
	return nil, errors.New("external Finder tool schema references are disabled")
}

func mcpDecodeJSON(raw []byte, out any) error {
	if !jsontext.Value(raw).IsValid() {
		return errors.New("invalid or ambiguous JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(out)
}

func mcpCompileSchema(original map[string]any, mutation, required bool) (map[string]any, *jsonschema.Schema, error) {
	data, err := json.Marshal(original)
	if err != nil {
		return nil, nil, err
	}
	var schema map[string]any
	if err := mcpDecodeJSON(data, &schema); err != nil {
		return nil, nil, err
	}
	if mutation {
		props, ok := schema["properties"].(map[string]any)
		if !ok {
			props = make(map[string]any)
			schema["properties"] = props
		}
		if _, exists := props["request_id"]; !exists {
			props["request_id"] = map[string]any{"type": "string", "format": "uuid", "description": "Stable UUID for retrying this operation."}
		}
		if required {
			fields, _ := schema["required"].([]any)
			if !slices.Contains(fields, any("request_id")) {
				schema["required"] = append(fields, "request_id")
			}
		}
	}
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.UseLoader(mcpLocalSchemaLoader{})
	const schemaURL = "urn:finder:mcp:tool-schema"
	if err := compiler.AddResource(schemaURL, schema); err != nil {
		return nil, nil, err
	}
	validated, err := compiler.Compile(schemaURL)
	return schema, validated, err
}

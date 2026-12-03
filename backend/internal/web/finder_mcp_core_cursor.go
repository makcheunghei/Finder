package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"path"
	"strings"
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

const mcpCursorTTL = 15 * time.Minute

type mcpPageCursor struct {
	Binding string `json:"b"`
	Offset  int    `json:"o"`
	Expiry  int64  `json:"exp"`
}

func mcpMAC(key []byte, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

func (p *MCPPrincipal) mcpCursorBinding(tool string, query any, snapshot string) (string, *MCPError) {
	if len(p.key) == 0 || p.User == nil || snapshot == "" {
		return "", mcpInternalError()
	}
	acl, err := state.FinderMCPACLRevision(p.User)
	if err != nil {
		return "", mcpInternalError()
	}
	data, err := json.Marshal([]any{tool, query, snapshot, p.mcpGrantPolicy(),
		p.User.Permissions, p.User.BackendScopes, p.User.BackendSourcePermissions, acl})
	if err != nil {
		return "", mcpInvalidArguments()
	}
	return base64.RawURLEncoding.EncodeToString(mcpMAC(p.key, data)), nil
}

func (p *MCPPrincipal) EncodeCursor(tool string, query any, snapshot string, offset int) (*string, *MCPError) {
	if offset <= 0 {
		return nil, mcpInvalidArguments()
	}
	binding, failure := p.mcpCursorBinding(tool, query, snapshot)
	if failure != nil {
		return nil, failure
	}
	value, err := json.Marshal(mcpPageCursor{binding, offset, time.Now().Add(mcpCursorTTL).Unix()})
	if err != nil {
		return nil, mcpInternalError()
	}
	token := base64.RawURLEncoding.EncodeToString(value) + "." + base64.RawURLEncoding.EncodeToString(mcpMAC(p.key, value))
	return &token, nil
}

func (p *MCPPrincipal) DecodeCursor(tool string, query any, snapshot, cursor string) (int, *MCPError) {
	if cursor == "" {
		return 0, nil
	}
	expired := &MCPError{Code: "CURSOR_EXPIRED", Message: "Start again from the first page.", NextAction: "first_page"}
	if len(cursor) > 512 || len(p.key) == 0 {
		return 0, expired
	}
	payload, signature, ok := strings.Cut(cursor, ".")
	wire, wireErr := base64.RawURLEncoding.Strict().DecodeString(payload)
	mac, macErr := base64.RawURLEncoding.Strict().DecodeString(signature)
	if !ok || wireErr != nil || macErr != nil || !hmac.Equal(mac, mcpMAC(p.key, wire)) {
		return 0, expired
	}
	var decoded mcpPageCursor
	if err := json.Unmarshal(wire, &decoded); err != nil || decoded.Expiry <= time.Now().Unix() || decoded.Offset <= 0 {
		return 0, expired
	}
	binding, failure := p.mcpCursorBinding(tool, query, snapshot)
	if failure != nil {
		return 0, failure
	}
	if decoded.Binding != binding {
		return 0, expired
	}
	return decoded.Offset, nil
}

// mcpToolVisible checks whether the currently mapped account has at least one
// usable prefix per static tool scope. Dynamic targets are checked at call time.
func (p *MCPPrincipal) mcpToolVisible(tool MCPTool) bool {
	allScopes, anyScopes := tool.requiredScopes(p)
	if p.RequireScopes(allScopes...) != nil {
		return false
	}
	for _, scope := range allScopes {
		if !p.mcpScopeAvailable(scope) {
			return false
		}
	}
	if len(anyScopes) == 0 {
		return true
	}
	for _, scope := range anyScopes {
		if p.RequireScopes(scope) == nil && p.mcpScopeAvailable(scope) {
			return true
		}
	}
	return false
}

func (p *MCPPrincipal) mcpScopeAvailable(scope MCPScope) bool {
	for source, prefixes := range p.paths[scope] {
		if p.localGrantID != "" {
			if p.mcpLocalSourceScopeAvailable(scope, source) {
				return true
			}
			continue
		}
		for _, prefix := range prefixes {
			_, _, failure := p.mcpAuthorizedPath(scope, source, prefix)
			if failure == nil || failure.Code == "SOURCE_OFFLINE" {
				return true
			}
			// A root grant for file mutation is meaningful below the Finder root.
			if prefix == "/" && mcpChildOnlyScope(scope) {
				cfg := settings.Config.Server.NameToSource[source]
				perms, err := p.User.FilePermsForSourceName(source)
				if cfg != nil && !cfg.Config.Disabled && err == nil && mcpSourceAllowsScope(scope, perms, cfg.Config) {
					return true
				}
			}
		}
	}
	return false
}

func (p *MCPPrincipal) mcpLocalSourceScopeAvailable(scope MCPScope, source string) bool {
	cfg := settings.Config.Server.NameToSource[source]
	perms, err := p.User.FilePermsForSourceName(source)
	if cfg == nil || cfg.Config.Disabled || err != nil || !mcpSourceAllowsScope(scope, perms, cfg.Config) {
		return false
	}
	bound, err := p.User.GetScopeForSourceName(source)
	if err != nil {
		return false
	}
	if !mcpChildOnlyScope(scope) {
		_, _, failure := p.mcpAuthorizedPath(scope, source, "/")
		if failure == nil || failure.Code == "SOURCE_OFFLINE" {
			return true
		}
	} else if state.AccessPermitted(cfg.Path, utils.IndexPathFromNormalized(utils.JoinScopedIndexPath(bound, "/"), true), p.User.Username) {
		// The scope root cannot be mutated, but a writable ACL can be inherited by new children.
		return true
	}
	// A rule below a denied account root can still allow access to a descendant.
	rules, err := state.FinderMCPAccessRules(cfg.Path)
	if err != nil {
		return false
	}
	root := strings.ToLower(path.Clean("/" + bound))
	for rule := range rules {
		candidate := path.Clean(rule)
		if candidate == root || !mcpWithin(root, candidate) {
			continue
		}
		name := "/" + strings.TrimPrefix(strings.TrimPrefix(candidate, root), "/")
		_, _, failure := p.mcpAuthorizedPath(scope, source, name)
		if failure == nil || failure.Code == "SOURCE_OFFLINE" {
			return true
		}
	}
	return false
}

func init() {
	state.RegisterFinderJobGrantIdentity(MCPGrantRefKey)
	state.RegisterFinderJobGrantLoader(func(ctx context.Context, owner uint64, ref string) (func(string, string, string) error, error) {
		p, failure := ReauthorizeMCPGrant(ctx, owner, ref)
		if failure != nil {
			return nil, failure
		}
		return func(op, source, logicalPath string) error {
			operation, subtree := strings.CutSuffix(op, "-tree")
			scope := MCPScope("finder:" + operation)
			var failure *MCPError
			if op == "create-staged" {
				_, _, _, failure = p.mcpLogicalPath(MCPScopeCreate, source, logicalPath)
			} else if subtree {
				failure = p.RequireSubtree(scope, source, logicalPath)
			} else {
				failure = p.RequirePath(scope, source, logicalPath)
			}
			if failure != nil {
				return failure
			}
			return nil
		}, nil
	})
}

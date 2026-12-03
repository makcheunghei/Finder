package web

import (
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

func mcpValidPath(value string) bool {
	if runtime.GOOS == "windows" && strings.Contains(value, ":") {
		return false
	}
	return utf8.ValidString(value) && strings.HasPrefix(value, "/") &&
		path.Clean(value) == value && !strings.ContainsAny(value, "\\\x00")
}

func mcpWithin(prefix, name string) bool {
	return prefix == "/" || name == prefix || strings.HasPrefix(name, prefix+"/")
}

func (p *MCPPrincipal) pathInGrant(scope MCPScope, source, name string) bool {
	for _, prefix := range p.paths[scope][source] {
		if mcpWithin(prefix, name) {
			return true
		}
	}
	return false
}

func (p *MCPPrincipal) CanSeeSource(source string) bool {
	if p.RequireScopes(MCPScopeRead) != nil {
		return false
	}
	config := settings.Config.Server.NameToSource[source]
	perms, err := p.User.FilePermsForSourceName(source)
	return config != nil && !config.Config.Disabled && err == nil && perms.View && len(p.paths[MCPScopeRead][source]) > 0
}

// RequirePath checks both the logical address and its canonical target. The tool
// must still enforce containment when opening an entry or committing a mutation.
func (p *MCPPrincipal) RequirePath(scope MCPScope, source, name string) *MCPError {
	_, _, failure := p.mcpAuthorizedPath(scope, source, name)
	return failure
}

func (p *MCPPrincipal) mcpLogicalPath(scope MCPScope, source, name string) (*indexing.Index, string, string, *MCPError) {
	if failure := p.RequireScopes(scope); failure != nil {
		return nil, "", "", failure
	}
	if !mcpValidPath(name) {
		return nil, "", "", &MCPError{Code: "PATH_INVALID", Message: "Use a canonical Finder path.", NextAction: "check_path"}
	}
	if !p.pathInGrant(scope, source, name) {
		return nil, "", "", mcpPermissionDenied()
	}
	bound, err := p.User.GetScopeForSourceName(source)
	if err != nil {
		return nil, "", "", mcpPermissionDenied()
	}
	perms, err := p.User.FilePermsForSourceName(source)
	config := settings.Config.Server.NameToSource[source]
	if err != nil || config == nil || config.Config.Disabled || !mcpSourceAllowsScope(scope, perms, config.Config) ||
		name == "/" && mcpChildOnlyScope(scope) {
		return nil, "", "", mcpPermissionDenied()
	}
	idx := indexing.GetIndex(source)
	if idx == nil {
		return nil, "", "", &MCPError{Code: "SOURCE_OFFLINE", Message: "Finder source is unavailable.", Retryable: true, NextAction: "check_source"}
	}
	logical := utils.JoinScopedIndexPath(bound, name)
	logicalPath := utils.IndexPathFromNormalized(logical, true)
	if !state.AccessPermitted(idx.Path, logicalPath, p.User.Username) {
		return nil, "", "", mcpPermissionDenied()
	}
	return idx, bound, logical, nil
}

func mcpChildOnlyScope(scope MCPScope) bool {
	return scope == MCPScopeCreate || scope == MCPScopeModify || scope == MCPScopeDelete || scope == MCPScopePurge
}

// Global account gates such as Admin and Share are checked by RequireScopes.
func mcpSourceAllowsScope(scope MCPScope, perms users.SourceFilePermissions, config settings.SourceConfig) bool {
	switch scope {
	case MCPScopeRead:
		return perms.View
	case MCPScopeDownload:
		return perms.View && perms.Download && !config.Private
	case MCPScopeShare, MCPScopeRevoke:
		return perms.View && !config.Private
	case MCPScopeCreate:
		return perms.Create && !config.ReadOnly
	case MCPScopeModify:
		return perms.Modify && !config.ReadOnly
	case MCPScopeDelete, MCPScopePurge:
		return perms.Delete && !config.ReadOnly
	case MCPScopeAdmin:
		return true
	default:
		return false
	}
}

func (p *MCPPrincipal) mcpAuthorizedPath(scope MCPScope, source, name string) (*indexing.Index, string, *MCPError) {
	idx, bound, logical, failure := p.mcpLogicalPath(scope, source, name)
	if failure != nil {
		return nil, "", failure
	}
	root, err := idx.GetRealPathForMutation(bound, bound)
	if err != nil {
		return nil, "", mcpPermissionDenied()
	}
	resolve := idx.GetRealPathForMutation
	if scope == MCPScopeDelete || scope == MCPScopePurge {
		resolve = idx.GetRealPathForRemoval
	}
	real, err := resolve(bound, logical)
	if err != nil {
		return nil, "", mcpPermissionDenied()
	}
	relative, err := filepath.Rel(root, real)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return nil, "", mcpPermissionDenied()
	}
	canonical := path.Clean("/" + filepath.ToSlash(relative))
	if !p.pathInGrant(scope, source, canonical) || !state.AccessPermittedAtRealPath(idx, p.User.Username, real, true) {
		return nil, "", mcpPermissionDenied()
	}
	return idx, real, nil
}

// RequireSubtree rejects recursive operations and aggregates that would include
// descendants denied by Finder ACLs. A grant prefix covers only its own subtree.
func (p *MCPPrincipal) RequireSubtree(scope MCPScope, source, name string) *MCPError {
	idx, real, failure := p.mcpAuthorizedPath(scope, source, name)
	if failure != nil {
		return failure
	}
	bound, err := p.User.GetScopeForSourceName(source)
	if err != nil {
		return mcpPermissionDenied()
	}
	logical := strings.ToLower(path.Clean(utils.JoinScopedIndexPath(bound, name)))
	sourceRoot, err := filepath.EvalSymlinks(idx.Path)
	if err != nil {
		return mcpPermissionDenied()
	}
	sourceRoot, err = filepath.Abs(sourceRoot)
	if err != nil {
		return mcpPermissionDenied()
	}
	relative, err := filepath.Rel(sourceRoot, real)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return mcpPermissionDenied()
	}
	canonical := strings.ToLower(path.Clean("/" + filepath.ToSlash(relative)))
	rules, err := state.FinderMCPAccessRules(idx.Path)
	if err != nil {
		return mcpPermissionDenied()
	}
	for key := range rules {
		candidate := strings.ToLower(path.Clean(key))
		if (mcpWithin(logical, candidate) || mcpWithin(canonical, candidate)) &&
			!state.AccessPermitted(idx.Path, utils.IndexPathFromNormalized(candidate, true), p.User.Username) {
			return mcpPermissionDenied()
		}
	}
	return nil
}

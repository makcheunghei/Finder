package web

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"slices"
	"strings"

	"github.com/gtsteffaniak/filebrowser/backend/internal/database/access"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/quota"
	findererrors "github.com/gtsteffaniak/filebrowser/backend/internal/errors"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

func finderBrowseQuotaRow(source, logical string, quota quota.Snapshot) map[string]any {
	var limit, remaining any
	if quota.LimitBytes > 0 {
		limit = quota.LimitBytes
		free := quota.LimitBytes - quota.UsedBytes - quota.ReservedBytes
		if free < 0 {
			free = 0
		}
		remaining = free
	}
	return map[string]any{
		"source": source, "path": logical, "kind": quota.Kind,
		"limit_bytes": limit, "used_bytes": quota.UsedBytes, "remaining_bytes": remaining,
		"reserved_bytes": quota.ReservedBytes, "meter": quota.EffectiveMeter,
		"measurement_status": quota.MeasurementStatus,
	}
}

func finderBrowseQuotaUsage(_ context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	var args finderBrowseArgs
	if json.Unmarshal(raw, &args) != nil {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	names, failure := finderBrowseSearchSourceNames(p, args.Source)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	items := make([]map[string]any, 0)
	for _, source := range names {
		config := settings.Config.Server.NameToSource[source]
		bound, err := p.User.GetScopeForSourceName(source)
		if err != nil {
			continue
		}
		if p.RequireSubtree(MCPScopeRead, source, "/") == nil {
			for _, scope := range p.User.BackendScopes {
				if scope.Path != config.Path {
					continue
				}
				snapshot := state.ScopeQuotaSnapshot(p.User, source, scope.Quota)
				if snapshot.Kind == "" {
					snapshot = state.FolderQuotaUsagePreview(source, bound)
					snapshot.Kind = "scope"
				}
				items = append(items, finderBrowseQuotaRow(source, "/", snapshot))
				break
			}
		}
		folders := state.ListFolderQuotasForSource(config.Path)
		slices.SortFunc(folders, func(a, b quota.FolderQuota) int {
			if a.Path == b.Path {
				if a.UserID < b.UserID {
					return -1
				}
				if a.UserID > b.UserID {
					return 1
				}
				return 0
			}
			if a.Path < b.Path {
				return -1
			}
			return 1
		})
		for _, folder := range folders {
			logical, inside := finderBrowseRelative(bound, folder.Path)
			if !inside || (folder.UserID != 0 && folder.UserID != p.User.ID) ||
				p.RequireSubtree(MCPScopeRead, source, logical) != nil {
				continue
			}
			snapshot := state.FolderQuotaSnapshot(folder, source)
			items = append(items, finderBrowseQuotaRow(source, logical, snapshot))
		}
	}
	return finderBrowseResult(map[string]any{"items": items})
}

type finderBrowseAccessArgs struct {
	Source  string `json:"source"`
	Path    string `json:"path"`
	Subject struct {
		Type string `json:"type"`
		Name string `json:"name"`
	} `json:"subject"`
	Permissions string `json:"permissions"`
}

func finderBrowseAuthorizeAccess(write bool) func(context.Context, *MCPPrincipal, json.RawMessage) *MCPError {
	return func(_ context.Context, p *MCPPrincipal, raw json.RawMessage) *MCPError {
		var args finderBrowseAccessArgs
		if json.Unmarshal(raw, &args) != nil {
			return mcpInvalidArguments()
		}
		if write {
			if args.Path == "/" {
				return finderBrowseError(state.ErrFinderPath)
			}
			return p.RequireSubtree(MCPScopeAdmin, args.Source, args.Path)
		}
		return p.RequirePath(MCPScopeAdmin, args.Source, args.Path)
	}
}

func finderBrowseRuleTarget(p *MCPPrincipal, args finderBrowseAccessArgs) (*indexing.Index, utils.IndexPath, string, *MCPError) {
	idx, real, failure := p.mcpAuthorizedPath(MCPScopeAdmin, args.Source, args.Path)
	if failure != nil {
		return nil, utils.IndexPath{}, "", failure
	}
	bound, err := p.User.GetScopeForSourceName(args.Source)
	if err != nil {
		return nil, utils.IndexPath{}, "", mcpPermissionDenied()
	}
	logical := utils.JoinScopedIndexPath(bound, args.Path)
	return idx, utils.IndexPathFromNormalized(logical, true), real, nil
}

func finderBrowseRuleSets(allow, deny access.FrontendRuleSet) (map[string]any, map[string]any) {
	asFields := func(set access.FrontendRuleSet) map[string]any {
		users := append([]string{}, set.Users...)
		groups := append([]string{}, set.Groups...)
		slices.Sort(users)
		slices.Sort(groups)
		return map[string]any{"users": users, "groups": groups}
	}
	return asFields(allow), asFields(deny)
}

func finderBrowseGetAccess(_ context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	var args finderBrowseAccessArgs
	if json.Unmarshal(raw, &args) != nil {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	idx, target, _, failure := finderBrowseRuleTarget(p, args)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	all, err := state.FinderMCPAccessRules(idx.Path)
	if err != nil {
		return MCPToolResult{}, finderBrowseError(err)
	}
	rule, found := all[strings.ToLower(target.RuleKey())]
	allow, deny := finderBrowseRuleSets(rule.Allow, rule.Deny)
	return finderBrowseResult(map[string]any{
		"source": args.Source, "path": path.Clean(args.Path), "allow": allow, "deny": deny,
		"deny_all": rule.DenyAll, "explicit": found, "source_deny_by_default": idx.Config.DenyByDefault,
	})
}

func finderBrowseSetAccess(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	var args finderBrowseAccessArgs
	if json.Unmarshal(raw, &args) != nil {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	args.Subject.Name = strings.TrimSpace(args.Subject.Name)
	if args.Subject.Name == "" {
		return MCPToolResult{}, mcpInvalidArguments()
	}

	fresh, failure := p.Reauthorize(ctx)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	if failure := finderBrowseAuthorizeAccess(true)(ctx, fresh, raw); failure != nil {
		return MCPToolResult{}, failure
	}
	idx, target, real, failure := finderBrowseRuleTarget(fresh, args)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	physical, err := finderBrowseRealIndexPath(idx, real)
	if err != nil {
		return MCPToolResult{}, finderBrowseError(err)
	}
	err = state.SetFinderMCPAccessRule(ctx, fresh.User, args.Source, access.SubjectRuleChange{
		Source: idx.Path, Target: target, Resolved: utils.IndexPathFromNormalized(physical, true),
		Kind: args.Subject.Type, Subject: args.Subject.Name, Decision: args.Permissions,
	})
	if err != nil {
		switch {
		case errors.Is(err, findererrors.ErrNotExist):
			return MCPToolResult{}, &MCPError{
				Code: "NOT_FOUND", Message: "The Finder user or group was not found.", NextAction: "check_subject",
			}
		case errors.Is(err, findererrors.ErrInvalidRequestParams):
			return MCPToolResult{}, mcpInvalidArguments()
		case errors.Is(err, findererrors.ErrAccessDenied):
			return MCPToolResult{}, mcpPermissionDenied()
		default:
			return MCPToolResult{}, finderBrowseError(err)
		}
	}
	return finderBrowseResult(map[string]any{
		"source": args.Source, "path": args.Path, "permissions": args.Permissions,
		"subject": map[string]any{"type": args.Subject.Type, "name": args.Subject.Name},
	})
}

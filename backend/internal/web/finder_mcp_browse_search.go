package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	dbsql "github.com/gtsteffaniak/filebrowser/backend/internal/database/sql"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing/iteminfo"
)

type finderBrowseSearchArgs struct {
	Query          string     `json:"query"`
	Source         string     `json:"source"`
	PathPrefix     string     `json:"path_prefix"`
	Type           string     `json:"type"`
	MinSize        *int64     `json:"min_size"`
	MaxSize        *int64     `json:"max_size"`
	ModifiedAfter  *time.Time `json:"modified_after"`
	ModifiedBefore *time.Time `json:"modified_before"`
	Sort           string     `json:"sort"`
	Limit          int        `json:"limit"`
	Cursor         string     `json:"cursor"`
}

func finderBrowseSearchSourceNames(p *MCPPrincipal, source string) ([]string, *MCPError) {
	if source == "" {
		return finderBrowseSourceNames(p), nil
	}
	if !p.CanSeeSource(source) {
		return nil, mcpPermissionDenied()
	}
	return []string{source}, nil
}

func finderBrowseRelative(bound, item string) (string, bool) {
	bound = path.Clean("/" + bound)
	item = path.Clean("/" + item)
	if !mcpWithin(bound, item) {
		return "", false
	}
	if bound == "/" {
		return item, true
	}
	if item == bound {
		return "/", true
	}
	return strings.TrimPrefix(item, bound), true
}

func finderBrowseSearch(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	var args finderBrowseSearchArgs
	if json.Unmarshal(raw, &args) != nil || !finderBrowseNormalizePage(&args.Sort, &args.Limit) ||
		(args.MinSize != nil && *args.MinSize < 0) || (args.MaxSize != nil && *args.MaxSize < 0) ||
		(args.MinSize != nil && args.MaxSize != nil && *args.MinSize > *args.MaxSize) ||
		(args.ModifiedAfter != nil && args.ModifiedBefore != nil && !args.ModifiedBefore.After(*args.ModifiedAfter)) {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	if args.PathPrefix == "" {
		args.PathPrefix = "/"
	}
	if !mcpValidPath(args.PathPrefix) {
		return MCPToolResult{}, finderBrowseError(state.ErrFinderPath)
	}
	args.Query = strings.TrimSpace(args.Query)
	args.Type = strings.ToLower(args.Type)
	names, failure := finderBrowseSearchSourceNames(p, args.Source)
	if failure != nil {
		if args.Cursor != "" && failure.Code == "PERMISSION_DENIED" {
			return MCPToolResult{}, finderBrowseCursorExpired()
		}
		return MCPToolResult{}, failure
	}
	search := dbsql.FinderIndexQuery{
		Name: args.Query, Type: args.Type, MinSize: args.MinSize, MaxSize: args.MaxSize,
		ModifiedAfter: args.ModifiedAfter, ModifiedBefore: args.ModifiedBefore, Sort: args.Sort,
	}
	// SQLite's lower() folds ASCII only. For Unicode terms the ordered row
	// visitor applies the Unicode name match before counting the result.
	foldInVisitor := len(args.Query) != utf8.RuneCountInString(args.Query)
	if foldInVisitor {
		search.Name = ""
	}
	bounds := make(map[string]string)
	for _, source := range names {
		idx := indexing.GetIndex(source)
		if idx == nil || idx.GetStatus() == indexing.UNAVAILABLE {
			if args.Source != "" && args.Cursor == "" {
				return MCPToolResult{}, finderBrowseError(state.ErrFinderOffline)
			}
			continue
		}
		if idx.Config.ResolvedRules.IndexingDisabled {
			if args.Source != "" && args.Cursor == "" {
				return MCPToolResult{}, finderBrowseError(indexing.ErrFinderIndexDisabled)
			}
			continue
		}
		bound, err := p.User.GetScopeForSourceName(source)
		if err != nil {
			continue
		}
		intersects := false
		for _, prefix := range p.paths[MCPScopeRead][source] {
			if mcpWithin(prefix, args.PathPrefix) || mcpWithin(args.PathPrefix, prefix) {
				intersects = true
				break
			}
		}
		if !intersects {
			continue
		}
		bounds[source] = bound
		indexPrefix := utils.JoinScopedIndexPath(bound, args.PathPrefix)
		search.Sources = append(search.Sources, dbsql.FinderIndexSource{
			Name: source, Prefix: strings.TrimSuffix(indexPrefix, "/") + "/",
		})
	}
	if args.Source != "" && len(search.Sources) == 0 && args.Cursor == "" {
		return MCPToolResult{}, mcpPermissionDenied()
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	acl, err := state.FinderMCPACLRevision(p.User)
	if err != nil {
		return MCPToolResult{}, finderBrowseError(err)
	}
	cursor := args.Cursor
	args.Cursor = ""
	var offset, seen int
	var snapshot string
	items := make([]finderBrowseItem, 0, args.Limit+1)
	err = indexing.VisitFinderSearch(ctx, search, func(indexSnapshot dbsql.FinderIndexSearchSnapshot) bool {
		snapshot = finderBrowseFingerprint([]any{search.Sources, indexSnapshot, acl, p.User.HideFileExt, p.User.ShowHidden})
		offset, failure = p.DecodeCursor("search_files", args, snapshot, cursor)
		return failure == nil
	}, func(source string, item iteminfo.FileInfo) bool {
		if foldInVisitor && !strings.Contains(strings.ToLower(item.Name), strings.ToLower(args.Query)) {
			return true
		}
		logical, ok := finderBrowseRelative(bounds[source], item.Path)
		idx := indexing.GetIndex(source)
		if !ok || idx == nil || strings.HasPrefix(item.Name, finderMCPFileStagePrefix) || !idx.IsViewable(item.IsDir, item.Path, false, item.Hidden) ||
			(item.Hidden && !p.User.ShowHidden) ||
			(!item.IsDir && utils.HideFileByExt(item.Name, p.User.HideFileExt)) ||
			p.RequirePath(MCPScopeRead, source, logical) != nil {
			return true
		}
		size := &item.Size
		kind, mime := "file", &item.Type
		if item.IsDir {
			kind, mime = "directory", nil
			if p.RequireSubtree(MCPScopeRead, source, logical) != nil {
				if args.MinSize != nil || args.MaxSize != nil || strings.HasPrefix(args.Sort, "size") {
					return true
				}
				size = nil
			}
		}
		seen++
		if seen > offset {
			items = append(items, finderBrowseItem{
				Source: source, Path: logical, Name: item.Name, Type: kind, MIME: mime, Size: size, Modified: item.ModTime,
			})
		}
		return len(items) <= args.Limit
	})
	if failure != nil {
		return MCPToolResult{}, failure
	}
	if err != nil {
		return MCPToolResult{}, finderBrowseError(err)
	}
	currentACL, err := state.FinderMCPACLRevision(p.User)
	if err != nil {
		return MCPToolResult{}, finderBrowseError(err)
	}
	if !bytes.Equal(acl, currentACL) || offset < 0 || seen < offset {
		return MCPToolResult{}, finderBrowseCursorExpired()
	}
	more := len(items) > args.Limit
	if more {
		items = items[:args.Limit]
	}
	return finderBrowsePage(p, "search_files", args, snapshot, offset+len(items), more, items)
}

func finderBrowseIndexStatus(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	var args finderBrowseArgs
	if json.Unmarshal(raw, &args) != nil {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	names, failure := finderBrowseSearchSourceNames(p, args.Source)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	items := make([]map[string]any, 0, len(names))
	for _, source := range names {
		item := map[string]any{"source": source, "state": "unavailable", "last_scan_at": nil, "index_version": nil}
		idx := indexing.GetIndex(source)
		if idx != nil {
			item["state"] = string(idx.GetStatus())
			if idx.FinderReindexRunning() && idx.GetStatus() != indexing.UNAVAILABLE {
				item["state"] = string(indexing.INDEXING)
			}
			if idx.Config.ResolvedRules.IndexingDisabled {
				item["state"] = "disabled"
			} else if idx.GetStatus() != indexing.UNAVAILABLE && p.RequireSubtree(MCPScopeRead, source, "/") == nil {
				bound, _ := p.User.GetScopeForSourceName(source)
				if path.Clean("/"+bound) == "/" {
					info, err := idx.FinderIndexRevision(ctx)
					if err != nil {
						return MCPToolResult{}, finderBrowseError(err)
					}
					item["index_version"] = info.Version
					last := idx.GetLastIndexed()
					if info.LastReindexed != nil && info.LastReindexed.After(last) {
						last = *info.LastReindexed
					}
					if !last.IsZero() {
						item["last_scan_at"] = last.UTC()
					}
				}
			}
		}
		items = append(items, item)
	}
	return finderBrowseResult(map[string]any{"items": items})
}

func finderBrowseReindexPath(p *MCPPrincipal, args finderBrowseArgs) (string, *MCPError) {
	if args.Path == "" {
		bound, err := p.User.GetScopeForSourceName(args.Source)
		if err != nil || path.Clean("/"+bound) != "/" {
			return "", mcpPermissionDenied()
		}
		args.Path = "/"
	}
	if failure := p.RequireSubtree(MCPScopeAdmin, args.Source, args.Path); failure != nil {
		return "", failure
	}
	return args.Path, nil
}

func finderBrowseAuthorizeReindex(_ context.Context, p *MCPPrincipal, raw json.RawMessage) *MCPError {
	var args finderBrowseArgs
	if json.Unmarshal(raw, &args) != nil {
		return mcpInvalidArguments()
	}
	_, failure := finderBrowseReindexPath(p, args)
	return failure
}

func finderBrowseTriggerReindex(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	var args finderBrowseArgs
	if json.Unmarshal(raw, &args) != nil {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	logical, failure := finderBrowseReindexPath(p, args)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	idx, real, failure := p.mcpAuthorizedPath(MCPScopeAdmin, args.Source, logical)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	if idx.Config.ResolvedRules.IndexingDisabled {
		return MCPToolResult{}, finderBrowseError(indexing.ErrFinderIndexDisabled)
	}
	dir, err := finderBrowseOpenDirectory(idx, real)
	if err != nil {
		if errors.Is(err, fs.ErrInvalid) {
			return MCPToolResult{}, finderBrowseError(state.ErrFinderPath)
		}
		return MCPToolResult{}, finderBrowseError(err)
	}
	dir.Close()
	job, err := state.CreateFinderJobContext(ctx, p.User, state.FinderJobRequest{
		Kind: "reindex", GrantRef: p.GrantRef(), RequestID: args.RequestID,
		Items: []state.CopyTarget{{FromSource: args.Source, FromPath: logical}},
	})
	if err != nil {
		return MCPToolResult{}, finderBrowseError(err)
	}
	return finderBrowseResult(map[string]any{"job_id": job.ID, "state": job.State})
}

func finderBrowseExecuteReindex(ctx context.Context, user *users.User, _ string, target state.CopyTarget, _, _ string) error {
	if !user.Permissions.Admin {
		return state.ErrFinderPermission
	}
	idx := indexing.GetIndex(target.FromSource)
	if idx == nil || idx.GetStatus() == indexing.UNAVAILABLE {
		return state.ErrFinderOffline
	}
	bound, err := user.GetScopeForSourceName(target.FromSource)
	if err != nil {
		return state.ErrFinderPermission
	}
	full := utils.JoinScopedIndexPath(bound, target.FromPath)
	real, err := idx.GetRealPathForMutation(bound, full)
	if err != nil {
		return err
	}
	physical, err := finderBrowseRealIndexPath(idx, real)
	if err != nil || physical != path.Clean(full) {
		return state.ErrFinderPermission
	}
	dir, err := finderBrowseOpenDirectory(idx, real)
	if err != nil {
		return err
	}
	defer dir.Close()
	return idx.ReindexFinderScope(ctx, dir, full, func(indexPath string) error {
		logical, ok := finderBrowseRelative(bound, indexPath)
		if !ok || !state.AccessPermitted(idx.Path, utils.IndexPathFromNormalized(indexPath, true), user.Username) {
			return state.ErrFinderPermission
		}
		return state.AuthorizeFinderJobPath(ctx, "admin", target.FromSource, logical)
	}, func() error {
		currentUser, err := state.FinderMCPUser(user.ID)
		if err != nil || !currentUser.Permissions.Admin ||
			indexing.GetIndex(target.FromSource) != idx {
			return state.ErrFinderPermission
		}
		currentBound, err := currentUser.GetScopeForSourceName(target.FromSource)
		if err != nil || path.Clean("/"+currentBound) != path.Clean("/"+bound) {
			return state.ErrFinderPermission
		}

		// The resolved directory may have been replaced while the job was
		// walking the originally opened tree.
		currentReal, err := idx.GetRealPathForMutation(bound, full)
		if err != nil || currentReal != real {
			return state.ErrFinderConflict
		}
		openInfo, openErr := dir.Stat(".")
		currentInfo, currentErr := os.Stat(currentReal)
		if openErr != nil || currentErr != nil || !os.SameFile(openInfo, currentInfo) {
			return state.ErrFinderConflict
		}
		fresh, err := state.RefreshFinderJobAuthorization(ctx)
		if err != nil {
			return err
		}
		return state.AuthorizeFinderJobPath(fresh, "admin-tree", target.FromSource, target.FromPath)
	})
}

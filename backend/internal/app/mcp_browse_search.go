package app

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/search"
)

type mcpBrowseSearch struct {
	mcpBrowsePage
	Query, Source, Path, Kind string
	MinSize, MaxSize          int64
	After, Before             time.Time
}

func mcpBrowseSearchInput(args map[string]any) (mcpBrowseSearch, error) {
	opts, err := mcpBrowsePageOptions(args)
	if err != nil {
		return mcpBrowseSearch{}, err
	}
	query := strings.Join(strings.Fields(strings.ToLower(mcpBrowseString(args, "query"))), " ")
	if query == "" {
		return mcpBrowseSearch{}, mcpErr("INVALID_ARGUMENT", "query must contain a search term.")
	}
	prefix := mcpBrowseString(args, "path_prefix")
	if prefix == "" {
		prefix = "/"
	}
	if _, err := policy.CanonicalPath(prefix); err != nil {
		return mcpBrowseSearch{}, mcpBrowseError(err)
	}
	minimum, err := mcpBrowseInt(args, "min_size", -1)
	if err != nil {
		return mcpBrowseSearch{}, err
	}
	maximum, err := mcpBrowseInt(args, "max_size", -1)
	if err != nil {
		return mcpBrowseSearch{}, err
	}
	if args["min_size"] != nil && minimum < 0 || args["max_size"] != nil && maximum < 0 ||
		maximum >= 0 && minimum > maximum {
		return mcpBrowseSearch{}, mcpErr("INVALID_ARGUMENT", "Use a nonnegative, ordered size range.")
	}
	after, err := mcpBrowseDate(args, "modified_after")
	if err != nil {
		return mcpBrowseSearch{}, err
	}
	before, err := mcpBrowseDate(args, "modified_before")
	if err != nil {
		return mcpBrowseSearch{}, err
	}
	if !before.IsZero() && !after.IsZero() && after.After(before) {
		return mcpBrowseSearch{}, mcpErr("INVALID_ARGUMENT", "Use an ordered modification time range.")
	}
	kind := mcpBrowseString(args, "type")
	switch kind {
	case "", "file", "directory", "other":
	default:
		return mcpBrowseSearch{}, mcpErr("INVALID_ARGUMENT", "Unknown Finder item type.")
	}
	return mcpBrowseSearch{
		mcpBrowsePage: opts, Query: query, Source: mcpBrowseString(args, "source"), Path: prefix,
		Kind: kind, MinSize: minimum, MaxSize: maximum, After: after, Before: before,
	}, nil
}

func mcpBrowseDate(args map[string]any, key string) (time.Time, error) {
	raw := mcpBrowseString(args, key)
	if raw == "" {
		return time.Time{}, nil
	}
	value, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, mcpErr("INVALID_ARGUMENT", key+" must be an RFC 3339 timestamp.")
	}
	return value.UTC(), nil
}

func (input mcpBrowseSearch) matches(row mcpBrowseRow) bool {
	if input.Kind != "" && row.kind != input.Kind {
		return false
	}
	size := mcpBrowseSize(row)
	return (input.MinSize < 0 || size >= input.MinSize) &&
		(input.MaxSize < 0 || size >= 0 && size <= input.MaxSize) &&
		(input.After.IsZero() || row.meta.Modified.After(input.After)) &&
		(input.Before.IsZero() || row.meta.Modified.Before(input.Before))
}

func (a *App) mcpBrowseSearchDirs(acl *policy.Snapshot, input mcpBrowseSearch) ([]searchScope, error) {
	names, err := a.mcpBrowseSourceNames(acl, input.Source)
	if err != nil {
		return nil, err
	}
	dirs := make([]searchScope, 0, len(names))
	for _, name := range names {
		canonical, err := acl.Resolve(name, input.Path, policy.View)
		if err != nil {
			if input.Source != "" {
				return nil, mcpBrowseError(err)
			}
			continue
		}
		dirs = append(dirs, searchScope{source: name, path: canonical})
	}
	return dirs, nil
}

func (a *App) mcpBrowseShowHidden(ctx context.Context, grant mcpGrant) (bool, error) {
	var show bool
	err := a.db.Reader.QueryRowContext(ctx, "SELECT show_hidden FROM users WHERE id = ?", grant.Actor.UserID).Scan(&show)
	return show, err
}

func (a *App) mcpSearchFiles(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	input, err := mcpBrowseSearchInput(args)
	if err != nil {
		return nil, err
	}
	const tool = "search_files"
	cursor, err := a.mcpOpenCursor(grant, tool, input, mcpBrowseString(args, "cursor"))
	if err != nil {
		return nil, err
	}
	acl, err := a.mcpBrowseSnapshot(ctx, grant, mcpBrowseRead)
	if err != nil {
		return nil, err
	}
	dirs, err := a.mcpBrowseSearchDirs(acl, input)
	if err != nil {
		if cursor.Offset != 0 && isMCPBrowsePathUnavailable(err) {
			return nil, mcpCursorExpired()
		}
		return nil, err
	}
	show, err := a.mcpBrowseShowHidden(ctx, grant)
	if err != nil {
		return nil, err
	}
	rows := make([]mcpBrowseRow, 0)
	refreshCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	for _, dir := range dirs {
		a.refreshSearchDirectory(refreshCtx, dir)
		err := a.searchIndex.Visit(ctx, dir.source, dir.path, input.Query, func(batch []search.Entry) bool {
			rows = a.mcpBrowseSearchBatch(ctx, rows, acl, dir, input, show, batch)
			return ctx.Err() == nil
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			a.log.Printf("MCP search source %q: %v", dir.source, err)
			return nil, mcpErr("UNAVAILABLE", "The Finder index is unavailable.")
		}
	}
	current, fresh, err := a.mcpBrowseCurrent(ctx, grant, mcpBrowseRead)
	if err != nil {
		return nil, err
	}
	freshDirs, err := a.mcpBrowseSearchDirs(fresh, input)
	if err != nil {
		if isMCPBrowsePathUnavailable(err) {
			return nil, mcpBrowseChange(cursor)
		}
		return nil, err
	}
	nowShow, err := a.mcpBrowseShowHidden(ctx, current)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(dirs, freshDirs) || show != nowShow || !mcpBrowseRowsAllowed(fresh, rows) {
		return nil, mcpBrowseChange(cursor)
	}
	return a.mcpBrowseResultPage(current, tool, input, dirs, "", rows, cursor, input.mcpBrowsePage)
}

func (a *App) mcpBrowseSearchBatch(ctx context.Context, rows []mcpBrowseRow, acl *policy.Snapshot, dir searchScope,
	input mcpBrowseSearch, show bool, batch []search.Entry) []mcpBrowseRow {
	for _, entry := range batch {
		if ctx.Err() != nil {
			break
		}
		rights := acl.Rights(dir.source, entry.Path)
		if rights&policy.View == 0 {
			continue
		}
		client, err := acl.ClientPath(dir.source, entry.Path)
		if err != nil || !show && searchHidden(client) {
			continue
		}
		meta, err := a.sources[dir.source].StatRead(searchSourceRelative(entry.Path))
		if err != nil || meta.Identity.Device != entry.Device || meta.Identity.Inode != entry.Inode {
			continue
		}
		row := newMCPBrowseRow(dir.source, client, entry.Path, meta, rights)
		if input.matches(row) {
			rows = append(rows, row)
		}
	}
	return rows
}

func (a *App) mcpIndexStatus(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	acl, err := a.mcpBrowseSnapshot(ctx, grant, mcpBrowseRead)
	if err != nil {
		return nil, err
	}
	names, err := a.mcpBrowseSourceNames(acl, mcpBrowseString(args, "source"))
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(names))
	for _, name := range names {
		state := "ready"
		// An empty term asks the existing index to report its initial scan
		// outcome without selecting any filename candidates.
		if err := a.searchIndex.Visit(ctx, name, "/", "", nil); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			state = "unavailable"
		}
		items = append(items, map[string]any{
			"source": name, "state": state, "last_scan_at": nil, "index_version": nil,
		})
	}
	_, current, err := a.mcpBrowseCurrent(ctx, grant, mcpBrowseRead)
	if err != nil {
		return nil, err
	}
	nowNames, err := a.mcpBrowseSourceNames(current, mcpBrowseString(args, "source"))
	if err != nil {
		return nil, err
	}
	if !slices.Equal(names, nowNames) {
		return nil, mcpBrowseChange(mcpCursorClaims{})
	}
	return map[string]any{"items": items}, nil
}

func (a *App) mcpQuotaUsage(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	acl, err := a.mcpBrowseSnapshot(ctx, grant, mcpBrowseRead)
	if err != nil {
		return nil, err
	}
	requested := mcpBrowseString(args, "source")
	names, err := a.mcpBrowseSourceNames(acl, requested)
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(names))
	measured := make(map[string][]string, len(names))
	for _, name := range names {
		scope, _ := acl.Scope(name)
		used, paths, err := a.mcpMeasureQuota(ctx, acl, scope)
		item := map[string]any{
			"source": name, "path": "/", "kind": "scope", "limit_bytes": nil, "used_bytes": used,
			"reserved_bytes": int64(0), "remaining_bytes": nil, "meter": "index_size", "measurement_status": "ready",
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			item["used_bytes"], item["measurement_status"] = nil, "unavailable"
		} else {
			measured[name] = paths
		}
		items = append(items, item)
	}
	_, fresh, err := a.mcpBrowseCurrent(ctx, grant, mcpBrowseRead)
	if err != nil {
		return nil, err
	}
	current, err := a.mcpBrowseSourceNames(fresh, requested)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(names, current) {
		return nil, mcpBrowseChange(mcpCursorClaims{})
	}
	// Measurements must be made against one set of visibility rules.
	for _, name := range names {
		oldScope, _ := acl.Scope(name)
		newScope, _ := fresh.Scope(name)
		if oldScope != newScope {
			return nil, mcpBrowseChange(mcpCursorClaims{})
		}
		for _, path := range measured[name] {
			if fresh.Rights(name, path)&policy.View == 0 {
				return nil, mcpBrowseChange(mcpCursorClaims{})
			}
		}
	}
	return map[string]any{"items": items}, nil
}

func (a *App) mcpMeasureQuota(ctx context.Context, acl *policy.Snapshot, scope policy.Scope) (int64, []string, error) {
	var total int64
	var paths []string
	src := a.sources[scope.Name]
	// P2 uses this same confined walker to collect the index's regular files.
	// Their byte lengths are read live because P2 indexes names and identities.
	root, err := src.StatRead(searchSourceRelative(scope.Path))
	if err != nil || !root.Mode.IsDir() {
		return 0, nil, errors.New("Finder scope is unavailable")
	}
	err = walkSearchSource(ctx, src, scope.Path, func(entry search.Entry) error {
		if !entry.DirChanged.IsZero() || acl.Rights(scope.Name, entry.Path)&policy.View == 0 {
			return nil
		}
		meta, err := src.StatRead(searchSourceRelative(entry.Path))
		if err != nil || !meta.Mode.IsRegular() || meta.Identity.Device != entry.Device || meta.Identity.Inode != entry.Inode {
			// In a changing directory the measured set is no longer stable.
			return errors.New("Finder scope changed during measurement")
		}
		if meta.Size < 0 || meta.Size > math.MaxInt64-total {
			return errors.New("Finder scope measurement is out of range")
		}
		total += meta.Size
		paths = append(paths, entry.Path)
		return nil
	})
	return total, paths, err
}

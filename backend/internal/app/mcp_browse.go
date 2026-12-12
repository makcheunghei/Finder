package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"path"
	"slices"
	"strings"
	"time"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
)

type mcpBrowseRow struct {
	source, path, name, kind, mime string
	canonical                      string
	meta                           source.Metadata
	rights                         policy.Action
}

func newMCPBrowseRow(name, client, canonical string, meta source.Metadata, rights policy.Action) mcpBrowseRow {
	base := path.Base(client)
	if client == "/" {
		base = name
	}
	row := mcpBrowseRow{source: name, path: client, name: base, canonical: canonical, meta: meta, rights: rights}
	switch {
	case meta.Mode.IsDir():
		row.kind = "directory"
	case meta.Mode.IsRegular():
		row.kind, row.mime = "file", browseMIMEType(base)
	default:
		row.kind = "other"
	}
	return row
}

func (row mcpBrowseRow) result() map[string]any {
	result := map[string]any{
		"source": row.source, "path": row.path, "name": row.name, "type": row.kind,
		"mime": nil, "size": nil, "modified_at": row.meta.Modified.UTC().Format(time.RFC3339Nano),
	}
	if row.kind == "file" {
		result["mime"], result["size"] = row.mime, row.meta.Size
	}
	return result
}

func mcpBrowseString(args map[string]any, name string) string {
	value, _ := args[name].(string)
	return value
}

func mcpBrowseError(err error) error {
	switch {
	case errors.Is(err, policy.ErrInvalidPath):
		return mcpErr("INVALID_ARGUMENT", "Use an absolute path within the Finder source.")
	case errors.Is(err, errForbidden), errors.Is(err, policy.ErrDenied):
		return mcpErr("FORBIDDEN", "Finder does not allow access to this path.")
	case errors.Is(err, errNotFound):
		return mcpErr("NOT_FOUND", "The Finder path does not exist.")
	default:
		return err
	}
}

func (a *App) mcpBrowseSnapshot(ctx context.Context, grant mcpGrant, scope string) (*policy.Snapshot, error) {
	if !grant.Scopes[scope] || scope == mcpBrowseAdmin && !grant.Actor.Admin {
		return nil, mcpErr("FORBIDDEN", "The current grant does not permit this operation.")
	}
	return a.policy.Snapshot(ctx, grant.Actor)
}

func (a *App) mcpBrowseCurrent(ctx context.Context, original mcpGrant, scope string) (mcpGrant, *policy.Snapshot, error) {
	current, err := a.mcpCurrent(ctx, original.ID)
	if err != nil {
		return mcpGrant{}, nil, err
	}
	if original.Actor.UserID != current.Actor.UserID || !original.Scopes[scope] {
		return mcpGrant{}, nil, mcpErr("FORBIDDEN", "The Finder grant has changed.")
	}
	acl, err := a.mcpBrowseSnapshot(ctx, current, scope)
	return current, acl, err
}

func (a *App) mcpBrowseTarget(acl *policy.Snapshot, name, client string) (*readTarget, error) {
	if name == "" || !strings.HasPrefix(client, "/") {
		return nil, mcpErr("INVALID_ARGUMENT", "A source and absolute path are required.")
	}
	canonical, err := acl.Resolve(name, client, policy.View)
	if err != nil {
		return nil, mcpBrowseError(err)
	}
	target, err := a.resolveCanonicalRead(acl, name, canonical, policy.View)
	return target, mcpBrowseError(err)
}

func (a *App) mcpBrowseSourceNames(acl *policy.Snapshot, requested string) ([]string, error) {
	names := make([]string, 0, len(a.sourceNames))
	if requested != "" {
		if _, ok := acl.Scope(requested); !ok {
			return nil, mcpBrowseError(policy.ErrDenied)
		}
		return append(names, requested), nil
	}
	for _, name := range a.sourceNames {
		if _, ok := acl.Scope(name); ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

func (a *App) mcpListSources(ctx context.Context, grant mcpGrant, _ map[string]any) (map[string]any, error) {
	_, acl, err := a.mcpBrowseCurrent(ctx, grant, mcpBrowseRead)
	if err != nil {
		return nil, err
	}
	names, err := a.mcpBrowseSourceNames(acl, "")
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(names))
	for _, name := range names {
		scope, _ := acl.Scope(name)
		src := a.sources[name]
		meta, err := src.StatRead(searchSourceRelative(scope.Path))
		items = append(items, map[string]any{
			"source": name, "available": err == nil && meta.Mode.IsDir(), "read_only": src.ReadOnly,
		})
	}
	return map[string]any{"items": items}, nil
}

type mcpBrowsePage struct {
	Sort  string
	Limit int
}

func mcpBrowsePageOptions(args map[string]any) (mcpBrowsePage, error) {
	limit, err := mcpBrowseInt(args, "limit", 100)
	if err != nil {
		return mcpBrowsePage{}, err
	}
	if limit < 1 || limit > 500 {
		return mcpBrowsePage{}, mcpErr("INVALID_ARGUMENT", "limit must be between 1 and 500.")
	}
	sortBy := mcpBrowseString(args, "sort")
	if sortBy == "" {
		sortBy = "name"
	}
	switch strings.TrimSuffix(sortBy, "_desc") {
	case "name", "size", "modified", "path":
	default:
		return mcpBrowsePage{}, mcpErr("INVALID_ARGUMENT", "Unknown Finder sort order.")
	}
	return mcpBrowsePage{Sort: sortBy, Limit: int(limit)}, nil
}

func (a *App) mcpListDirectory(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	options, err := mcpBrowsePageOptions(args)
	if err != nil {
		return nil, err
	}
	const tool = "list_directory"
	filter := struct {
		mcpBrowsePage
		Source, Path string
	}{options, mcpBrowseString(args, "source"), mcpBrowseString(args, "path")}
	cursor, err := a.mcpOpenCursor(grant, tool, filter, mcpBrowseString(args, "cursor"))
	if err != nil {
		return nil, err
	}
	acl, err := a.mcpBrowseSnapshot(ctx, grant, mcpBrowseRead)
	if err != nil {
		return nil, err
	}
	target, err := a.mcpBrowseTarget(acl, filter.Source, filter.Path)
	if err != nil {
		if cursor.Offset != 0 && isMCPBrowsePathUnavailable(err) {
			return nil, mcpCursorExpired()
		}
		return nil, err
	}
	defer target.File.Close()
	if !target.Metadata.Mode.IsDir() {
		if cursor.Offset != 0 {
			return nil, mcpCursorExpired()
		}
		return nil, mcpErr("INVALID_ARGUMENT", "The Finder path must be a directory.")
	}
	dir, err := source.OpenDirectory(target.File)
	if err != nil {
		return nil, mcpBrowseError(browseFileError(err))
	}
	rows, err := mcpBrowseReadDir(ctx, target, dir)
	if err != nil {
		return nil, err
	}
	meta, err := source.ReadMetadata(target.File)
	if err != nil {
		return nil, mcpBrowseError(browseFileError(err))
	}
	visible, err := target.Source.StatRead(searchSourceRelative(target.Path))
	if err != nil || previewGeneration(target.Metadata) != previewGeneration(meta) ||
		previewGeneration(meta) != previewGeneration(visible) {
		if cursor.Offset != 0 {
			return nil, mcpCursorExpired()
		}
		return nil, mcpErr("CONFLICT", "The directory changed while it was being listed.")
	}
	current, fresh, err := a.mcpBrowseCurrent(ctx, grant, mcpBrowseRead)
	if err != nil {
		return nil, err
	}
	directory := searchScope{source: target.Source.Name, path: target.Path}
	if !mcpBrowseSamePath(fresh, directory, target.ClientPath) || !mcpBrowseRowsAllowed(fresh, rows) {
		return nil, mcpBrowseChange(cursor)
	}
	return a.mcpBrowseResultPage(current, tool, filter, []searchScope{directory}, previewGeneration(meta), rows, cursor, options)
}

func mcpBrowseReadDir(ctx context.Context, target *readTarget, dir *source.Directory) ([]mcpBrowseRow, error) {
	rows := make([]mcpBrowseRow, 0)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, err := dir.ReadDir(256)
		if err != nil && err != io.EOF {
			return nil, mcpBrowseError(browseFileError(err))
		}
		for _, entry := range entries {
			canonical := strings.TrimSuffix(target.Path, "/") + "/" + entry.Name()
			rights := target.ACL.Rights(target.Source.Name, canonical)
			if rights&policy.View == 0 {
				continue
			}
			meta, statErr := dir.Stat(entry.Name())
			if statErr != nil {
				boundary := browseFileError(statErr)
				if boundary == errForbidden || boundary == errNotFound {
					continue
				}
				return nil, statErr
			}
			client := strings.TrimSuffix(target.ClientPath, "/") + "/" + entry.Name()
			rows = append(rows, newMCPBrowseRow(target.Source.Name, client, canonical, meta, rights))
		}
		if err == io.EOF {
			return rows, nil
		}
	}
}

func mcpBrowseSamePath(acl *policy.Snapshot, location searchScope, client string) bool {
	canonical, err := acl.Resolve(location.source, client, policy.View)
	return err == nil && canonical == location.path
}

func mcpBrowseRowsAllowed(acl *policy.Snapshot, rows []mcpBrowseRow) bool {
	for _, row := range rows {
		if acl.Rights(row.source, row.canonical) != row.rights ||
			!mcpBrowseSamePath(acl, searchScope{source: row.source, path: row.canonical}, row.path) {
			return false
		}
	}
	return true
}

func mcpBrowseChange(cursor mcpCursorClaims) error {
	if cursor.Offset != 0 {
		return mcpCursorExpired()
	}
	return mcpErr("CONFLICT", "Finder visibility changed. Retry from the first page.")
}

func isMCPBrowsePathUnavailable(err error) bool {
	var toolError *mcpToolError
	return errors.As(err, &toolError) && (toolError.code == "FORBIDDEN" || toolError.code == "NOT_FOUND")
}

func (a *App) mcpBrowseResultPage(grant mcpGrant, tool string, filter any, dirs []searchScope, directoryRevision string, rows []mcpBrowseRow, cursor mcpCursorClaims, options mcpBrowsePage) (map[string]any, error) {
	mcpBrowseSort(rows, options.Sort)
	revision := mcpBrowseRevision(dirs, directoryRevision, rows)
	if cursor.Offset != 0 && (cursor.Revision != revision || cursor.Offset >= len(rows)) {
		return nil, mcpCursorExpired()
	}
	end := min(cursor.Offset+options.Limit, len(rows))
	items := make([]map[string]any, 0, end-cursor.Offset)
	for _, row := range rows[cursor.Offset:end] {
		items = append(items, row.result())
	}
	result := map[string]any{"items": items, "truncated": end < len(rows), "next_cursor": nil}
	if end < len(rows) {
		next, err := a.mcpEncodeCursor(grant, tool, filter, revision, end)
		if err != nil {
			return nil, err
		}
		result["next_cursor"] = next
	}
	return result, nil
}

func mcpBrowseSort(rows []mcpBrowseRow, order string) {
	key, desc := strings.CutSuffix(order, "_desc")
	slices.SortFunc(rows, func(a, b mcpBrowseRow) int {
		var primary int
		switch key {
		case "name":
			primary = strings.Compare(strings.ToLower(a.name), strings.ToLower(b.name))
		case "size":
			primary = cmp.Compare(mcpBrowseSize(a), mcpBrowseSize(b))
		case "modified":
			primary = a.meta.Modified.Compare(b.meta.Modified)
		case "path":
			primary = strings.Compare(a.path, b.path)
		}
		if desc {
			primary = -primary
		}
		return cmp.Or(primary, strings.Compare(a.source, b.source), strings.Compare(a.path, b.path))
	})
}

func mcpBrowseSize(row mcpBrowseRow) int64 {
	if row.kind != "file" {
		return -1
	}
	return row.meta.Size
}

func mcpBrowseRevision(dirs []searchScope, directoryRevision string, rows []mcpBrowseRow) string {
	sum := sha256.New()
	write := json.NewEncoder(sum)
	_ = write.Encode(directoryRevision)
	for _, dir := range dirs {
		_ = write.Encode([2]string{dir.source, dir.path})
	}
	for _, row := range rows {
		_ = write.Encode([4]string{row.source, row.path, row.canonical, previewGeneration(row.meta)})
		_ = write.Encode(row.rights)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func (a *App) mcpGetItemInfo(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	name, client := mcpBrowseString(args, "source"), mcpBrowseString(args, "path")
	acl, err := a.mcpBrowseSnapshot(ctx, grant, mcpBrowseRead)
	if err != nil {
		return nil, err
	}
	target, err := a.mcpBrowseTarget(acl, name, client)
	if err != nil {
		return nil, err
	}
	defer target.File.Close()
	rights := acl.Rights(name, target.Path)
	row := newMCPBrowseRow(name, client, target.Path, target.Metadata, rights)
	result := row.result()
	result["media"], result["version"], result["hash"] = nil, nil, nil
	if row.kind == "file" {
		result["version"] = a.mcpFileVersion(name, target.Path, row.meta)
		switch row.mime {
		case "image/jpeg", "image/png", "image/gif":
			result["media"] = map[string]any{"has_preview": true}
		}
		if want, _ := args["include_hash"].(bool); want {
			sum := sha256.New()
			if err := mcpBrowseHash(ctx, target.File, sum); err != nil {
				return nil, err
			}
			result["hash"] = hex.EncodeToString(sum.Sum(nil))
		}
	}
	visible, err := target.Source.StatRead(searchSourceRelative(target.Path))
	if err != nil || previewGeneration(target.Metadata) != previewGeneration(visible) {
		return nil, mcpErr("CONFLICT", "The Finder item changed while it was being read.")
	}
	current, fresh, err := a.mcpBrowseCurrent(ctx, grant, mcpBrowseRead)
	if err != nil {
		return nil, err
	}
	if !mcpBrowseSamePath(fresh, searchScope{source: name, path: target.Path}, client) {
		return nil, mcpBrowseError(policy.ErrDenied)
	}
	rights = fresh.Rights(name, target.Path)
	canShare := false
	if current.Scopes["finder:share"] && grant.Scopes["finder:share"] {
		if _, err := checkedShareOwner(ctx, a.db.Reader, current.Actor.UserID); err == nil {
			canShare = true
		} else if !errors.Is(err, errForbidden) {
			return nil, err
		}
	}
	allows := func(scope string, action policy.Action) bool {
		return grant.Scopes[scope] && current.Scopes[scope] && rights&action == action
	}
	result["effective_permissions"] = map[string]any{
		"read": true, "create": allows("finder:create", policy.Create),
		"modify": allows("finder:modify", policy.Modify), "delete": allows("finder:delete", policy.Delete),
		"share": canShare, "download": allows("finder:download", policy.Download),
		"purge": allows("finder:purge", policy.Delete),
		"admin": current.Actor.Admin && grant.Actor.Admin && current.Scopes[mcpBrowseAdmin] && grant.Scopes[mcpBrowseAdmin],
	}
	return result, nil
}

func mcpBrowseHash(ctx context.Context, src io.Reader, dst io.Writer) error {
	buffer := make([]byte, 128*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := src.Read(buffer)
		if n > 0 {
			if _, err := dst.Write(buffer[:n]); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

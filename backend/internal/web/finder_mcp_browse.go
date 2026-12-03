package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

type finderBrowseArgs struct {
	Source      string `json:"source"`
	Path        string `json:"path"`
	Sort        string `json:"sort"`
	Limit       int    `json:"limit"`
	Cursor      string `json:"cursor"`
	IncludeHash *bool  `json:"include_hash"`
	RequestID   string `json:"request_id"`
}

type finderBrowseItem struct {
	Source   string    `json:"source"`
	Path     string    `json:"path"`
	Name     string    `json:"name"`
	Type     string    `json:"type"`
	MIME     *string   `json:"mime"`
	Size     *int64    `json:"size"`
	Modified time.Time `json:"modified_at"`
}

func finderBrowseResult(fields map[string]any) (MCPToolResult, *MCPError) {
	return MCPToolResult{StructuredContent: fields}, nil
}

func finderBrowseError(err error) *MCPError {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return &MCPError{Code: "LIMIT_EXCEEDED", Message: "The browse operation exceeded its time limit.", NextAction: "narrow_query"}
	case errors.Is(err, indexing.ErrFinderIndexDisabled):
		return &MCPError{Code: "UNSUPPORTED", Message: "Indexing is disabled for this source.", NextAction: "check_source"}
	case errors.Is(err, state.ErrFinderOffline):
		return &MCPError{Code: "SOURCE_OFFLINE", Message: "Finder source is unavailable.", Retryable: true, NextAction: "check_source"}
	case errors.Is(err, fs.ErrNotExist):
		return &MCPError{Code: "NOT_FOUND", Message: "Finder item was not found.", NextAction: "check_path"}
	case errors.Is(err, state.ErrFinderPath), errors.Is(err, syscall.ENOTDIR):
		return &MCPError{Code: "PATH_INVALID", Message: "Finder path is invalid for this operation.", NextAction: "check_path"}
	case errors.Is(err, state.ErrFinderRequest), errors.Is(err, state.ErrFinderConflict):
		return &MCPError{Code: "CONFLICT", Message: "The Finder job request conflicts with an existing request.", NextAction: "check_status"}
	case errors.Is(err, fs.ErrPermission), errors.Is(err, state.ErrFinderPermission):
		return mcpPermissionDenied()
	default:
		return mcpInternalError()
	}
}

func finderBrowseSourceNames(p *MCPPrincipal) []string {
	names := make([]string, 0)
	for source := range settings.Config.Server.NameToSource {
		if p.CanSeeSource(source) {
			names = append(names, source)
		}
	}
	slices.Sort(names)
	return names
}

func finderBrowseListSources(_ context.Context, p *MCPPrincipal, _ json.RawMessage) (MCPToolResult, *MCPError) {
	items := make([]map[string]any, 0)
	for _, source := range finderBrowseSourceNames(p) {
		config := settings.Config.Server.NameToSource[source]
		status := indexing.UNAVAILABLE
		if idx := indexing.GetIndex(source); idx != nil {
			status = idx.GetStatus()
		}
		items = append(items, map[string]any{
			"source": source, "available": status != indexing.UNAVAILABLE, "read_only": config.Config.ReadOnly,
		})
	}
	return finderBrowseResult(map[string]any{"items": items})
}

func finderBrowseSourceRoot(idx *indexing.Index) (string, error) {
	absolute, err := filepath.Abs(idx.Path)
	if err != nil {
		return "", state.ErrFinderOffline
	}
	source, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", state.ErrFinderOffline
	}
	return source, nil
}

func finderBrowseRealIndexPath(idx *indexing.Index, real string) (string, error) {
	source, err := finderBrowseSourceRoot(idx)
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(source, real)
	if err != nil || !filepath.IsLocal(relative) {
		return "", fs.ErrPermission
	}
	return path.Clean("/" + filepath.ToSlash(relative)), nil
}

func finderBrowseOpenDirectory(idx *indexing.Index, real string) (*os.Root, error) {
	source, err := finderBrowseSourceRoot(idx)
	if err != nil {
		return nil, err
	}
	relative, err := filepath.Rel(source, real)
	if err != nil || !filepath.IsLocal(relative) {
		return nil, fs.ErrPermission
	}
	sourceRoot, err := os.OpenRoot(source)
	if err != nil {
		return nil, err
	}
	defer sourceRoot.Close()
	return sourceRoot.OpenRoot(relative)
}

func finderBrowseHidden(p *MCPPrincipal, idx *indexing.Index, indexPath string, info fs.FileInfo) bool {
	hidden := indexing.IsHidden(utils.JoinUnderSourceRoot(idx.Path, indexPath))
	return strings.HasPrefix(info.Name(), finderMCPFileStagePrefix) || !idx.IsViewable(info.IsDir(), indexPath, info.Mode()&fs.ModeSymlink != 0, hidden) ||
		(!p.User.ShowHidden && hidden) ||
		(!info.IsDir() && utils.HideFileByExt(info.Name(), p.User.HideFileExt))
}

func finderBrowseItemInfo(p *MCPPrincipal, idx *indexing.Index, source, logical, real string, info fs.FileInfo) finderBrowseItem {
	row := finderBrowseItem{Source: source, Path: logical, Name: path.Base(logical), Modified: info.ModTime().UTC()}
	switch {
	case info.IsDir():
		row.Type = "directory"
		physical, err := finderBrowseRealIndexPath(idx, real)
		if err == nil && p.RequireSubtree(MCPScopeRead, source, logical) == nil {
			if size, known := idx.GetFolderSizeForIndexPath(physical); known {
				value := int64(size)
				row.Size = &value
			}
		}
	case info.Mode().IsRegular():
		size, mime := info.Size(), indexing.FinderMIME(info.Name(), nil)
		row.Type, row.MIME, row.Size = "file", &mime, &size
	default:
		row.Type = "other"
	}
	return row
}

func finderBrowseListDirectory(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	var args finderBrowseArgs
	if json.Unmarshal(raw, &args) != nil {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	if !finderBrowseNormalizePage(&args.Sort, &args.Limit) {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	idx, real, failure := p.mcpAuthorizedPath(MCPScopeRead, args.Source, args.Path)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	root, err := finderBrowseOpenDirectory(idx, real)
	if err != nil {
		return MCPToolResult{}, finderBrowseError(err)
	}
	defer root.Close()
	aclBefore, err := state.FinderMCPACLRevision(p.User)
	if err != nil {
		return MCPToolResult{}, finderBrowseError(err)
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return MCPToolResult{}, finderBrowseError(err)
	}
	items := make([]finderBrowseItem, 0, len(entries))
	bound, _ := p.User.GetScopeForSourceName(args.Source)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return MCPToolResult{}, finderBrowseError(err)
		}
		logical := path.Join(args.Path, entry.Name())
		_, childReal, denied := p.mcpAuthorizedPath(MCPScopeRead, args.Source, logical)
		if denied != nil {
			continue
		}
		info, err := root.Stat(entry.Name())
		if err != nil {
			continue
		}
		indexPath := utils.JoinScopedIndexPath(bound, logical)
		if finderBrowseHidden(p, idx, indexPath, info) {
			continue
		}
		items = append(items, finderBrowseItemInfo(p, idx, args.Source, logical, childReal, info))
	}
	aclAfter, err := state.FinderMCPACLRevision(p.User)
	if err != nil {
		return MCPToolResult{}, finderBrowseError(err)
	}
	if !bytes.Equal(aclBefore, aclAfter) {
		return MCPToolResult{}, finderBrowseCursorExpired()
	}
	sort.Slice(items, func(i, j int) bool { return finderBrowseLess(items[i], items[j], args.Sort) })
	cursor := args.Cursor
	args.Cursor = ""
	snapshot := finderBrowseFingerprint(items)
	offset, failure := p.DecodeCursor("list_directory", args, snapshot, cursor)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	if offset < 0 || offset > len(items) {
		return MCPToolResult{}, finderBrowseCursorExpired()
	}
	end := offset + args.Limit
	if end > len(items) {
		end = len(items)
	}
	return finderBrowsePage(p, "list_directory", args, snapshot, end, end < len(items), items[offset:end])
}

func finderBrowseGetItem(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	var args finderBrowseArgs
	if json.Unmarshal(raw, &args) != nil {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	idx, real, failure := p.mcpAuthorizedPath(MCPScopeRead, args.Source, args.Path)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	info, err := os.Stat(real)
	if err != nil {
		return MCPToolResult{}, finderBrowseError(err)
	}

	var version any
	var hash *string
	var media map[string]any
	var mime *string
	if info.Mode().IsRegular() {
		file, failure := finderMCPOpenFile(p, MCPScopeRead, args.Source, args.Path)
		if failure != nil {
			return MCPToolResult{}, failure
		}
		defer file.Close()
		fileVersion, fileHash, err := finderMCPFileVersion(ctx, file, args.IncludeHash)
		if err != nil {
			return MCPToolResult{}, finderMCPFileError(err)
		}
		info, err = file.Stat()
		if err != nil {
			return MCPToolResult{}, finderMCPFileError(err)
		}
		version, hash = fileVersion, fileHash
		value := indexing.FinderMIME(path.Base(args.Path), file)
		mime = &value
		media = finderBrowseMedia(file, value)
		noHash := false
		after, _, err := finderMCPFileVersion(ctx, file, &noHash)
		if err != nil {
			return MCPToolResult{}, finderMCPFileError(err)
		}
		if after != fileVersion {
			return MCPToolResult{}, finderMCPFileError(errMCPFileChanged)
		}
	}
	row := finderBrowseItemInfo(p, idx, args.Source, args.Path, real, info)
	if mime != nil {
		row.MIME = mime
	}
	permissions := make(map[string]bool)
	for _, scope := range []MCPScope{MCPScopeRead, MCPScopeCreate, MCPScopeModify, MCPScopeDelete, MCPScopeShare, MCPScopeDownload, MCPScopePurge, MCPScopeAdmin} {
		permissions[strings.TrimPrefix(string(scope), "finder:")] = p.RequirePath(scope, args.Source, args.Path) == nil
	}
	return finderBrowseResult(map[string]any{
		"source": row.Source, "path": row.Path, "name": row.Name, "type": row.Type, "mime": row.MIME,
		"size": row.Size, "modified_at": row.Modified, "media": media, "version": version, "hash": hash,
		"effective_permissions": permissions,
	})
}

func finderBrowseMedia(file *os.File, mime string) map[string]any {
	kind, _, _ := strings.Cut(mime, "/")
	switch kind {
	case "audio", "video":
		return map[string]any{"kind": kind}
	case "image":
		result := map[string]any{"kind": kind}
		config, format, err := image.DecodeConfig(io.NewSectionReader(file, 0, 1<<20))
		if err == nil {
			result["width"], result["height"], result["format"] = config.Width, config.Height, format
		}
		return result
	default:
		return nil
	}
}

func finderBrowseNormalizePage(sortBy *string, limit *int) bool {
	if *sortBy == "" {
		*sortBy = "name"
	}
	if *limit == 0 {
		*limit = 100
	}
	return slices.Contains(finderBrowseSorts, *sortBy) && *limit > 0 && *limit <= 500
}

func finderBrowseLess(a, b finderBrowseItem, sortBy string) bool {
	field := strings.TrimSuffix(sortBy, "_desc")
	order := 0
	switch field {
	case "name":
		// Match SQLite's NOCASE ordering.
		order = strings.Compare(finderBrowseASCIILower(a.Name), finderBrowseASCIILower(b.Name))
	case "path":
		order = strings.Compare(a.Path, b.Path)
	case "size":
		switch {
		case a.Size == nil && b.Size != nil:
			order = -1
		case a.Size != nil && b.Size == nil:
			order = 1
		case a.Size != nil && b.Size != nil:
			if *a.Size < *b.Size {
				order = -1
			}
			if *a.Size > *b.Size {
				order = 1
			}
		}
	case "modified":
		order = a.Modified.Compare(b.Modified)
	}
	if order == 0 {
		return a.Path < b.Path
	}
	if strings.HasSuffix(sortBy, "_desc") {
		return order > 0
	}
	return order < 0
}

func finderBrowseASCIILower(value string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, value)
}

func finderBrowseFingerprint(value any) string {
	data, _ := json.Marshal(value)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func finderBrowsePage(p *MCPPrincipal, tool string, query any, snapshot string, end int, more bool, items any) (MCPToolResult, *MCPError) {
	var next *string
	if more {
		var failure *MCPError
		next, failure = p.EncodeCursor(tool, query, snapshot, end)
		if failure != nil {
			return MCPToolResult{}, failure
		}
	}
	return finderBrowseResult(map[string]any{"items": items, "truncated": more, "next_cursor": next})
}

func finderBrowseCursorExpired() *MCPError {
	return &MCPError{Code: "CURSOR_EXPIRED", Message: "The Finder result snapshot changed.", NextAction: "start_first_page"}
}

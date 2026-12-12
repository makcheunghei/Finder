package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
)

var errWorkspaceIdentity = errors.New("file identity cannot be verified")

type workspaceMark struct {
	Source   string   `json:"source"`
	Path     string   `json:"path"`
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Size     int64    `json:"size"`
	Modified string   `json:"modified"`
	Favorite bool     `json:"favorite"`
	Tags     []string `json:"tags"`
	Opened   int64    `json:"opened"`
	Alias    string   `json:"alias,omitempty"`
}

type workspaceMarkRow struct {
	workspaceMark
	canonical  string
	inode      string
	generation string
	rawTags    string
}

// Keep both components when the platform provides them. BirthTime and
// generation describe an inode incarnation; the device number may drift.
func workspaceGeneration(id source.Identity) string {
	if !id.Known() {
		return ""
	}
	return fmt.Sprintf("%d:%d:%d", id.BirthTime.Unix(), id.BirthTime.Nanosecond(), id.Generation)
}

func (row *workspaceMarkRow) describe(canonical, clientPath string, meta source.Metadata) error {
	row.Path = clientPath
	row.Name = path.Base(canonical)
	if canonical == "/" {
		row.Name = row.Source
	}
	row.Size = meta.Size
	row.Modified = meta.Modified.Format(time.RFC3339Nano)
	if meta.Mode.IsDir() {
		row.Type = "directory"
		row.Size = 0
	} else {
		row.Type = browseMIMEType(row.Name)
	}
	if err := json.Unmarshal([]byte(row.rawTags), &row.Tags); err != nil {
		return fmt.Errorf("library tags: %w", err)
	}
	return nil
}

func (a *App) workspaceLibrary(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	marks, err := a.listWorkspaceLibrary(r.Context(), s.User.Principal)
	if err != nil {
		a.failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, marks)
}

func (a *App) listWorkspaceLibrary(ctx context.Context, who policy.Principal) ([]workspaceMark, error) {
	acl, err := a.policy.Snapshot(ctx, who)
	if err != nil {
		return nil, err
	}
	rows, err := a.db.Reader.QueryContext(ctx, `SELECT source_name, path, inode, generation, opened, favorite, tags, alias
		FROM finder_library WHERE user_id = ? AND (opened <> 0 OR favorite = 1 OR json_array_length(tags) <> 0 OR alias <> '')
		ORDER BY opened DESC, source_name, path, inode, generation`, who.UserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stored := make([]workspaceMarkRow, 0)
	for rows.Next() {
		var mark workspaceMarkRow
		if err := rows.Scan(&mark.Source, &mark.canonical, &mark.inode, &mark.generation, &mark.Opened, &mark.Favorite, &mark.rawTags, &mark.Alias); err != nil {
			return nil, err
		}
		if _, ok := acl.Scope(mark.Source); ok {
			stored = append(stored, mark)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	marks := make([]workspaceMark, 0, len(stored))
	for i := range stored {
		found, err := a.locateWorkspaceMark(ctx, acl, &stored[i])
		if err != nil {
			return nil, err
		}
		if found {
			marks = append(marks, stored[i].workspaceMark)
		}
	}
	return marks, nil
}

func (a *App) locateWorkspaceMark(ctx context.Context, acl *policy.Snapshot, row *workspaceMarkRow) (bool, error) {
	inode, err := strconv.ParseUint(row.inode, 10, 64)
	if err != nil || inode == 0 {
		return false, errors.New("invalid stored library inode")
	}
	match := func(candidate string) (source.Metadata, string, bool) {
		clientPath, err := workspaceClientPath(acl, row.Source, candidate)
		if err != nil {
			return source.Metadata{}, "", false
		}
		meta, err := a.workspaceStat(row.Source, candidate)
		ok := err == nil && meta.Identity.Inode == inode && workspaceGeneration(meta.Identity) == row.generation
		return meta, clientPath, ok
	}
	if meta, clientPath, ok := match(row.canonical); ok {
		return true, row.describe(row.canonical, clientPath, meta)
	}
	candidates, err := a.workspaceInodeCandidates(ctx, row.Source, 0, inode)
	if err != nil {
		return false, err
	}
	var location, clientPath string
	var meta source.Metadata
	for _, candidate := range candidates {
		if candidate == row.canonical || candidate == location {
			continue
		}
		info, projected, ok := match(candidate)
		if !ok {
			continue
		}
		if location != "" {
			return false, nil
		}
		location, clientPath, meta = candidate, projected, info
	}
	if location == "" {
		return false, nil
	}
	return true, row.describe(location, clientPath, meta)
}

func (a *App) workspaceStat(name, canonical string) (source.Metadata, error) {
	relative := strings.TrimPrefix(canonical, "/")
	if relative == "" {
		relative = "."
	}
	src := a.sources[name]
	if src == nil {
		return source.Metadata{}, errNotFound
	}
	meta, err := src.StatRead(relative)
	switch {
	case err == nil:
		return meta, nil
	case errors.Is(err, fs.ErrNotExist):
		return source.Metadata{}, errNotFound
	default:
		return source.Metadata{}, errForbidden
	}
}

func (a *App) workspaceOpened(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	var name, clientPath, field, tag string
	enabled := true
	if !readAdminObject(w, r, map[string]any{
		"source": &name, "path": &clientPath, "field": &field, "tag": &tag, "enabled": &enabled,
	}) {
		return
	}
	if canonical, err := policy.CanonicalPath(clientPath); err != nil || canonical != clientPath ||
		name == "" || field != "opened" || tag != "" {
		fail(w, http.StatusBadRequest, "invalid opened field or file path")
		return
	}
	ctx := r.Context()
	mark := workspaceMarkRow{workspaceMark: workspaceMark{Source: name}, rawTags: "[]"}
	err := store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		if err := a.guardSession(ctx, tx, s); err != nil {
			return err
		}
		acl, err := a.policy.Snapshot(ctx, s.User.Principal)
		if err != nil {
			return err
		}
		canonical, err := acl.Resolve(name, clientPath, policy.View)
		if err != nil {
			return errForbidden
		}
		meta, err := a.workspaceStat(name, canonical)
		if err != nil {
			return err
		}
		mark.generation = workspaceGeneration(meta.Identity)
		if mark.generation == "" {
			return errWorkspaceIdentity
		}
		mark.inode, mark.canonical = strconv.FormatUint(meta.Identity.Inode, 10), canonical
		if err := a.setWorkspaceOpened(ctx, tx, s.User.UserID, enabled, &mark); err != nil {
			return err
		}
		return mark.describe(canonical, clientPath, meta)
	})
	if errors.Is(err, errWorkspaceIdentity) {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		a.failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mark.workspaceMark)
}

func (a *App) setWorkspaceOpened(ctx context.Context, tx *sql.Tx, owner string, enabled bool, row *workspaceMarkRow) error {
	var result *sql.Row
	if enabled {
		result = tx.QueryRowContext(ctx, `INSERT INTO finder_library (user_id, source_name, inode, generation, path, opened)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (user_id, source_name, inode, generation) DO UPDATE SET path = excluded.path, opened = excluded.opened
			RETURNING opened, favorite, tags, alias`, owner, row.Source, row.inode, row.generation, row.canonical, a.clock().Unix())
	} else {
		result = tx.QueryRowContext(ctx, `UPDATE finder_library SET path = ?, opened = 0
			WHERE user_id = ? AND source_name = ? AND inode = ? AND generation = ?
			RETURNING opened, favorite, tags, alias`, row.canonical, owner, row.Source, row.inode, row.generation)
	}
	err := result.Scan(&row.Opened, &row.Favorite, &row.rawTags, &row.Alias)
	if !enabled && errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

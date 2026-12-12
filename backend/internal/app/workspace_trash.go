package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"finder.local/backend/internal/policy"
)

const workspaceTrashPageSize = 100

type workspaceTrashItem struct {
	ID           string    `json:"trashId"`
	Source       string    `json:"source"`
	OriginalPath string    `json:"originalPath"`
	DeletedAt    time.Time `json:"deletedAt"`
	Size         int64     `json:"size"`
	IsDir        bool      `json:"isDir"`
}

type workspaceTrashPage struct {
	Items      []workspaceTrashItem `json:"items"`
	NextCursor string               `json:"nextCursor"`
}

type workspaceTrashCursor struct {
	Nanoseconds int64  `json:"t"`
	ID          string `json:"id"`
}

func (a *App) workspaceTrashMAC(owner, source, payload string) []byte {
	m := hmac.New(sha256.New, a.key)
	m.Write([]byte("finder/trash-cursor/v1\x00" + owner + "\x00" + source + "\x00" + payload))
	return m.Sum(nil)
}

func (a *App) workspaceTrashResume(owner, source, value string) (workspaceTrashCursor, error) {
	var cursor workspaceTrashCursor
	if value == "" {
		return cursor, nil
	}
	payload, signature, ok := strings.Cut(value, ".")
	if !ok || len(value) > 1024 {
		return cursor, errors.New("invalid trash cursor")
	}
	b, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil || !hmac.Equal(b, a.workspaceTrashMAC(owner, source, payload)) {
		return cursor, errors.New("invalid trash cursor")
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.ID == "" {
		return cursor, errors.New("invalid trash cursor")
	}
	return cursor, nil
}

func (a *App) workspaceTrash(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	source := q.Get("source")
	cursor, err := a.workspaceTrashResume(s.User.UserID, source, q.Get("cursor"))
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	page, err := a.listWorkspaceTrash(r.Context(), s.User.Principal, source, cursor)
	if err != nil {
		a.failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (a *App) listWorkspaceTrash(ctx context.Context, who policy.Principal, source string, cursor workspaceTrashCursor) (workspaceTrashPage, error) {
	page := workspaceTrashPage{Items: make([]workspaceTrashItem, 0, workspaceTrashPageSize)}
	acl, err := a.policy.Snapshot(ctx, who)
	if err != nil {
		return page, err
	}
	query := `SELECT id,source_name,original_path,deleted_ns,size,is_dir FROM finder_trash
		WHERE user_id = ? AND state = 'trashed'`
	args := []any{who.UserID}
	if source != "" {
		if _, ok := acl.Scope(source); !ok {
			return page, errNotFound
		}
		query += ` AND source_name = ?`
		args = append(args, source)
	}
	if cursor.ID != "" {
		query += ` AND (deleted_ns, id) < (?, ?)`
		args = append(args, cursor.Nanoseconds, cursor.ID)
	}
	rows, err := a.db.Reader.QueryContext(ctx, query+` ORDER BY deleted_ns DESC, id DESC`, args...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	var last workspaceTrashCursor
	for rows.Next() {
		var item workspaceTrashItem
		var ns int64
		if err := rows.Scan(&item.ID, &item.Source, &item.OriginalPath, &ns, &item.Size, &item.IsDir); err != nil {
			return page, err
		}
		path, err := workspaceClientPath(acl, item.Source, item.OriginalPath)
		if err != nil {
			continue
		}
		if len(page.Items) == workspaceTrashPageSize {
			raw, err := json.Marshal(last)
			if err != nil {
				return page, err
			}
			p := base64.RawURLEncoding.EncodeToString(raw)
			page.NextCursor = p + "." + base64.RawURLEncoding.EncodeToString(a.workspaceTrashMAC(who.UserID, source, p))
			break
		}
		item.OriginalPath = path
		item.DeletedAt = time.Unix(0, ns).UTC()
		page.Items = append(page.Items, item)
		last = workspaceTrashCursor{ns, item.ID}
	}
	return page, rows.Err()
}

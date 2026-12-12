package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"math"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/store"
	"finder.local/backend/internal/trash"
)

const mcpPurgeRoute = "/api/finder/mcp/purge-confirmation/{id}"
const mcpPurgeLifetime = 5 * time.Minute

var errMCPPurgeConfirmation = mcpErr("CONFIRMATION_REQUIRED", "Review the exact Trash items in Finder before submitting a purge")

type mcpPurgeConfirmation struct {
	id, owner, grant, raw string
	expires               int64
	approved, consumed    bool
}

type mcpPurgeRow struct {
	ID, Source, Path string
	Size             int64
}

func (a *App) mountMCPPurge(base *http.ServeMux) {
	if !a.cfg.MCP.Enabled {
		return
	}
	base.HandleFunc("GET "+mcpPurgeRoute, a.mcpPurgePage)
	base.HandleFunc("POST "+mcpPurgeRoute, a.mcpPurgePage)
}

func mcpPurgeIDs(items []jobs.Item) ([]string, error) {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		id := item.TrashID
		if !mcpTrashIDPattern.MatchString(id) {
			return nil, errJobInput
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if len(ids) != len(slices.Compact(slices.Clone(ids))) {
		return nil, errJobInput
	}
	return ids, nil
}

func (a *App) mcpPurgeTargets(ctx context.Context, tx *sql.Tx, grant mcpGrant, acl *policy.Snapshot, ids []string,
) ([]trash.CleanupTarget, []mcpPurgeRow, error) {
	targets := make([]trash.CleanupTarget, 0, len(ids))
	display := make([]mcpPurgeRow, 0, len(ids))
	for _, id := range ids {
		target, err := trash.ReadCleanupTarget(ctx, tx, grant.Actor.UserID, id)
		switch {
		case errors.Is(err, trash.ErrNotFound):
			return nil, nil, errNotFound
		case errors.Is(err, trash.ErrCleanupChanged):
			return nil, nil, errJobState
		case err != nil:
			return nil, nil, err
		}
		if !jobPathAllowed(acl, target.Source, target.Path, policy.View|policy.Delete) {
			return nil, nil, errForbidden
		}
		client, err := workspaceClientPath(acl, target.Source, target.Path)
		if err != nil {
			return nil, nil, err
		}
		entry, err := trash.Lookup(ctx, tx, grant.Actor.UserID, id)
		if err != nil {
			return nil, nil, err
		}
		targets = append(targets, target)
		display = append(display, mcpPurgeRow{id, target.Source, client, entry.Size})
	}
	return targets, display, nil
}

func (a *App) previewMCPPurge(ctx context.Context, grant mcpGrant, items []jobs.Item) (map[string]any, error) {
	ids, err := mcpPurgeIDs(items)
	if err != nil {
		return nil, mcpJobError(err)
	}
	id := jobs.NewID()
	var display []mcpPurgeRow
	err = store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		live, err := a.mcpJobGrant(ctx, tx, grant.ID, grant.Actor.UserID, []string{mcpJobRead, mcpJobPurge})
		if err != nil {
			return err
		}
		acl, err := a.policy.SnapshotTx(ctx, tx, live.Actor)
		if err != nil {
			return err
		}
		targets, rows, err := a.mcpPurgeTargets(ctx, tx, live, acl, ids)
		if err != nil {
			return err
		}
		display = rows
		raw, err := json.Marshal(targets)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM finder_mcp_purge_confirmations WHERE expires_at<=?", a.clock().Unix()); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO finder_mcp_purge_confirmations(id,owner_id,grant_id,expires_at,targets)
			VALUES(?,?,?,?,?)`, id, live.Actor.UserID, live.ID, a.clock().Add(mcpPurgeLifetime).Unix(), string(raw))
		return err
	})
	if err != nil {
		return nil, mcpJobError(err)
	}
	confirmationURL := a.cfg.BaseURL + "api/finder/mcp/purge-confirmation/" + id
	if a.public != nil {
		confirmationURL = canonicalOrigin(a.public) + confirmationURL
	}
	rows := make([]map[string]any, 0, len(display))
	var size int64
	for _, row := range display {
		rows = append(rows, map[string]any{"trash_id": row.ID, "source": row.Source, "path": row.Path, "size": row.Size, "shares": 0})
		size += min(row.Size, math.MaxInt64-size)
	}
	return map[string]any{"items": rows, "count": len(rows), "size": size, "confirmation_url": confirmationURL}, nil
}

func (a *App) loadMCPPurge(ctx context.Context, tx *sql.Tx, id, owner string) (mcpPurgeConfirmation, error) {
	confirm := mcpPurgeConfirmation{id: id, owner: owner}
	err := tx.QueryRowContext(ctx, `SELECT grant_id,expires_at,targets,approved,consumed FROM finder_mcp_purge_confirmations
		WHERE id=? AND owner_id=?`, id, owner).Scan(&confirm.grant, &confirm.expires, &confirm.raw, &confirm.approved, &confirm.consumed)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (confirm.consumed || a.clock().Unix() >= confirm.expires) {
		return confirm, errMCPPurgeConfirmation
	}
	return confirm, err
}

func (a *App) checkMCPPurgeTargets(ctx context.Context, tx *sql.Tx, live mcpGrant, acl *policy.Snapshot,
	confirm mcpPurgeConfirmation, ids []string,
) ([]mcpPurgeRow, error) {
	var expected []trash.CleanupTarget
	if err := json.Unmarshal([]byte(confirm.raw), &expected); err != nil {
		return nil, err
	}
	if ids == nil {
		ids = make([]string, 0, len(expected))
		for _, target := range expected {
			ids = append(ids, target.ID)
		}
	}
	current, rows, err := a.mcpPurgeTargets(ctx, tx, live, acl, ids)
	if errors.Is(err, errJobState) || errors.Is(err, errNotFound) || err == nil && !slices.Equal(current, expected) {
		return nil, errMCPPurgeConfirmation
	}
	return rows, err
}

func (a *App) consumeMCPPurge(ctx context.Context, tx *sql.Tx, live mcpGrant, acl *policy.Snapshot, id string, items []jobs.Item) error {
	ids, err := mcpPurgeIDs(items)
	if err != nil {
		return err
	}
	confirm, err := a.loadMCPPurge(ctx, tx, id, live.Actor.UserID)
	if err != nil {
		return err
	}
	if !confirm.approved || confirm.grant != live.ID {
		return errMCPPurgeConfirmation
	}
	if _, err := a.checkMCPPurgeTargets(ctx, tx, live, acl, confirm, ids); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE finder_mcp_purge_confirmations SET consumed=1 WHERE id=?", id)
	return err
}

var mcpPurgeHTML = template.Must(template.New("purge").Parse(`<!doctype html>
<html lang="zh-Hant"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Finder 永久清理確認</title><main><h1>永久清理確認</h1>
<ul>{{range .Items}}<li>{{.Source}} {{.Path}}</li>{{end}}</ul>
{{if .Approved}}<p>已批准清理。請將確認識別碼交畀 MCP 客戶端。</p><p><code>{{.ID}}</code></p>
{{else}}<p>請核對以上項目。永久清理後無法還原。</p>
<form method="post"><input type="hidden" name="csrf" value="{{.CSRF}}"><button type="submit">確認永久清理</button></form>{{end}}
</main></html>`))

func (a *App) mcpPurgeCSRF(s session, confirm mcpPurgeConfirmation) []byte {
	sum := sha256.Sum256([]byte(confirm.raw))
	return a.mcpJobMAC("purge-csrf", confirm.id, confirm.owner, confirm.grant, time.Unix(confirm.expires, 0).UTC().Format(time.RFC3339),
		s.Digest, base64.RawURLEncoding.EncodeToString(sum[:]))
}

func (a *App) mcpPurgePage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
	if r.Header.Get("Authorization") != "" {
		a.failure(w, errUnauthorized)
		return
	}
	s, err := a.cookieSession(r, mainCookie, 0)
	if err != nil {
		a.failure(w, err)
		return
	}
	id := r.PathValue("id")
	if canonical, err := jobs.CanonicalID(id); err != nil || canonical != id {
		a.failure(w, errNotFound)
		return
	}
	post := r.Method == http.MethodPost
	var submitted []byte
	if post {
		if !a.mcpBrowserFormOrigin(r) {
			a.failure(w, errForbidden)
			return
		}
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/x-www-form-urlencoded" {
			fail(w, http.StatusUnsupportedMediaType, "expected a form")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if err := r.ParseForm(); err != nil || len(r.PostForm) != 1 || len(r.PostForm["csrf"]) != 1 || r.URL.RawQuery != "" {
			fail(w, http.StatusBadRequest, "invalid confirmation form")
			return
		}
		submitted, err = base64.RawURLEncoding.Strict().DecodeString(r.PostForm.Get("csrf"))
		if err != nil {
			a.failure(w, errForbidden)
			return
		}
	}
	var page struct {
		ID, CSRF string
		Approved bool
		Items    []mcpPurgeRow
	}
	ctx := r.Context()
	read := func(tx *sql.Tx) error {
		if err := a.guardSession(ctx, tx, s); err != nil {
			return err
		}
		confirm, err := a.loadMCPPurge(ctx, tx, id, s.User.UserID)
		if err != nil {
			return err
		}
		g, err := a.mcpJobGrant(ctx, tx, confirm.grant, s.User.UserID, []string{mcpJobRead, mcpJobPurge})
		if err != nil {
			return err
		}
		acl, err := a.policy.SnapshotTx(ctx, tx, g.Actor)
		if err != nil {
			return err
		}
		csrf := a.mcpPurgeCSRF(s, confirm)
		if post && !hmac.Equal(submitted, csrf) {
			return errForbidden
		}
		page.Items, err = a.checkMCPPurgeTargets(ctx, tx, g, acl, confirm, nil)
		if err != nil {
			return err
		}
		if post && !confirm.approved {
			if _, err := tx.ExecContext(ctx, "UPDATE finder_mcp_purge_confirmations SET approved=1 WHERE id=?", id); err != nil {
				return err
			}
		}
		page.ID, page.CSRF, page.Approved = id, base64.RawURLEncoding.EncodeToString(csrf), post || confirm.approved
		return nil
	}
	if post {
		err = store.Write(ctx, a.db.Writer, read)
	} else {
		var tx *sql.Tx
		tx, err = a.db.Reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err == nil {
			defer tx.Rollback()
			err = read(tx)
		}
	}
	switch {
	case errors.Is(err, errMCPPurgeConfirmation):
		fail(w, http.StatusConflict, "confirmation expired, was used, or the items changed")
	case err != nil:
		a.failure(w, err)
	default:
		var body strings.Builder
		if err := mcpPurgeHTML.Execute(&body, page); err != nil {
			a.failure(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(body.String()))
	}
}

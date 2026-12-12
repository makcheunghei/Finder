package app

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"finder.local/backend/internal/store"
)

type mcpAccountCredential struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	ClientID  string    `json:"client_id,omitempty"`
	Scopes    []string  `json:"scopes"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (a *App) mcpAccountSession(w http.ResponseWriter, r *http.Request) (session, bool) {
	w.Header().Set("Cache-Control", "private, no-store")
	if !a.acceptOrigin(r, false) {
		fail(w, http.StatusForbidden, "origin rejected")
		return session{}, false
	}
	s, err := a.requestSession(r, 0)
	auth := r.Header.Values("Authorization")
	if err == nil {
		aud := audience(s.Claims.Audience)
		if s.User.ChangeRequired || len(auth) == 0 && aud != webAudience ||
			len(auth) != 0 && (len(auth) != 1 || strings.Contains(auth[0], ",") || aud != nativeAudience) {
			err = errUnauthorized
		}
	}
	if err != nil {
		a.mcpAccountFailure(w, err)
		return session{}, false
	}
	names := r.Header.Values("X-Finder-Username")
	if len(names) == 0 && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		return s, true
	}
	if len(names) != 1 {
		fail(w, http.StatusBadRequest, "one X-Finder-Username header is required")
		return session{}, false
	}
	name, err := url.PathUnescape(names[0])
	if err != nil || !validateUsername(name) {
		fail(w, http.StatusBadRequest, "invalid X-Finder-Username header")
		return session{}, false
	}
	if name != s.User.Username {
		fail(w, http.StatusConflict, "Finder account changed")
		return session{}, false
	}
	return s, true
}

func (a *App) mcpAccountFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, errUnauthorized) || errors.Is(err, errForbidden) || errors.Is(err, errNotFound) {
		a.failure(w, err)
		return
	}
	a.log.Printf("MCP account storage: %v", err)
	fail(w, http.StatusServiceUnavailable, "MCP account management unavailable")
}

func (a *App) mcpAccountList(kind, key string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, ok := a.mcpAccountSession(w, r)
		if !ok {
			return
		}
		rows, err := a.db.Reader.QueryContext(r.Context(), `SELECT id,name,coalesce(client_id,''),scopes,created_at,expires_at
FROM mcp_grants WHERE user_id=? AND audience=? AND revoked_at IS NULL AND expires_at>? AND (client_id IS NULL)=?
ORDER BY created_at DESC, id`, s.User.UserID, a.cfg.MCP.ResourceURL, a.clock().Unix(), kind == "pat")
		if err != nil {
			a.mcpAccountFailure(w, err)
			return
		}
		defer rows.Close()
		out := []mcpAccountCredential{}
		for rows.Next() {
			var item mcpAccountCredential
			var scopes string
			var created, expires int64
			if err := rows.Scan(&item.ID, &item.Name, &item.ClientID, &scopes, &created, &expires); err != nil {
				a.mcpAccountFailure(w, err)
				return
			}
			item.Scopes = strings.Fields(scopes)
			item.CreatedAt, item.ExpiresAt = time.Unix(created, 0).UTC(), time.Unix(expires, 0).UTC()
			out = append(out, item)
		}
		if err := rows.Err(); err != nil {
			a.mcpAccountFailure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string][]mcpAccountCredential{key: out})
	}
}

func mcpValidDisplayName(name string) bool {
	return name != "" && len(name) <= 256 && utf8.ValidString(name) && !strings.ContainsFunc(name, unicode.IsControl)
}

func (a *App) mcpAccountIssue(w http.ResponseWriter, r *http.Request) {
	s, ok := a.mcpAccountSession(w, r)
	if !ok {
		return
	}
	var input struct {
		Name       string   `json:"name"`
		Preset     string   `json:"preset"`
		ExpiryDays *int     `json:"expires_in_days"`
		Extra      []string `json:"extra_scopes"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	input.Name = strings.TrimSpace(input.Name)
	days := 14
	if input.ExpiryDays != nil {
		days = *input.ExpiryDays
	}
	if !mcpValidDisplayName(input.Name) || input.Preset != "" && input.Preset != "read" && input.Preset != "inherit" ||
		!slices.Contains([]int{7, 14, 30, 90}, days) {
		fail(w, http.StatusBadRequest, "invalid PAT name, preset or expiration")
		return
	}
	scopes := map[string]bool{"finder:read": true}
	if input.Preset == "inherit" {
		scopes["finder:create"], scopes["finder:modify"], scopes["finder:delete"] = true, true, true
	}
	for _, scope := range input.Extra {
		switch scope {
		case "finder:admin":
			if !s.User.Admin {
				fail(w, http.StatusForbidden, "admin scope requires a Finder administrator")
				return
			}
		case "finder:download", "finder:share", "finder:revoke", "finder:purge":
		default:
			fail(w, http.StatusBadRequest, "invalid extra scope")
			return
		}
		scopes[scope] = true
	}
	token := mcpOpaque("fmpat_")
	now := a.clock().UTC().Truncate(time.Second)
	item := mcpAccountCredential{
		ID: mcpOpaque("fmg_"), Name: input.Name, Scopes: mcpOrderedScopes(scopes),
		CreatedAt: now, ExpiresAt: now.Add(time.Duration(days) * 24 * time.Hour),
	}
	err := store.Write(r.Context(), a.db.Writer, func(tx *sql.Tx) error {
		if err := a.guardSession(r.Context(), tx, s); err != nil {
			return err
		}
		_, err := tx.ExecContext(r.Context(), `INSERT INTO mcp_grants(id,user_id,name,audience,scopes,created_at,expires_at)
VALUES(?,?,?,?,?,?,?)`, item.ID, s.User.UserID, item.Name, a.cfg.MCP.ResourceURL,
			strings.Join(item.Scopes, " "), item.CreatedAt.Unix(), item.ExpiresAt.Unix())
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(r.Context(), `INSERT INTO mcp_credentials(digest,grant_id,kind,expires_at) VALUES(?,?,'pat',?)`,
			digest([]byte(token)), item.ID, item.ExpiresAt.Unix())
		return err
	})
	if err != nil {
		a.mcpAccountFailure(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, struct {
		Token      string               `json:"token"`
		Credential mcpAccountCredential `json:"credential"`
	}{token, item})
}

func (a *App) mcpAccountRevoke(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, ok := a.mcpAccountSession(w, r)
		if !ok {
			return
		}
		ctx := r.Context()
		err := store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
			if err := a.guardSession(ctx, tx, s); err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, `UPDATE mcp_grants SET revoked_at=?
WHERE id=? AND user_id=? AND audience=? AND (client_id IS NULL)=? AND revoked_at IS NULL`,
				a.clock().Unix(), r.PathValue("id"), s.User.UserID, a.cfg.MCP.ResourceURL, kind == "pat")
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err == nil && count == 0 {
				return errNotFound
			}
			return err
		})
		if err != nil {
			a.mcpAccountFailure(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"finder.local/backend/internal/store"
)

const (
	mainCookie       = "filebrowser_quantum_jwt"
	accountPrefix    = "finder_account_"
	webAudience      = "finder-web"
	nativeAudience   = "finder-native"
	passwordAudience = "finder-password"
	bearerGrace      = 2 * time.Minute
)

type session struct {
	User   user
	Claims claims
	Digest string
	Raw    string
}

func lifetime(aud string) time.Duration {
	if aud == "" {
		return 2 * time.Hour
	}
	return 14 * 24 * time.Hour
}

func audience(aud []string) string {
	if len(aud) > 0 {
		return aud[0]
	}
	return ""
}

func validAudiences(aud []string) bool {
	if len(aud) == 0 {
		return true
	}
	return (aud[0] == webAudience || aud[0] == nativeAudience) &&
		(len(aud) == 1 || len(aud) == 2 && aud[1] == passwordAudience)
}

func (c claims) sessionAudience() string {
	if c.Subject == "" {
		return ""
	}
	return audience(c.Audience)
}

func (a *App) guardSession(ctx context.Context, tx *sql.Tx, s session) error {
	var active int
	err := tx.QueryRowContext(ctx, `
SELECT 1 FROM sessions s JOIN users u ON u.id = s.user_id
WHERE s.digest=? AND s.user_id=? AND s.audience=? AND s.legacy=? AND s.expires_at=? AND s.expires_at>? AND u.auth_version=? AND u.admin=?`,
		s.Digest, s.User.UserID, s.Claims.sessionAudience(), s.Claims.Subject == "", s.Claims.Expires, a.clock().Unix(), s.User.AuthVersion, s.User.Admin).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return errUnauthorized
	}
	return err
}

func (a *App) lookupSession(ctx context.Context, raw string, grace time.Duration) (session, error) {
	c, err := a.verify(raw)
	if err != nil || !a.clock().Before(time.Unix(c.Expires, 0).Add(grace)) {
		return session{}, errUnauthorized
	}
	s := session{Claims: c, Digest: digest([]byte(raw)), Raw: raw}
	err = a.db.Reader.QueryRowContext(ctx, "SELECT "+userColumns+`
FROM sessions s JOIN users u ON u.id = s.user_id
WHERE s.digest=? AND s.legacy=? AND s.audience=? AND s.expires_at=?
  AND (s.legacy=1 OR s.user_id=?)`,
		s.Digest, c.Subject == "", c.sessionAudience(), c.Expires, c.Subject).Scan(s.User.columns()...)
	if errors.Is(err, sql.ErrNoRows) {
		err = errUnauthorized
	}
	return s, err
}

func (a *App) cookieSession(r *http.Request, name string, grace time.Duration) (session, error) {
	cookie, err := r.Cookie(name)
	if err != nil {
		return session{}, errUnauthorized
	}
	s, err := a.lookupSession(r.Context(), cookie.Value, grace)
	if err == nil && audience(s.Claims.Audience) == nativeAudience {
		return session{}, errUnauthorized
	}
	return s, err
}

func bearer(r *http.Request) (string, bool) {
	raw, _, _ := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), ",")
	kind, token, ok := strings.Cut(raw, " ")
	if !ok || !strings.EqualFold(kind, "Bearer") {
		return "", false
	}
	return strings.TrimSpace(token), true
}

func (a *App) requestSession(r *http.Request, grace time.Duration) (session, error) {
	if r.Header.Get("Authorization") != "" {
		raw, ok := bearer(r)
		if !ok {
			return session{}, errUnauthorized
		}
		s, err := a.lookupSession(r.Context(), raw, grace)
		if err == nil && audience(s.Claims.Audience) == webAudience {
			return session{}, errUnauthorized
		}
		return s, err
	}
	return a.cookieSession(r, mainCookie, grace)
}

func (a *App) requireSession(w http.ResponseWriter, r *http.Request) (session, bool) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !a.acceptOrigin(r, false) {
		a.failure(w, errForbidden)
		return session{}, false
	}
	s, err := a.requestSession(r, 0)
	if err != nil {
		a.failure(w, err)
		return session{}, false
	}
	return s, true
}

func (a *App) mint(ctx context.Context, tx *sql.Tx, id, aud string, password bool, rotate session) (session, error) {
	if _, err := userID(id); err != nil || aud != "" && aud != webAudience && aud != nativeAudience {
		return session{}, errUnauthorized
	}
	now := a.clock()
	if rotate.Digest != "" {
		if rotate.User.UserID != id || audience(rotate.Claims.Audience) != aud {
			return session{}, errUnauthorized
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM sessions
WHERE digest=? AND user_id=? AND audience=? AND legacy=? AND expires_at=? AND expires_at>?`,
			rotate.Digest, id, rotate.Claims.sessionAudience(), rotate.Claims.Subject == "",
			rotate.Claims.Expires, now.Add(-bearerGrace).Unix())
		if err != nil {
			return session{}, err
		}
		rows, err := res.RowsAffected()
		if err != nil {
			return session{}, err
		}
		if rows != 1 {
			return session{}, errUnauthorized
		}
	}
	// Keep expired rows only for the renewal window. Deleting during a
	// successful issue bounds retention without adding a background worker.
	if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE expires_at <= ?", now.Add(-bearerGrace).Unix()); err != nil {
		return session{}, err
	}
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return session{}, err
	}
	c := claims{
		Issuer: issuer, Subject: id, Issued: now.Unix(), Expires: now.Add(lifetime(aud)).Unix(),
		ID: base64.RawURLEncoding.EncodeToString(nonce[:]),
	}
	if aud != "" {
		c.Audience = []string{aud}
		if password {
			c.Audience = append(c.Audience, passwordAudience)
		}
	}
	raw, err := a.sign(c)
	if err != nil {
		return session{}, err
	}
	s := session{Claims: c, Digest: digest([]byte(raw)), Raw: raw}
	_, err = tx.ExecContext(ctx, "INSERT INTO sessions(digest,user_id,audience,expires_at) VALUES (?,?,?,?)",
		s.Digest, id, aud, c.Expires)
	return s, err
}

func accountName(id string) string {
	value, err := userID(id)
	if err != nil {
		return ""
	}
	return accountPrefix + strconv.FormatUint(value, 16)
}

func (a *App) setCookie(w http.ResponseWriter, r *http.Request, name, path, value string, expiry int64) {
	origin, _ := a.origin(r)
	maxAge := -1
	if value != "" {
		maxAge = max(1, int(expiry-a.clock().Unix()))
	}
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: path, Expires: time.Unix(expiry, 0).UTC(),
		MaxAge: maxAge, Secure: strings.HasPrefix(origin, "https://"),
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
}

func (a *App) accountsPath() string {
	return a.cfg.BaseURL + "api/auth/accounts"
}

func (a *App) writeIssued(w http.ResponseWriter, r *http.Request, s session) {
	aud := audience(s.Claims.Audience)
	if aud != nativeAudience {
		a.setCookie(w, r, mainCookie, "/", s.Raw, s.Claims.Expires)
	}
	if aud == webAudience {
		a.setCookie(w, r, accountName(s.Claims.Subject), a.accountsPath(), s.Raw, s.Claims.Expires)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(s.Raw))
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	raw, native := bearer(r)
	if !native {
		if cookie, err := r.Cookie(mainCookie); err == nil {
			raw = cookie.Value
		}
	}
	c, err := a.verify(raw)
	if err == nil && (native && audience(c.Audience) != webAudience || !native && audience(c.Audience) != nativeAudience) {
		id := c.Subject
		err := store.Write(r.Context(), a.db.Writer, func(tx *sql.Tx) error {
			err := tx.QueryRowContext(r.Context(), `DELETE FROM sessions
WHERE digest=? AND legacy=? AND audience=? AND expires_at=? AND (legacy=1 OR user_id=?)
RETURNING user_id`, digest([]byte(raw)), c.Subject == "", c.sessionAudience(), c.Expires, c.Subject).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		})
		if err != nil {
			a.failure(w, err)
			return
		}
		if !native && id != "" && audience(c.Audience) == webAudience {
			a.setCookie(w, r, accountName(id), a.accountsPath(), "", 1)
		}
	}
	if !native {
		a.setCookie(w, r, mainCookie, "/", "", 1)
	}
	writeJSON(w, http.StatusOK, map[string]string{"logoutUrl": a.cfg.BaseURL + "login"})
}

type accountListItem struct {
	Username  string    `json:"username"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func (a *App) accounts(w http.ResponseWriter, r *http.Request) {
	if !a.acceptOrigin(r, false) {
		a.failure(w, errForbidden)
		return
	}
	result := struct {
		Accounts    []accountListItem `json:"accounts"`
		ExpiresAt   *time.Time        `json:"expiresAt"`
		HasPlatform bool              `json:"hasPlatform"`
	}{Accounts: []accountListItem{}}
	current, err := a.cookieSession(r, mainCookie, 0)
	if err == nil {
		exp := time.Unix(current.Claims.Expires, 0).UTC()
		result.ExpiresAt = &exp
		origin, originErr := a.origin(r)
		if originErr != nil {
			fail(w, http.StatusBadRequest, "invalid origin")
			return
		}
		if !a.gray() {
			result.HasPlatform, err = a.proof.HasPlatform(r.Context(), current.User.UserID, origin)
		}
	}
	if err != nil && !errors.Is(err, errUnauthorized) {
		a.failure(w, err)
		return
	}
	byUser := make(map[string]accountListItem)
	for _, cookie := range r.Cookies() {
		if !strings.HasPrefix(cookie.Name, accountPrefix) {
			continue
		}
		remembered, err := a.lookupSession(r.Context(), cookie.Value, 0)
		if errors.Is(err, errUnauthorized) {
			continue
		}
		if err != nil {
			a.failure(w, err)
			return
		}
		if audience(remembered.Claims.Audience) == webAudience && accountName(remembered.User.UserID) == cookie.Name {
			byUser[remembered.User.UserID] = accountListItem{
				Username: remembered.User.Username, ExpiresAt: time.Unix(remembered.Claims.Expires, 0).UTC(),
			}
		}
	}
	for _, item := range byUser {
		result.Accounts = append(result.Accounts, item)
	}
	slices.SortFunc(result.Accounts, func(a, b accountListItem) int { return strings.Compare(a.Username, b.Username) })
	writeJSON(w, http.StatusOK, result)
}

func (a *App) switchAccount(w http.ResponseWriter, r *http.Request) {
	if !a.acceptOrigin(r, true) {
		a.failure(w, errForbidden)
		return
	}
	var input struct {
		Username string `json:"username"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if !validateUsername(input.Username) {
		fail(w, http.StatusBadRequest, "invalid username")
		return
	}
	var id string
	err := a.db.Reader.QueryRowContext(r.Context(), "SELECT id FROM users WHERE username=?", input.Username).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = errUnauthorized
	}
	if err != nil {
		a.failure(w, err)
		return
	}
	s, err := a.cookieSession(r, accountName(id), 0)
	if err == nil && (s.User.UserID != id || audience(s.Claims.Audience) != webAudience) {
		err = errUnauthorized
	}
	if err != nil {
		a.failure(w, err)
		return
	}
	a.setCookie(w, r, mainCookie, "/", s.Raw, s.Claims.Expires)
	w.WriteHeader(http.StatusNoContent)
}

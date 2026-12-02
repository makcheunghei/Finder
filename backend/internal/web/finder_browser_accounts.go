package web

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/gtsteffaniak/filebrowser/backend/internal/auth"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

const accountCookiePrefix = "finder_account_"

func accountCookie(r *http.Request, owner uint64, token string, expiry time.Time) *http.Cookie {
	c := sessionCookie(r, token, expiry, 0, http.SameSiteStrictMode)
	c.Name = fmt.Sprintf("%s%x", accountCookiePrefix, owner)
	c.Domain = ""
	c.Path = strings.TrimRight(settings.Config.Http.BaseURL, "/") + "/api/auth/accounts"
	if token == "" {
		c.MaxAge = -1
	}
	return c
}

func verifiedBrowserAccount(raw string) (*users.User, time.Time, bool) {
	var claims jwt.RegisteredClaims
	t, err := jwt.ParseWithClaims(raw, &claims, auth.JWTSigningKeyFunc())
	if err != nil || !t.Valid || !claims.VerifyAudience(finderWebAudience, true) || claims.ExpiresAt == nil || state.IsTokenRevoked(raw) {
		return nil, time.Time{}, false
	}
	id, session, ok := state.HashedTokenOwner(raw)
	if !ok || !session {
		return nil, time.Time{}, false
	}
	user, err := state.GetUserByID(id)
	return &user, claims.ExpiresAt.Time, err == nil && eligibleForBiometric(&user)
}

func setActiveFinderCookie(w http.ResponseWriter, r *http.Request, token string, expires time.Time) {
	if _, err := r.Cookie(sessionCookieName); err == nil {
		http.SetCookie(w, sessionCookie(r, "", time.Unix(0, 0), -1, http.SameSiteStrictMode))
	}
	c := sessionCookie(r, token, expires, 0, http.SameSiteStrictMode)
	c.Domain = ""
	http.SetCookie(w, c)
}

type browserAccountInfo struct {
	Username  string    `json:"username"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func finderBrowserAccounts(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	w.Header().Set("Cache-Control", "no-store")
	origin := webAuthnRequestOrigin(r)
	if supplied := r.Header.Get("Origin"); supplied != "" && supplied != origin {
		return 403, errVerification
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site == "same-site" || site == "cross-site" {
		return 403, errVerification
	}
	list := []browserAccountInfo{}
	for _, c := range r.Cookies() {
		if !strings.HasPrefix(c.Name, accountCookiePrefix) {
			continue
		}
		user, expiry, ok := verifiedBrowserAccount(c.Value)
		if ok && c.Name == accountCookie(r, user.ID, "", expiry).Name {
			list = append(list, browserAccountInfo{user.Username, expiry})
		}
	}
	var deadline *time.Time
	hasPlatform := false
	if c, err := r.Cookie(sessionCookieName); err == nil {
		if current, expiry, ok := verifiedBrowserAccount(c.Value); ok {
			deadline = &expiry
			records, err := state.FinderCredentials(current.ID, origin)
			if err != nil {
				return 500, err
			}
			hasPlatform = len(records) > 0
		}
	}
	return RenderJSON(w, r, map[string]any{"accounts": list, "expiresAt": deadline, "hasPlatform": hasPlatform})
}

func switchFinderAccount(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Header.Get("Origin") != webAuthnRequestOrigin(r) {
		return 403, errVerification
	}
	var body struct{ Username string }
	if err := readFinderAuthBody(w, r, &body); err != nil {
		return 400, errVerification
	}
	target, err := state.GetUserByUsername(body.Username)
	if err != nil {
		return 401, errVerification
	}
	c, err := r.Cookie(accountCookie(r, target.ID, "", time.Time{}).Name)
	if err != nil {
		return 401, errVerification
	}
	user, expiry, ok := verifiedBrowserAccount(c.Value)
	if !ok || user.ID != target.ID {
		return 401, errVerification
	}
	setActiveFinderCookie(w, r, c.Value, expiry)
	return 204, nil
}

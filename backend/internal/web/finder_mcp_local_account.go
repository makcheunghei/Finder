package web

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v4"
	"github.com/gtsteffaniak/filebrowser/backend/internal/auth"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
	"github.com/gtsteffaniak/filebrowser/backend/internal/logger"
)

const finderMCPLocalAccountPath = "/finder/mcp"

func finderMCPLocalAccountRoutes(api *http.ServeMux) {
	api.HandleFunc("GET "+finderMCPLocalAccountPath+"/tokens", finderMCPLocalAccount(finderMCPLocalTokenList))
	api.HandleFunc("POST "+finderMCPLocalAccountPath+"/tokens", finderMCPLocalAccount(finderMCPLocalTokenCreate))
	api.HandleFunc("DELETE "+finderMCPLocalAccountPath+"/tokens/{id}", finderMCPLocalAccount(finderMCPLocalTokenRevoke))
	api.HandleFunc("GET "+finderMCPLocalAccountPath+"/oauth-grants", finderMCPLocalAccount(finderMCPLocalOAuthList))
	api.HandleFunc("DELETE "+finderMCPLocalAccountPath+"/oauth-grants/{id}", finderMCPLocalAccount(finderMCPLocalOAuthRevoke))
}

func finderMCPLocalAccount(handler func(http.ResponseWriter, *http.Request, *users.User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		// Unsafe methods require an exact same-origin Origin.
		// Fetch Metadata also rejects requests from sibling subdomains.
		origins := r.Header.Values("Origin")
		write := r.Method != http.MethodGet && r.Method != http.MethodHead
		if len(origins) > 1 || len(origins) == 1 && !finderMCPLocalSameOrigin(r, origins[0]) || write && len(origins) == 0 ||
			slices.ContainsFunc(r.Header.Values("Sec-Fetch-Site"), func(site string) bool { return site == "same-site" || site == "cross-site" }) {
			finderMCPLocalError(w, http.StatusForbidden, "origin_forbidden")
			return
		}
		authorizations := r.Header.Values("Authorization")
		native := len(authorizations) != 0
		var user *users.User
		if native {
			user = finderMCPLocalNativeUser(r, authorizations)
		} else {
			user = finderMCPLocalBrowserUser(r)
		}
		if user == nil {
			finderMCPLocalError(w, http.StatusUnauthorized, "session_required")
			return
		}
		// Require native requests to name their origin and visible account.
		// Web callers can also detect another tab changing the session cookie.
		expected := r.Header.Values("X-Finder-Username")
		if native && len(origins) == 0 {
			finderMCPLocalError(w, http.StatusForbidden, "origin_forbidden")
			return
		}
		if native && len(expected) == 0 {
			finderMCPLocalError(w, http.StatusBadRequest, "account_required")
			return
		}
		if len(expected) != 0 {
			username, err := url.PathUnescape(expected[0])
			if err != nil || len(expected) != 1 || username != user.Username {
				finderMCPLocalError(w, http.StatusConflict, "account_changed")
				return
			}
		}
		handler(w, r, user)
	}
}

func finderMCPLocalSameOrigin(r *http.Request, origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(origin, "#") {
		return false
	}
	scheme, host := "http", r.Host
	if r.TLS != nil {
		scheme = "https"
	}
	if settings.Config.Http.TrustProxyHeaders && settings.IsTrustedProxyPeer(r) {
		scheme, host = requestScheme(r), requestHost(r)
	}
	if u.Scheme != scheme {
		return false
	}
	expected := &url.URL{Host: host}
	port := func(u *url.URL) string {
		if port := u.Port(); port != "" {
			return port
		}
		if scheme == "https" {
			return "443"
		}
		return "80"
	}
	return strings.EqualFold(expected.Hostname(), u.Hostname()) && port(expected) == port(u)
}

// finderMCPLocalBrowserUser accepts a registered Finder Web session cookie.
// It does not run the API middleware's bearer, query, proxy or NoAuth fallbacks.
func finderMCPLocalBrowserUser(r *http.Request) *users.User {
	if len(r.Header.Values("Authorization")) != 0 {
		return nil
	}
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value == "" {
		return nil
	}
	return finderMCPLocalSessionUser(r, cookie.Value, false)
}

func finderMCPLocalNativeUser(r *http.Request, headers []string) *users.User {
	if len(headers) != 1 || len(r.CookiesNamed(sessionCookieName)) != 0 {
		return nil
	}
	scheme, raw, found := strings.Cut(headers[0], " ")
	if !found || !strings.EqualFold(scheme, "Bearer") || raw == "" {
		return nil
	}
	return finderMCPLocalSessionUser(r, raw, true)
}

func finderMCPLocalSessionUser(r *http.Request, raw string, native bool) *users.User {
	if settings.Config.Auth.Methods.NoAuth || r.URL.Query().Has("auth") || r.URL.Query().Has("jwt") {
		return nil
	}
	var claims jwt.RegisteredClaims
	token, err := jwt.ParseWithClaims(raw, &claims, auth.JWTSigningKeyFunc())
	if err != nil || !token.Valid || claims.ExpiresAt == nil || state.IsTokenRevoked(raw) {
		return nil
	}
	if native {
		// Password login also marks the session as recently password-verified.
		if !claims.VerifyAudience(nativeSessionAudience, true) || slices.ContainsFunc(claims.Audience, func(audience string) bool {
			return audience != nativeSessionAudience && audience != finderPasswordAudience
		}) {
			return nil
		}
	} else if claims.VerifyAudience(nativeSessionAudience, true) ||
		len(claims.Audience) > 0 && !claims.VerifyAudience(finderWebAudience, true) {
		return nil
	}
	owner, session, found := state.HashedTokenOwner(raw)
	if !found || !session {
		return nil
	}
	user, err := state.FinderMCPUser(owner)
	if err != nil || user.ID == 0 || user.Username == "" || user.Username == users.AnonymousUserName || user.RequirePasswordChange {
		return nil
	}
	return user
}

type finderMCPLocalCredential struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	ClientID  string    `json:"client_id,omitempty"`
	Scopes    []string  `json:"scopes"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

func finderMCPLocalPATMetadata(grant state.FinderMCPLocalGrant) finderMCPLocalCredential {
	return finderMCPLocalCredential{ID: grant.ID, Name: grant.Name, Scopes: grant.Scopes, CreatedAt: grant.CreatedAt, ExpiresAt: grant.ExpiresAt}
}

func finderMCPLocalTokenList(w http.ResponseWriter, r *http.Request, user *users.User) {
	grants, err := state.ListFinderMCPLocalPATs(r.Context(), user.ID)
	if err != nil {
		finderMCPLocalStorageError(w, "list PATs", err)
		return
	}
	tokens := make([]finderMCPLocalCredential, 0, len(grants))
	for _, grant := range grants {
		tokens = append(tokens, finderMCPLocalPATMetadata(grant))
	}
	finderMCPLocalJSON(w, http.StatusOK, map[string][]finderMCPLocalCredential{"tokens": tokens})
}

func finderMCPLocalTokenCreate(w http.ResponseWriter, r *http.Request, user *users.User) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		finderMCPLocalError(w, http.StatusUnsupportedMediaType, "json_required")
		return
	}
	var input struct {
		Name          string   `json:"name"`
		Preset        string   `json:"preset"`
		ExpiresInDays *int     `json:"expires_in_days"`
		ExtraScopes   []string `json:"extra_scopes"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil || jsonv2.Unmarshal(body, &input, jsonv2.RejectUnknownMembers(true)) != nil {
		finderMCPLocalError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	name := strings.TrimSpace(input.Name)
	if length := utf8.RuneCountInString(name); length < 1 || length > 80 || strings.ContainsFunc(name, unicode.IsControl) {
		finderMCPLocalError(w, http.StatusBadRequest, "invalid_name")
		return
	}
	days := 14
	if input.ExpiresInDays != nil {
		days = *input.ExpiresInDays
	}
	if !slices.Contains([]int{7, 14, 30, 90}, days) {
		finderMCPLocalError(w, http.StatusBadRequest, "invalid_expiration")
		return
	}
	scopes := []string{string(MCPScopeRead)}
	switch input.Preset {
	case "", "read":
	case "inherit":
		scopes = append(scopes, string(MCPScopeCreate), string(MCPScopeModify), string(MCPScopeDelete))
	default:
		finderMCPLocalError(w, http.StatusBadRequest, "invalid_preset")
		return
	}
	optIn := []string{string(MCPScopeDownload), string(MCPScopeShare), string(MCPScopeRevoke), string(MCPScopePurge), string(MCPScopeAdmin)}
	for _, scope := range input.ExtraScopes {
		if !slices.Contains(optIn, scope) || slices.Contains(scopes, scope) {
			finderMCPLocalError(w, http.StatusBadRequest, "invalid_scope")
			return
		}
		scopes = append(scopes, scope)
	}
	grant, token, err := state.IssueFinderMCPLocalPAT(r.Context(), user.ID, name, settings.Config.MCP.ResourceURL, scopes, time.Duration(days)*24*time.Hour)
	if err != nil {
		finderMCPLocalStorageError(w, "issue PAT", err)
		return
	}
	finderMCPLocalJSON(w, http.StatusCreated, struct {
		Token      string                   `json:"token"`
		Credential finderMCPLocalCredential `json:"credential"`
	}{token, finderMCPLocalPATMetadata(grant)})
}

func finderMCPLocalTokenRevoke(w http.ResponseWriter, r *http.Request, user *users.User) {
	revoked, err := state.RevokeFinderMCPLocalPAT(r.Context(), user.ID, r.PathValue("id"))
	finderMCPLocalRevokeResponse(w, revoked, err)
}

func finderMCPLocalOAuthList(w http.ResponseWriter, r *http.Request, user *users.User) {
	grants, err := state.ListFinderMCPOAuthGrants(r.Context(), user.ID)
	if err != nil {
		finderMCPLocalStorageError(w, "list OAuth grants", err)
		return
	}
	items := make([]finderMCPLocalCredential, 0, len(grants))
	for _, grant := range grants {
		items = append(items, finderMCPLocalCredential{
			ID: grant.ID, Name: grant.ClientName, ClientID: grant.ClientID, Scopes: grant.Scopes,
			CreatedAt: grant.CreatedAt, ExpiresAt: grant.ExpiresAt,
		})
	}
	finderMCPLocalJSON(w, http.StatusOK, map[string][]finderMCPLocalCredential{"grants": items})
}

func finderMCPLocalOAuthRevoke(w http.ResponseWriter, r *http.Request, user *users.User) {
	revoked, err := state.RevokeFinderMCPOAuthGrant(r.Context(), user.ID, r.PathValue("id"))
	finderMCPLocalRevokeResponse(w, revoked, err)
}

func finderMCPLocalRevokeResponse(w http.ResponseWriter, revoked bool, err error) {
	if err != nil {
		finderMCPLocalStorageError(w, "revoke credential", err)
		return
	}
	if !revoked {
		finderMCPLocalError(w, http.StatusNotFound, "credential_not_found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func finderMCPLocalError(w http.ResponseWriter, status int, code string) {
	finderMCPLocalJSON(w, status, map[string]string{"error": code})
}

func finderMCPLocalJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func finderMCPLocalStorageError(w http.ResponseWriter, operation string, err error) {
	logger.Errorf("Finder MCP account: failed to %s: %v", operation, err)
	finderMCPLocalError(w, http.StatusInternalServerError, "storage_unavailable")
}

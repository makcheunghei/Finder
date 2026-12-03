package web

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

const (
	finderOAuthDiscoveryPath = "/.well-known/oauth-authorization-server"
	finderOAuthAuthorizePath = "/mcp/oauth/authorize"
	finderOAuthRegisterPath  = "/mcp/oauth/register"
	finderOAuthTokenPath     = "/mcp/oauth/token"
	finderOAuthRevokePath    = "/mcp/oauth/revoke"
)

func registerFinderMCPOAuthRoutes(router *http.ServeMux, enabled bool) {
	for _, route := range []struct {
		path, methods string
		handler       http.HandlerFunc
	}{
		{finderOAuthDiscoveryPath, "GET, HEAD", finderOAuthMetadata},
		{finderOAuthAuthorizePath, "GET, POST", finderOAuthAuthorize},
		{finderOAuthRegisterPath, "POST", finderOAuthRegister},
		{finderOAuthTokenPath, "POST", finderOAuthToken},
		{finderOAuthRevokePath, "POST", finderOAuthRevoke},
	} {
		router.HandleFunc(route.path, func(w http.ResponseWriter, r *http.Request) {
			if !enabled {
				http.NotFound(w, r)
				return
			}
			if !mcpSecureEndpoint(w, r) {
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Pragma", "no-cache")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			if !slices.Contains(strings.Split(route.methods, ", "), r.Method) {
				w.Header().Set("Allow", route.methods)
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			route.handler(w, r)
		})
	}
}

func finderOAuthMetadata(w http.ResponseWriter, r *http.Request) {
	issuer := settings.Config.MCP.AuthorizationIssuer()
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Del("Pragma")
	mcpWriteJSON(w, http.StatusOK, map[string]any{
		"issuer":                 issuer,
		"authorization_endpoint": issuer + finderOAuthAuthorizePath,
		"token_endpoint":         issuer + finderOAuthTokenPath,
		"registration_endpoint":  issuer + finderOAuthRegisterPath,
		"revocation_endpoint":    issuer + finderOAuthRevokePath,
		"authorization_response_iss_parameter_supported": true,
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"revocation_endpoint_auth_methods_supported":     []string{"none"},
		"code_challenge_methods_supported":               []string{"S256"},
		"scopes_supported":                               mcpScopes,
	})
}

func finderOAuthRegister(w http.ResponseWriter, r *http.Request) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || len(r.Header.Values("Authorization")) != 0 {
		finderOAuthError(w, http.StatusBadRequest, "invalid_client_metadata")
		return
	}
	var input struct {
		Name         string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
		Grants       []string `json:"grant_types"`
		Responses    []string `json:"response_types"`
		AuthMethod   string   `json:"token_endpoint_auth_method"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	if err = decoder.Decode(&input); err != nil || decoder.Decode(new(any)) != io.EOF {
		finderOAuthError(w, http.StatusBadRequest, "invalid_client_metadata")
		return
	}
	if len(input.RedirectURIs) == 0 || len(input.RedirectURIs) > 5 {
		finderOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri")
		return
	}
	for i, raw := range input.RedirectURIs {
		if _, ok := finderOAuthRedirectURI(raw); !ok || slices.Contains(input.RedirectURIs[:i], raw) {
			finderOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri")
			return
		}
	}
	if input.AuthMethod != "" && input.AuthMethod != "none" ||
		input.Responses != nil && !slices.Equal(input.Responses, []string{"code"}) {
		finderOAuthError(w, http.StatusBadRequest, "invalid_client_metadata")
		return
	}
	grants := []string{"authorization_code"}
	refresh := slices.Contains(input.Grants, "refresh_token")
	if refresh {
		grants = append(grants, "refresh_token")
	}
	slices.Sort(input.Grants)
	if input.Grants != nil && !slices.Equal(input.Grants, grants) {
		finderOAuthError(w, http.StatusBadRequest, "invalid_client_metadata")
		return
	}
	name := strings.TrimSpace(input.Name)
	if len(name) > 100 || !utf8.ValidString(name) || strings.ContainsRune(name, unicode.ReplacementChar) ||
		strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) {
		finderOAuthError(w, http.StatusBadRequest, "invalid_client_metadata")
		return
	}
	if name == "" {
		name = "未命名客戶端"
	}

	// Group IPv6 clients by subnet so per-peer limits survive address rotation.
	peer := "unknown"
	if addr, err := netip.ParseAddr(GetRemoteIP(r)); err == nil {
		addr = addr.Unmap().WithZone("")
		peer = addr.String()
		if addr.Is6() {
			peer = netip.PrefixFrom(addr, 64).Masked().String()
		}
	}
	peerDigest := sha256.Sum256([]byte(peer))
	client, err := state.RegisterFinderMCPOAuthClient(r.Context(), state.FinderMCPOAuthClient{
		Name: name, RedirectURIs: input.RedirectURIs, Refresh: refresh,
	}, base64.RawURLEncoding.EncodeToString(peerDigest[:]))
	if errors.Is(err, state.ErrFinderMCPOAuthLimit) {
		w.Header().Set("Retry-After", "3600")
		finderOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable")
		return
	}
	if err != nil {
		finderOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	mcpWriteJSON(w, http.StatusCreated, map[string]any{
		"client_id": client.ID, "client_name": client.Name, "redirect_uris": client.RedirectURIs,
		"client_id_issued_at": client.CreatedAt.Unix(), "grant_types": grants,
		"response_types": []string{"code"}, "token_endpoint_auth_method": "none",
	})
}

func finderOAuthRedirectURI(raw string) (*url.URL, bool) {
	if raw == "" || len(raw) > 1024 || strings.ContainsAny(raw, "#\\") ||
		strings.ContainsFunc(raw, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return nil, false
	}
	if strings.HasPrefix(u.Host, "[") {
		ip, err := netip.ParseAddr(u.Hostname())
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return nil, false
		}
	}
	port := u.Port()
	if port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 || strconv.FormatUint(number, 10) != port {
			return nil, false
		}
	}
	switch u.Scheme {
	case "https":
		if !finderOAuthRedirectHost(u.Hostname()) {
			return nil, false
		}
	case "http":
		if port == "" || u.Hostname() != "127.0.0.1" && u.Hostname() != "::1" {
			return nil, false
		}
	default:
		return nil, false
	}
	if strings.ContainsFunc(u.Path, unicode.IsControl) || strings.Contains(u.Path, "\\") {
		return nil, false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, false
	}
	for _, field := range []string{"code", "state", "iss", "error", "error_description", "error_uri"} {
		if query.Has(field) {
			return nil, false
		}
	}
	return u, true
}

func finderOAuthRedirectHost(host string) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == ""
	}
	labels := strings.Split(host, ".")
	if len(host) > 253 || !strings.ContainsFunc(labels[len(labels)-1], unicode.IsLetter) {
		return false
	}
	// WHATWG browsers also treat hexadecimal suffixes as IPv4 components.
	last := strings.ToLower(labels[len(labels)-1])
	if strings.HasPrefix(last, "0x") {
		return false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' ||
			strings.ContainsFunc(label, func(r rune) bool {
				return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-')
			}) {
			return false
		}
	}
	return true
}

func finderOAuthError(w http.ResponseWriter, status int, code string) {
	mcpWriteJSON(w, status, map[string]string{"error": code})
}

func finderOAuthForm(w http.ResponseWriter, r *http.Request, fields ...string) (url.Values, bool) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/x-www-form-urlencoded" || r.URL.RawQuery != "" || r.URL.ForceQuery {
		return nil, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8192))
	if err != nil {
		return nil, false
	}
	values, err := url.ParseQuery(string(body))
	return values, err == nil && finderOAuthSingleValues(values, fields...)
}

func finderOAuthSingleValues(values url.Values, fields ...string) bool {
	for _, field := range fields {
		if len(values[field]) > 1 {
			return false
		}
	}
	return true
}

func finderOAuthScopes(raw string) ([]string, bool) {
	if len(raw) > 256 {
		return nil, false
	}
	out := strings.Split(raw, " ")
	for i, scope := range out {
		if !slices.Contains(mcpScopes, MCPScope(scope)) || slices.Contains(out[:i], scope) {
			return nil, false
		}
	}
	return out, true
}

func finderOAuthToken(w http.ResponseWriter, r *http.Request) {
	if settings.Config.Auth.Methods.NoAuth {
		finderOAuthError(w, http.StatusForbidden, "access_denied")
		return
	}
	form, ok := finderOAuthForm(w, r, "grant_type", "client_id", "client_secret", "resource", "code", "redirect_uri",
		"code_verifier", "refresh_token", "scope")
	if !ok {
		finderOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if len(r.Header.Values("Authorization")) != 0 || form.Has("client_secret") {
		finderOAuthError(w, http.StatusBadRequest, "invalid_client")
		return
	}
	resource := settings.Config.MCP.ResourceURL
	if form.Get("resource") != resource {
		finderOAuthError(w, http.StatusBadRequest, "invalid_target")
		return
	}
	client, err := state.LoadFinderMCPOAuthClient(r.Context(), form.Get("client_id"))
	if err != nil {
		if errors.Is(err, state.ErrFinderMCPOAuthInvalid) {
			finderOAuthError(w, http.StatusBadRequest, "invalid_client")
		} else {
			finderOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		}
		return
	}

	var tokens state.FinderMCPOAuthTokens
	switch form.Get("grant_type") {
	case "authorization_code":
		verifier := form.Get("code_verifier")
		redirect := form.Get("redirect_uri")
		if !finderOAuthVerifier(verifier) || !slices.Contains(client.RedirectURIs, redirect) {
			finderOAuthError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
		digest := sha256.Sum256([]byte(verifier))
		tokens, err = state.ExchangeFinderMCPOAuthCode(r.Context(), client, form.Get("code"), redirect, resource,
			base64.RawURLEncoding.EncodeToString(digest[:]))
	case "refresh_token":
		if !client.Refresh {
			finderOAuthError(w, http.StatusBadRequest, "unauthorized_client")
			return
		}
		var scopes []string
		if form.Has("scope") {
			scopes, ok = finderOAuthScopes(form.Get("scope"))
			if !ok {
				finderOAuthError(w, http.StatusBadRequest, "invalid_scope")
				return
			}
		}
		tokens, err = state.RotateFinderMCPOAuthRefresh(r.Context(), client.ID, form.Get("refresh_token"), resource, scopes)
	case "":
		finderOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	default:
		finderOAuthError(w, http.StatusBadRequest, "unsupported_grant_type")
		return
	}
	switch {
	case errors.Is(err, state.ErrFinderMCPOAuthInvalid):
		finderOAuthError(w, http.StatusBadRequest, "invalid_grant")
	case errors.Is(err, state.ErrFinderMCPOAuthScope):
		finderOAuthError(w, http.StatusBadRequest, "invalid_scope")
	case err != nil:
		finderOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
	default:
		user, err := state.FinderMCPUser(tokens.UserID)
		if err != nil || user.ID == 0 || user.Username == "" || user.Username == users.AnonymousUserName || user.RequirePasswordChange {
			_, _ = state.RevokeFinderMCPOAuthGrant(r.Context(), tokens.UserID, tokens.GrantID)
			finderOAuthError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
		mcpWriteJSON(w, http.StatusOK, tokens)
	}
}

func finderOAuthVerifier(value string) bool {
	return len(value) >= 43 && len(value) <= 128 && !strings.ContainsFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-._~", r))
	})
}

func finderOAuthRevoke(w http.ResponseWriter, r *http.Request) {
	form, ok := finderOAuthForm(w, r, "client_id", "client_secret", "token", "token_type_hint", "resource")
	if !ok || form.Get("token") == "" {
		finderOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if len(r.Header.Values("Authorization")) != 0 || form.Get("client_id") == "" || form.Has("client_secret") {
		finderOAuthError(w, http.StatusBadRequest, "invalid_client")
		return
	}
	resource := settings.Config.MCP.ResourceURL
	if form.Has("resource") && form.Get("resource") != resource {
		finderOAuthError(w, http.StatusBadRequest, "invalid_target")
		return
	}
	if err := state.RevokeFinderMCPOAuthToken(r.Context(), form.Get("client_id"), form.Get("token"), resource); err != nil {
		finderOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	w.WriteHeader(http.StatusOK)
}

package web

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

var finderOAuthConsentTemplate = template.Must(template.New("finder-oauth-consent").Parse(`<!doctype html>
<html lang="zh-Hant-HK">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>授權連接 Finder</title>
<style>
:root{color-scheme:light dark}body{font:1rem system-ui;margin:3rem auto;padding:0 1rem;max-width:40rem;overflow-wrap:anywhere}
h1{font-size:1.6rem}dt{font-weight:650}dd{margin:.15rem 0 .85rem}li{margin:.4rem 0}
form{display:flex;gap:.75rem;flex-wrap:wrap;margin-top:1.5rem}button{font:inherit;padding:.55rem .9rem}
</style></head>
<body><main>
<h1>授權連接 Finder</h1>
<p>客戶端申報嘅名稱係 <strong>{{.ClientName}}</strong>。請確認你認得以下回跳網址。</p>
<dl><dt>Finder 帳戶</dt><dd>{{.Username}}</dd>
<dt>客戶端 ID</dt><dd><code>{{.ClientID}}</code></dd>
<dt>回跳主機</dt><dd><code>{{.RedirectHost}}</code></dd>
<dt>完整回跳網址</dt><dd><code>{{.RedirectURI}}</code></dd></dl>
<h2>要求嘅操作</h2>
<p>客戶端只能喺你嘅 Finder 帳戶目前可存取嘅位置執行已授權操作。</p>
<ul>{{range .Scopes}}<li>{{.Label}} <code>{{.Value}}</code></li>{{end}}</ul>
<form method="post" action="/mcp/oauth/authorize">
<input type="hidden" name="request_id" value="{{.RequestID}}">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<button type="submit" name="decision" value="deny">拒絕</button>
<button type="submit" name="decision" value="approve">同意授權</button>
</form>
</main></body></html>`))

type finderOAuthConsentScope struct {
	Value, Label string
}

var finderOAuthScopeLabels = map[string]string{
	"finder:read":     "查看及讀取檔案",
	"finder:create":   "建立資料夾同檔案",
	"finder:modify":   "修改及移動檔案",
	"finder:delete":   "將檔案移去回收筒",
	"finder:share":    "建立及管理分享",
	"finder:revoke":   "撤銷分享",
	"finder:download": "簽發下載連結",
	"finder:purge":    "永久清理回收筒",
	"finder:admin":    "執行管理操作",
}

func finderOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	if settings.Config.Auth.Methods.NoAuth {
		http.Error(w, "Finder OAuth 需要登入 Finder 帳戶。", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodPost {
		finderOAuthConsent(w, r)
		return
	}
	finderOAuthAuthorizeRequest(w, r)
}

func finderOAuthAuthorizeRequest(w http.ResponseWriter, r *http.Request) {
	if len(r.URL.RawQuery) > 4096 {
		finderOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	fields := []string{"client_id", "redirect_uri", "response_type", "response_mode", "code_challenge",
		"code_challenge_method", "resource", "scope", "state"}
	if err != nil || !finderOAuthSingleValues(query, fields...) {
		finderOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if len(r.Header.Values("Authorization")) != 0 || query.Has("auth") || query.Has("jwt") ||
		len(query.Get("state")) > 512 || strings.ContainsFunc(query.Get("state"), unicode.IsControl) {
		finderOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	client, err := state.LoadFinderMCPOAuthClient(r.Context(), query.Get("client_id"))
	if errors.Is(err, state.ErrFinderMCPOAuthInvalid) {
		finderOAuthError(w, http.StatusBadRequest, "invalid_client")
		return
	}
	if err != nil {
		finderOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	redirect := query.Get("redirect_uri")
	callback, valid := finderOAuthRedirectURI(redirect)
	if !valid || !slices.Contains(client.RedirectURIs, redirect) {
		finderOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	req := state.FinderMCPOAuthRequest{
		ClientID: client.ID, RedirectURI: redirect, Resource: query.Get("resource"),
		Challenge: query.Get("code_challenge"), State: query.Get("state"),
	}
	if query.Get("response_type") != "code" {
		finderOAuthCallback(w, r, req, "error", "unsupported_response_type")
		return
	}
	if req.Resource != settings.Config.MCP.ResourceURL {
		finderOAuthCallback(w, r, req, "error", "invalid_target")
		return
	}
	if mode := query.Get("response_mode"); mode != "" && mode != "query" {
		finderOAuthCallback(w, r, req, "error", "invalid_request")
		return
	}
	challengeBytes, err := base64.RawURLEncoding.Strict().DecodeString(req.Challenge)
	if query.Get("code_challenge_method") != "S256" || len(req.Challenge) != 43 || err != nil || len(challengeBytes) != sha256.Size {
		finderOAuthCallback(w, r, req, "error", "invalid_request")
		return
	}
	scope := query.Get("scope")
	if !query.Has("scope") {
		scope = string(mcpInitialScope)
	}
	req.Scopes, valid = finderOAuthScopes(scope)
	if !valid {
		finderOAuthCallback(w, r, req, "error", "invalid_scope")
		return
	}

	user := finderMCPLocalBrowserUser(r)
	if user == nil {
		returnQuery := url.Values{}
		for _, field := range fields {
			if query.Has(field) {
				returnQuery.Set(field, query.Get(field))
			}
		}
		target := finderOAuthAuthorizePath + "?" + returnQuery.Encode()
		login := &url.URL{Path: settings.Config.Http.BaseURL, RawQuery: url.Values{"mcpOAuthReturn": {target}}.Encode()}
		if login.Path == "" {
			login.Path = "/"
		}
		http.Redirect(w, r, login.String(), http.StatusSeeOther)
		return
	}
	req.UserID = user.ID
	session, _ := r.Cookie(sessionCookieName)
	id, err := state.BeginFinderMCPOAuthConsent(r.Context(), req, session.Value)
	if err != nil {
		finderOAuthCallback(w, r, req, "error", "temporarily_unavailable")
		return
	}
	scopes := make([]finderOAuthConsentScope, 0, len(req.Scopes))
	for _, scope := range req.Scopes {
		scopes = append(scopes, finderOAuthConsentScope{scope, finderOAuthScopeLabels[scope]})
	}
	// Some browsers also apply form-action to the form's redirect chain.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'self' "+callback.Scheme+"://"+callback.Host)
	// Chromium suppresses Origin for form navigation from a no-referrer page.
	// Keep same-origin Origin checks while withholding the URL from callbacks.
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = finderOAuthConsentTemplate.Execute(w, struct {
		RequestID, CSRF, ClientName, ClientID, Username, RedirectHost, RedirectURI string
		Scopes                                                                     []finderOAuthConsentScope
	}{id, finderOAuthCSRF(session.Value, id), client.Name, client.ID, user.Username, callback.Host, redirect, scopes})
}

func finderOAuthConsent(w http.ResponseWriter, r *http.Request) {
	if len(r.Header.Values("Origin")) != 1 ||
		slices.ContainsFunc(r.Header.Values("Sec-Fetch-Site"), func(site string) bool {
			return site == "cross-site" || site == "same-site"
		}) {
		finderOAuthError(w, http.StatusForbidden, "access_denied")
		return
	}
	user := finderMCPLocalBrowserUser(r)
	form, ok := finderOAuthForm(w, r, "request_id", "csrf", "decision")
	if !ok || user == nil {
		finderOAuthError(w, http.StatusForbidden, "access_denied")
		return
	}
	session, _ := r.Cookie(sessionCookieName)
	id, decision := form.Get("request_id"), form.Get("decision")
	if id == "" || !hmac.Equal([]byte(form.Get("csrf")), []byte(finderOAuthCSRF(session.Value, id))) {
		finderOAuthError(w, http.StatusForbidden, "access_denied")
		return
	}
	if decision != "approve" && decision != "deny" {
		finderOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	req, code, err := state.FinishFinderMCPOAuthConsent(r.Context(), id, user.ID, session.Value,
		settings.Config.MCP.ResourceURL, decision == "approve")
	switch {
	case errors.Is(err, state.ErrFinderMCPOAuthInvalid):
		finderOAuthError(w, http.StatusBadRequest, "invalid_request")
	case err != nil:
		finderOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
	case decision == "deny":
		finderOAuthCallback(w, r, req, "error", "access_denied")
	default:
		finderOAuthCallback(w, r, req, "code", code)
	}
}

func finderOAuthCSRF(session, id string) string {
	mac := hmac.New(sha256.New, []byte(session))
	mac.Write([]byte("finder-mcp-oauth-consent\x00" + id))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func finderOAuthCallback(w http.ResponseWriter, r *http.Request, req state.FinderMCPOAuthRequest, key, value string) {
	params := url.Values{key: {value}, "iss": {settings.Config.MCP.AuthorizationIssuer()}}
	if req.State != "" {
		params.Set("state", req.State)
	}
	separator := "?"
	if _, query, hasQuery := strings.Cut(req.RedirectURI, "?"); hasQuery {
		separator = ""
		if query != "" {
			separator = "&"
		}
	}
	http.Redirect(w, r, req.RedirectURI+separator+params.Encode(), http.StatusSeeOther)
}

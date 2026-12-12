package app

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"finder.local/backend/internal/store"
)

var mcpConsentPage = template.Must(template.New("mcp OAuth consent").Parse(`<!doctype html>
<html lang="zh-Hant">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>授權連接 Finder</title>
<main>
<h1>授權連接 Finder</h1>
<dl>
<dt>Finder 帳戶</dt><dd>{{.Username}}</dd>
<dt>客戶端名稱</dt><dd>{{.ClientName}}</dd>
<dt>客戶端 ID</dt><dd><code>{{.ClientID}}</code></dd>
<dt>回跳主機</dt><dd><code>{{.RedirectHost}}</code></dd>
<dt>完整回跳網址</dt><dd><code>{{.RedirectURI}}</code></dd>
</dl>
<h2>要求授權的操作</h2>
<ul>{{range .Scopes}}<li><code>{{.}}</code></li>{{end}}</ul>
<form method="post" action="/mcp/oauth/authorize">
<input type="hidden" name="request_id" value="{{.ID}}">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<button type="submit" name="decision" value="approve">同意授權</button>
<button type="submit" name="decision" value="deny">拒絕</button>
</form>
</main>
</html>`))

type mcpPendingConsent struct {
	ClientID, RedirectURI, Scope, Challenge, State string
}

func (a *App) mcpConsentSession(r *http.Request) (session, error) {
	if len(r.Header.Values("Authorization")) != 0 {
		return session{}, errUnauthorized
	}
	s, err := a.cookieSession(r, mainCookie, 0)
	if err == nil && (audience(s.Claims.Audience) != webAudience || s.User.ChangeRequired) {
		return session{}, errUnauthorized
	}
	return s, err
}

func (a *App) mcpConsentCSRF(id, sessionDigest string) string {
	mac := hmac.New(sha256.New, a.key)
	mac.Write([]byte("finder/mcp/oauth/consent\x00" + id + "\x00" + sessionDigest))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// Browser form navigation under no-referrer may send an opaque Origin.
// Only accept that Origin with explicit same-origin Fetch Metadata. Callers
// must also require a browser session and verify their own bound CSRF token.
func (a *App) mcpBrowserFormOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	sites := r.Header.Values("Sec-Fetch-Site")
	if len(origins) != 1 || len(sites) > 1 {
		return false
	}
	if origins[0] == "null" {
		return len(sites) == 1 && sites[0] == "same-origin"
	}
	return (len(sites) == 0 || sites[0] == "same-origin") && a.acceptOrigin(r, true)
}

func (a *App) mcpOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	if !a.mcpOAuthStart(w, r, "authorize") {
		return
	}
	if len(r.URL.RawQuery) > 8192 {
		a.mcpOAuthFailure(w, mcpInvalidRequest)
		return
	}
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || !mcpSingleValues(params) || params.Get("response_type") != "code" ||
		params.Get("response_mode") != "" && params.Get("response_mode") != "query" ||
		params.Get("code_challenge_method") != "S256" || !mcpOpaqueValid(params.Get("code_challenge"), "") ||
		len(params.Get("state")) > 1024 {
		a.mcpOAuthFailure(w, mcpInvalidRequest)
		return
	}
	if params.Get("resource") != a.cfg.MCP.ResourceURL {
		a.mcpOAuthFailure(w, mcpInvalidTarget)
		return
	}
	scope := params.Get("scope")
	if scope == "" {
		scope = "finder:read"
	}
	scopes, ok := mcpScopeSet(scope)
	if !ok {
		a.mcpOAuthFailure(w, mcpInvalidScope)
		return
	}
	ctx := r.Context()
	client, err := a.mcpLoadClient(ctx, a.db.Reader, params.Get("client_id"))
	if err != nil {
		a.mcpOAuthFailure(w, err)
		return
	}
	redirect := params.Get("redirect_uri")
	if !slices.Contains(client.Redirects, redirect) {
		a.mcpOAuthFailure(w, mcpOAuthError("invalid_redirect_uri"))
		return
	}
	s, err := a.mcpConsentSession(r)
	if errors.Is(err, errUnauthorized) {
		if len(r.Header.Values("Authorization")) != 0 {
			a.mcpOAuthFailure(w, mcpAccessDenied)
			return
		}
		returnPath := mcpAuthorizePath + "?" + r.URL.RawQuery
		target := a.cfg.BaseURL + "?" + (url.Values{"mcpOAuthReturn": {returnPath}}).Encode()
		http.Redirect(w, r, target, http.StatusSeeOther)
		return
	}
	if err != nil {
		a.mcpOAuthFailure(w, err)
		return
	}
	if scopes["finder:admin"] && !s.User.Admin {
		a.mcpOAuthFailure(w, mcpAccessDenied)
		return
	}
	id := mcpOpaque("fmreq_")
	ordered := mcpOrderedScopes(scopes)
	err = store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		if err := a.guardSession(ctx, tx, s); err != nil {
			return err
		}
		now := a.clock()
		if _, err := tx.ExecContext(ctx, "DELETE FROM mcp_oauth_consents WHERE expires_at<=?", now.Unix()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO mcp_oauth_consents
(id,user_id,session_digest,client_id,redirect_uri,audience,scopes,challenge,state,expires_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
			id, s.User.UserID, s.Digest, client.ID, redirect, a.cfg.MCP.ResourceURL, strings.Join(ordered, " "),
			params.Get("code_challenge"), params.Get("state"), now.Add(mcpConsentLife).Unix())
		return err
	})
	if err != nil {
		a.mcpOAuthFailure(w, err)
		return
	}
	uri, _ := url.Parse(redirect) // Already validated at client registration.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
	data := struct {
		ID, CSRF, Username, ClientName, ClientID, RedirectHost, RedirectURI string
		Scopes                                                              []string
	}{id, a.mcpConsentCSRF(id, s.Digest), s.User.Username, client.Name, client.ID, uri.Host, redirect, ordered}
	if err := mcpConsentPage.Execute(w, data); err != nil {
		a.log.Printf("MCP OAuth consent response could not be written: %v", err)
	}
}

func (a *App) mcpOAuthConsent(w http.ResponseWriter, r *http.Request) {
	if !a.mcpOAuthStart(w, r, "consent") {
		return
	}
	if !a.mcpBrowserFormOrigin(r) {
		a.mcpOAuthFailure(w, mcpAccessDenied)
		return
	}
	s, err := a.mcpConsentSession(r)
	if err != nil {
		a.mcpOAuthFailure(w, err)
		return
	}
	form, err := mcpOAuthForm(w, r)
	if err != nil {
		a.mcpOAuthFailure(w, err)
		return
	}
	id, decision := form.Get("request_id"), form.Get("decision")
	if !mcpOpaqueValid(id, "fmreq_") || decision != "approve" && decision != "deny" {
		a.mcpOAuthFailure(w, mcpInvalidRequest)
		return
	}
	if !hmac.Equal([]byte(form.Get("csrf")), []byte(a.mcpConsentCSRF(id, s.Digest))) {
		a.mcpOAuthFailure(w, mcpAccessDenied)
		return
	}
	var pending mcpPendingConsent
	var code string
	ctx := r.Context()
	err = store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		if err := a.guardSession(ctx, tx, s); err != nil {
			return err
		}
		now := a.clock()
		err := tx.QueryRowContext(ctx, `DELETE FROM mcp_oauth_consents
WHERE id=? AND user_id=? AND session_digest=? AND audience=? AND expires_at>?
RETURNING client_id,redirect_uri,scopes,challenge,state`, id, s.User.UserID, s.Digest, a.cfg.MCP.ResourceURL, now.Unix()).
			Scan(&pending.ClientID, &pending.RedirectURI, &pending.Scope, &pending.Challenge, &pending.State)
		if errors.Is(err, sql.ErrNoRows) {
			return mcpInvalidRequest
		}
		if err != nil || decision == "deny" {
			return err
		}
		if _, err := a.mcpLoadClient(ctx, tx, pending.ClientID); err != nil {
			return err
		}
		scopes, _ := mcpScopeSet(pending.Scope)
		if scopes["finder:admin"] && !s.User.Admin {
			return mcpAccessDenied
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM mcp_oauth_codes WHERE expires_at<=?", now.Unix()); err != nil {
			return err
		}
		code = mcpOpaque("fmcode_")
		_, err = tx.ExecContext(ctx, `INSERT INTO mcp_oauth_codes
(digest,user_id,client_id,redirect_uri,audience,scopes,challenge,expires_at) VALUES(?,?,?,?,?,?,?,?)`,
			digest([]byte(code)), s.User.UserID, pending.ClientID, pending.RedirectURI, a.cfg.MCP.ResourceURL,
			pending.Scope, pending.Challenge, now.Add(mcpCodeLife).Unix())
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE mcp_oauth_clients SET approved_at=? WHERE id=?", now.Unix(), pending.ClientID)
		return err
	})
	if err != nil {
		a.mcpOAuthFailure(w, err)
		return
	}
	redirect, _ := url.Parse(pending.RedirectURI)
	query := redirect.Query()
	for _, key := range []string{"code", "error", "error_description", "error_uri", "state", "iss"} {
		query.Del(key)
	}
	if code != "" {
		query.Set("code", code)
	} else {
		query.Set("error", string(mcpAccessDenied))
	}
	if pending.State != "" {
		query.Set("state", pending.State)
	}
	query.Set("iss", a.mcpIssuer())
	redirect.RawQuery = query.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusSeeOther)
}

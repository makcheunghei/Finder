package web

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"html/template"
	"net/http"
	"strings"

	"github.com/golang-jwt/jwt/v4"
	"github.com/gtsteffaniak/filebrowser/backend/internal/auth"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
)

const finderMCPPurgePath = "/finder/mcp/purge-confirmation/"
const finderMCPPurgePublicPath = "/api" + finderMCPPurgePath

func registerFinderMCPPurgeRoutes(api *http.ServeMux) {
	api.HandleFunc("GET "+finderMCPPurgePath+"{id}", withUser(finderMCPPurgePage))
	api.HandleFunc("POST "+finderMCPPurgePath+"{id}", withUser(finderMCPPurgePage))
}

var finderMCPPurgeTemplate = template.Must(template.New("purge").Parse(`<!doctype html>
<html lang="zh-Hant-HK">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Finder 永久清理確認</title>
<style>body{font:1rem system-ui;margin:3rem auto;max-width:38rem;padding:0 1rem;color-scheme:light dark}
li{margin:.65rem 0;overflow-wrap:anywhere}button{font:inherit;padding:.55rem .9rem}code{overflow-wrap:anywhere}</style></head>
<body><main><h1>Finder 永久清理確認</h1>
{{if .Approved}}<p>已確認。請將確認識別碼交畀提出要求嘅 MCP 客戶端。</p><p><code>{{.ID}}</code></p>
{{else}}<p>核對以下回收筒項目。永久清理後無法還原。</p>
<ul>{{range .Items}}<li>{{.Source}} {{.Path}} · {{.Size}} bytes</li>{{end}}</ul>
<form method="post"><input type="hidden" name="csrf" value="{{.CSRF}}">
<button type="submit">確認永久清理</button></form>
{{end}}</main></body></html>`))

func finderMCPPurgeCSRF(session, id string) string {
	mac := hmac.New(sha256.New, []byte(session))
	mac.Write([]byte("finder-mcp-purge\x00" + id))
	return hex.EncodeToString(mac.Sum(nil))
}

func finderMCPPurgeBrowserSession(r *http.Request, d *Context) bool {
	if d.User == nil || d.User.ID == 0 || d.User.Username == users.AnonymousUserName || d.Token == "" ||
		r.Header.Get("Authorization") != "" {
		return false
	}
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value != d.Token {
		return false
	}
	var claims jwt.RegisteredClaims
	t, err := jwt.ParseWithClaims(d.Token, &claims, auth.JWTSigningKeyFunc())
	return err == nil && t.Valid && claims.ExpiresAt != nil && !claims.VerifyAudience(nativeSessionAudience, true)
}

func finderMCPPurgePage(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !finderMCPPurgeBrowserSession(r, d) {
		return http.StatusForbidden, errVerification
	}
	id := r.PathValue("id")
	approve := r.Method == http.MethodPost
	csrf := finderMCPPurgeCSRF(d.Token, id)
	if approve {
		origin := r.Header.Get("Origin")
		site := r.Header.Get("Sec-Fetch-Site")
		if origin != webAuthnRequestOrigin(r) || site == "cross-site" || site == "same-site" ||
			!strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
			return http.StatusForbidden, errVerification
		}
		r.Body = http.MaxBytesReader(w, r.Body, 2048)
		if err := r.ParseForm(); err != nil || !hmac.Equal([]byte(r.PostForm.Get("csrf")), []byte(csrf)) {
			return http.StatusForbidden, errVerification
		}
	}
	items, err := state.FinderMCPPurgeConfirmation(r.Context(), d.User, id, approve)
	if err != nil {
		return http.StatusConflict, state.ErrFinderPurgeConfirmation
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	return 0, finderMCPPurgeTemplate.Execute(w, struct {
		ID, CSRF string
		Approved bool
		Items    []state.FinderDeletePreview
	}{id, csrf, approve, items})
}

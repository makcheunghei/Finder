package app

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"finder.local/backend/internal/store"
)

const mcpAuthTestOrigin = "https://finder-auth.example.invalid"

type mcpAuthTest struct {
	t     *testing.T
	a     *App
	base  string
	clock *httpClock
}

func newMCPAuthTest(t *testing.T, base string) mcpAuthTest {
	t.Helper()
	clock := new(httpClock)
	clock.set(time.Unix(1800000000, 0))
	a, err := Open(t.Context(), Config{
		BaseURL: base, PublicURL: mcpAuthTestOrigin + base, Database: filepath.Join(t.TempDir(), "finder.sqlite"),
		MCP: MCPConfig{Enabled: true}, BootstrapAdmin: BootstrapAdmin{Username: "admin", PasswordEnv: "FIXTURE_PASSWORD"},
	}, Dependencies{Now: clock.now, LookupEnv: func(name string) (string, bool) {
		return sessionFixturePassword, name == "FIXTURE_PASSWORD"
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	_, err = a.db.Writer.ExecContext(t.Context(), `INSERT INTO users(id,username,password_hash)
SELECT '2','另一帳戶',password_hash FROM users WHERE id='1'`)
	if err != nil {
		t.Fatal(err)
	}
	return mcpAuthTest{t: t, a: a, base: base, clock: clock}
}

func (f mcpAuthTest) call(method, path string, body any, headers map[string]string, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
	f.t.Helper()
	var data, contentType string
	switch value := body.(type) {
	case nil:
	case url.Values:
		data, contentType = value.Encode(), "application/x-www-form-urlencoded"
	default:
		encoded, err := json.Marshal(value)
		if err != nil {
			f.t.Fatal(err)
		}
		data, contentType = string(encoded), "application/json"
	}
	r := httptest.NewRequestWithContext(f.t.Context(), method, mcpAuthTestOrigin+path, strings.NewReader(data))
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	if w.Code != want {
		f.t.Fatalf("%s %s returned %d, want %d: %s", method, r.URL.Path, w.Code, want, w.Body)
	}
	return w
}

func (f mcpAuthTest) login(name, sessionType string) *httptest.ResponseRecorder {
	f.t.Helper()
	status := http.StatusOK
	if sessionType == "finder-web" {
		status = http.StatusNoContent
	}
	return f.call("POST", f.base+"api/auth/login?"+(url.Values{
		"username": {name}, "session": {sessionType},
	}).Encode(), nil, map[string]string{"X-Password": url.PathEscape(sessionFixturePassword)}, nil, status)
}

func (f mcpAuthTest) webSession(name string) *http.Cookie {
	f.t.Helper()
	for _, cookie := range f.login(name, "finder-web").Result().Cookies() {
		if cookie.Name == mainCookie {
			return cookie
		}
	}
	f.t.Fatal("missing Finder Web session cookie")
	return nil
}

type mcpAuthTestPAT struct {
	Token      string               `json:"token"`
	Credential mcpAccountCredential `json:"credential"`
}

func (f mcpAuthTest) grant(raw, wantID string) mcpGrant {
	f.t.Helper()
	grant, err := f.a.mcpBearer(f.t.Context(), raw)
	if err != nil || grant.ID != wantID {
		f.t.Fatalf("unexpected bearer result: %v, %v", grant, err)
	}
	return grant
}

func TestMCPAuthPATManagement(t *testing.T) {
	for _, base := range []string{"/", "/finder/"} {
		t.Run(base, func(t *testing.T) {
			f := newMCPAuthTest(t, base)
			route := base + "api/finder/mcp/tokens"
			cookie := f.webSession("admin")
			member := "另一帳戶"
			native := f.login(member, "native").Body.String()
			nativeHeaders := map[string]string{"Origin": mcpAuthTestOrigin, "Authorization": "Bearer " + native, "X-Finder-Username": url.PathEscape(member)}
			adminHeaders := map[string]string{"Origin": mcpAuthTestOrigin, "X-Finder-Username": "admin"}
			input := map[string]any{"name": "Fixture PAT"}
			f.call("POST", route, input, nil, cookie, http.StatusBadRequest)
			f.call("POST", route, input, adminHeaders, f.webSession(member), http.StatusConflict)
			f.call("POST", route, input, map[string]string{"Origin": "https://other.invalid", "X-Finder-Username": "admin"}, cookie, http.StatusForbidden)
			f.call("GET", route, nil, nil, &http.Cookie{Name: mainCookie, Value: native}, http.StatusUnauthorized)
			f.call("GET", route, nil, map[string]string{"Authorization": "Bearer " + cookie.Value}, nil, http.StatusUnauthorized)
			f.call("POST", route, map[string]any{"name": "no admin", "extra_scopes": []string{"finder:admin"}}, nativeHeaders, nil, http.StatusForbidden)
			pat := adminTestJSON[mcpAuthTestPAT](t, f.call("POST", route, input, adminHeaders, cookie, http.StatusCreated))
			if pat.Token == "" || pat.Credential.ExpiresAt.Sub(pat.Credential.CreatedAt) != 14*24*time.Hour ||
				!slices.Equal(pat.Credential.Scopes, []string{"finder:read"}) {
				t.Fatal("wrong PAT defaults or creation response")
			}
			list := f.call("GET", route, nil, nil, cookie, http.StatusOK)
			listed := adminTestJSON[map[string][]mcpAccountCredential](t, list)["tokens"]
			if len(listed) != 1 || listed[0].ID != pat.Credential.ID || strings.Contains(list.Body.String(), pat.Token) {
				t.Fatal("PAT list should expose metadata only")
			}
			other := adminTestJSON[mcpAuthTestPAT](t, f.call("POST", route, map[string]any{
				"name": "Native PAT", "preset": "inherit", "expires_in_days": 7, "extra_scopes": []string{"finder:revoke"},
			}, nativeHeaders, nil, http.StatusCreated))
			otherScopes := []string{"finder:read", "finder:create", "finder:modify", "finder:delete", "finder:revoke"}
			if !slices.Equal(other.Credential.Scopes, otherScopes) || other.Credential.ExpiresAt.Sub(other.Credential.CreatedAt) != 7*24*time.Hour {
				t.Fatal("native PAT options were not preserved")
			}
			var stored string
			if err := f.a.db.Reader.QueryRowContext(t.Context(), "SELECT digest FROM mcp_credentials WHERE grant_id=?", pat.Credential.ID).Scan(&stored); err != nil ||
				stored == pat.Token || stored != digest([]byte(pat.Token)) {
				t.Fatal("PAT credential must persist only its digest")
			}
			if g := f.grant(pat.Token, pat.Credential.ID); g.Actor.Username != "admin" || !g.Scopes["finder:read"] {
				t.Fatal("PAT grant identity or scope mismatch")
			}
			f.call("DELETE", route+"/"+pat.Credential.ID, nil, nativeHeaders, nil, http.StatusNotFound)
			f.call("DELETE", base+"api/finder/mcp/oauth-grants/"+pat.Credential.ID, nil, adminHeaders, cookie, http.StatusNotFound)
			f.call("DELETE", route+"/"+pat.Credential.ID, nil, adminHeaders, cookie, http.StatusNoContent)
			if _, err := f.a.mcpBearer(t.Context(), pat.Token); !errors.Is(err, errUnauthorized) {
				t.Fatal("revoked PAT still authorized")
			}
			if _, err := f.a.mcpCurrent(t.Context(), pat.Credential.ID); !errors.Is(err, errUnauthorized) {
				t.Fatal("revoked PAT still authorized by grant ID")
			}
			f.grant(other.Token, other.Credential.ID)
			f.clock.set(f.clock.now().Add(7 * 24 * time.Hour))
			if _, err := f.a.mcpBearer(t.Context(), other.Token); !errors.Is(err, errUnauthorized) {
				t.Fatal("expired native PAT still authorized")
			}
		})
	}
}

var mcpAuthTestField = regexp.MustCompile(`name="(request_id|csrf)" value="([A-Za-z0-9_-]+)"`)

func (f mcpAuthTest) consent(client mcpOAuthClient, cookie *http.Cookie, verifier, scope string) (string, url.Values) {
	f.t.Helper()
	challenge, ok := mcpPKCEChallenge(verifier)
	if !ok {
		f.t.Fatal("invalid PKCE fixture")
	}
	path := mcpAuthorizePath + "?" + (url.Values{
		"client_id": {client.ID}, "redirect_uri": {client.Redirects[0]}, "resource": {mcpAuthTestOrigin + "/mcp"},
		"response_type": {"code"}, "code_challenge_method": {"S256"}, "code_challenge": {challenge},
		"scope": {scope}, "state": {"synthetic-state"},
	}).Encode()
	anonymous := f.call("GET", path, nil, nil, nil, http.StatusSeeOther)
	redirect, err := url.Parse(anonymous.Header().Get("Location"))
	if err != nil || redirect.Path != f.base || redirect.Query().Get("mcpOAuthReturn") != path {
		f.t.Fatal("login return path does not preserve the mounted Finder flow")
	}
	page := f.call("GET", path, nil, nil, cookie, http.StatusOK)
	if page.Header().Get("Referrer-Policy") != "no-referrer" || !strings.Contains(page.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") ||
		!strings.Contains(page.Body.String(), client.Name) || !strings.Contains(page.Body.String(), client.Redirects[0]) {
		f.t.Fatal("consent identity is incomplete or response protection is missing")
	}
	form := url.Values{"decision": {"approve"}}
	for _, fields := range mcpAuthTestField.FindAllStringSubmatch(page.Body.String(), -1) {
		form.Set(fields[1], fields[2])
	}
	if len(form) != 3 {
		f.t.Fatal("missing consent fields")
	}
	return path, form
}

func (f mcpAuthTest) register() mcpOAuthClient {
	f.t.Helper()
	return adminTestJSON[mcpOAuthClient](f.t, f.call("POST", mcpRegisterPath, map[string]any{
		"client_name": "Synthetic MCP Client", "redirect_uris": []string{"http://127.0.0.1:43210/callback?existing=1"},
		"grant_types": []string{"authorization_code", "refresh_token"},
	}, nil, nil, http.StatusCreated))
}

func TestMCPAuthOAuthRotationAndRevocation(t *testing.T) {
	f := newMCPAuthTest(t, "/finder/")
	cookie := f.webSession("admin")
	memberCookie := f.webSession("另一帳戶")
	client, other := f.register(), f.register()
	resource := mcpAuthTestOrigin + "/mcp"
	protected := adminTestJSON[struct {
		Resource string   `json:"resource"`
		Scopes   []string `json:"scopes_supported"`
	}](t, f.call("GET", mcpProtectedResource, nil, nil, nil, http.StatusOK))
	if protected.Resource != resource || !slices.Equal(protected.Scopes, []string{"finder:read"}) {
		t.Fatal("MCP discovery must direct initial clients to the read-only scope")
	}
	f.call("GET", mcpAuthMetadata, nil, nil, nil, http.StatusOK)
	verifier := strings.Repeat("a", 43)
	_, form := f.consent(client, cookie, verifier, "finder:read finder:download")
	browser := map[string]string{"Origin": "null", "Sec-Fetch-Site": "same-origin"}
	f.call("POST", mcpAuthorizePath, form, nil, cookie, http.StatusForbidden)
	f.call("POST", mcpAuthorizePath, form, map[string]string{"Origin": "null"}, cookie, http.StatusForbidden)
	f.call("POST", mcpAuthorizePath, form, map[string]string{"Origin": "null", "Sec-Fetch-Site": "cross-site"}, cookie, http.StatusForbidden)
	f.call("POST", mcpAuthorizePath, form, map[string]string{"Origin": "https://other.invalid", "Sec-Fetch-Site": "same-origin"}, cookie, http.StatusForbidden)
	f.call("POST", mcpAuthorizePath, form, browser, memberCookie, http.StatusForbidden)
	f.call("POST", mcpAuthorizePath, form, browser, nil, http.StatusForbidden)
	login := f.login("admin", "native")
	f.call("POST", mcpAuthorizePath, form, map[string]string{
		"Origin": "null", "Sec-Fetch-Site": "same-origin", "Authorization": "Bearer " + login.Body.String(),
	}, cookie, http.StatusForbidden)
	callback := f.call("POST", mcpAuthorizePath, form, browser, cookie, http.StatusSeeOther)
	f.call("POST", mcpAuthorizePath, form, browser, cookie, http.StatusBadRequest)
	redirect, err := url.Parse(callback.Header().Get("Location"))
	if err != nil || redirect.Host != "127.0.0.1:43210" || redirect.Path != "/callback" ||
		redirect.Query().Get("iss") != mcpAuthTestOrigin || redirect.Query().Get("state") != "synthetic-state" ||
		redirect.Query().Get("existing") != "1" || redirect.Query().Get("code") == "" {
		t.Fatal("unexpected OAuth consent redirect")
	}
	code := redirect.Query().Get("code")
	var rawDigest string
	if err := f.a.db.Reader.QueryRowContext(t.Context(), "SELECT digest FROM mcp_oauth_codes").Scan(&rawDigest); err != nil || rawDigest == code || rawDigest != digest([]byte(code)) {
		t.Fatal("authorization code must persist only as a digest")
	}
	exchange := url.Values{"grant_type": {"authorization_code"}, "client_id": {client.ID}, "resource": {resource},
		"redirect_uri": {client.Redirects[0]}, "code": {code}, "code_verifier": {verifier}}
	for _, test := range []struct {
		parameter, mismatched, oauthError string
	}{
		{"code_verifier", strings.Repeat("b", 43), "invalid_grant"},
		{"client_id", other.ID, "invalid_grant"},
		{"redirect_uri", strings.Replace(client.Redirects[0], "existing=1", "existing=2", 1), "invalid_grant"},
		{"resource", resource + "/wrong", "invalid_target"},
	} {
		t.Run("code bound to "+test.parameter, func(t *testing.T) {
			f := f
			f.t = t
			valid := exchange.Get(test.parameter)
			exchange.Set(test.parameter, test.mismatched)
			reply := adminTestJSON[map[string]string](t, f.call("POST", mcpTokenPath, exchange, nil, nil, http.StatusBadRequest))
			exchange.Set(test.parameter, valid)
			if reply["error"] != test.oauthError {
				t.Fatalf("OAuth error = %q, want %q", reply["error"], test.oauthError)
			}
		})
	}
	tokens := adminTestJSON[mcpOAuthTokens](t, f.call("POST", mcpTokenPath, exchange, nil, nil, http.StatusOK))
	f.call("POST", mcpTokenPath, exchange, nil, nil, http.StatusBadRequest)
	grantsPath := f.base + "api/finder/mcp/oauth-grants"
	view := f.call("GET", grantsPath, nil, nil, cookie, http.StatusOK)
	grants := adminTestJSON[map[string][]mcpAccountCredential](t, view)["grants"]
	if len(grants) != 1 || grants[0].ClientID != client.ID || strings.Contains(view.Body.String(), tokens.AccessToken) ||
		strings.Contains(view.Body.String(), tokens.RefreshToken) || tokens.ExpiresIn != 900 || grants[0].ExpiresAt.Sub(grants[0].CreatedAt) != mcpRefreshLife {
		t.Fatal("OAuth list, credentials or lifetimes are incorrect")
	}
	id := grants[0].ID
	f.grant(tokens.AccessToken, id)
	if _, err := f.a.mcpBearer(t.Context(), tokens.RefreshToken); !errors.Is(err, errUnauthorized) {
		t.Fatal("refresh token must be excluded from bearer authentication")
	}
	refresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {client.ID}, "resource": {resource},
		"refresh_token": {tokens.RefreshToken}, "scope": {"finder:admin"}}
	invalidScope := adminTestJSON[map[string]string](t, f.call("POST", mcpTokenPath, refresh, nil, nil, http.StatusBadRequest))
	if invalidScope["error"] != "invalid_scope" {
		t.Fatal("refresh scope expansion must fail")
	}
	refresh.Set("scope", "finder:read")
	fresh := adminTestJSON[mcpOAuthTokens](t, f.call("POST", mcpTokenPath, refresh, nil, nil, http.StatusOK))
	if tokens.RefreshToken == fresh.RefreshToken || tokens.AccessToken == fresh.AccessToken || fresh.Scope != "finder:read" {
		t.Fatal("refresh rotation or narrowing failed")
	}
	f.grant(fresh.AccessToken, id)
	if f.grant(tokens.AccessToken, id).Scopes["finder:download"] {
		t.Fatal("scope narrowing must update the stable grant for all credentials")
	}
	wrongClient := url.Values{"client_id": {other.ID}, "token": {fresh.RefreshToken}}
	f.call("POST", mcpRevokePath, wrongClient, nil, nil, http.StatusOK)
	f.grant(fresh.AccessToken, id)
	err = store.Write(t.Context(), f.a.db.Writer, func(tx *sql.Tx) error {
		grant, err := f.a.mcpCurrentTx(t.Context(), tx, id)
		if err == nil && (grant.Actor.Username != "admin" || grant.Scopes["finder:download"]) {
			return errors.New("transaction did not see scoped OAuth grant")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	replay := adminTestJSON[map[string]string](t, f.call("POST", mcpTokenPath, refresh, nil, nil, http.StatusBadRequest))
	if replay["error"] != "invalid_grant" {
		t.Fatal("reused refresh token must return invalid_grant")
	}
	for _, token := range []string{tokens.AccessToken, fresh.AccessToken} {
		if _, err := f.a.mcpBearer(t.Context(), token); !errors.Is(err, errUnauthorized) {
			t.Fatal("refresh reuse failed to revoke the grant")
		}
	}
	refresh.Set("refresh_token", fresh.RefreshToken)
	latest := adminTestJSON[map[string]string](t, f.call("POST", mcpTokenPath, refresh, nil, nil, http.StatusBadRequest))
	if latest["error"] != "invalid_grant" {
		t.Fatal("latest refresh token remains valid after reuse revoked the grant")
	}
	if _, err := f.a.mcpCurrent(t.Context(), id); !errors.Is(err, errUnauthorized) {
		t.Fatal("revoked OAuth grant still authorized by ID")
	}
}

func TestMCPAuthOAuthScopeAndLiveRoleFiltering(t *testing.T) {
	f := newMCPAuthTest(t, "/")
	cookie := f.webSession("admin")
	client := f.register()
	resource := mcpAuthTestOrigin + "/mcp"
	verifier := strings.Repeat("c", 43)
	path, consent := f.consent(client, cookie, verifier, "finder:read finder:admin")
	parsed, err := url.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("scope", "finder:read finder:unknown")
	parsed.RawQuery = query.Encode()
	reply := adminTestJSON[map[string]string](t, f.call("GET", parsed.String(), nil, nil, cookie, http.StatusBadRequest))
	if reply["error"] != "invalid_scope" {
		t.Fatal("unknown provider scope was accepted")
	}
	query.Set("scope", "finder:admin")
	parsed.RawQuery = query.Encode()
	f.call("GET", parsed.String(), nil, nil, f.webSession("另一帳戶"), http.StatusForbidden)
	callback := f.call("POST", mcpAuthorizePath, consent, map[string]string{"Origin": mcpAuthTestOrigin}, cookie, http.StatusSeeOther)
	redirect, err := url.Parse(callback.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	tokens := adminTestJSON[mcpOAuthTokens](t, f.call("POST", mcpTokenPath, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client.ID}, "resource": {resource},
		"redirect_uri": {client.Redirects[0]}, "code": {redirect.Query().Get("code")}, "code_verifier": {verifier},
	}, nil, nil, http.StatusOK))
	if tokens.Scope != "finder:read finder:admin" {
		t.Fatal("OAuth provider changed the approved scope ceiling")
	}
	grant, err := f.a.mcpBearer(t.Context(), tokens.AccessToken)
	if err != nil || !grant.Scopes["finder:admin"] || grant.Scopes["finder:create"] {
		t.Fatal("OAuth grant did not enforce the approved scope ceiling")
	}
	if _, err := f.a.db.Writer.ExecContext(t.Context(), "UPDATE users SET admin=0 WHERE id=?", grant.Actor.UserID); err != nil {
		t.Fatal(err)
	}
	if current := f.grant(tokens.AccessToken, grant.ID); current.Actor.Admin || current.Scopes["finder:admin"] || !current.Scopes["finder:read"] {
		t.Fatal("OAuth bearer did not intersect saved scopes with the current account role")
	}
}

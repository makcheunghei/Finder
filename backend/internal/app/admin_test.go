package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"finder.local/backend/internal/policy"
)

const (
	adminTestBase     = "/finder/api"
	adminTestRoutes   = adminTestBase + "/finder/admin"
	adminTestSelf     = adminTestBase + "/users?username=self"
	adminTestPassword = "fixture-admin +% 密碼"
	adminTestMember   = "fixture-member"
)

type adminTestClient struct {
	app    *App
	ctx    context.Context
	clock  *time.Time
	bearer string
	cookie *http.Cookie
}

func (c adminTestClient) request(t *testing.T, method, route, body, password string, want int) *httptest.ResponseRecorder {
	t.Helper()
	// A settings walkthrough spans several rate-limit windows.
	*c.clock = c.clock.Add(time.Minute)
	r := httptest.NewRequestWithContext(c.ctx, method, "http://finder.test"+route, strings.NewReader(body))
	if c.cookie != nil {
		r.AddCookie(c.cookie)
		r.Header.Set("Origin", "http://finder.test")
	}
	if c.bearer != "" {
		r.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	if password != "" {
		r.Header.Set("X-Password", url.PathEscape(password))
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	c.app.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s %s: got %d, want %d: %s", method, route, w.Code, want, w.Body.String())
	}
	return w
}

func adminTestJSON[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var result T
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func adminTestApp(t *testing.T) (*App, Config, *time.Time) {
	t.Helper()
	root := t.TempDir()
	demo, archive := filepath.Join(root, "demo", "files"), filepath.Join(root, "archive", "files")
	for _, dir := range []string{filepath.Join(demo, "first"), filepath.Join(demo, "second"), archive} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{
		BaseURL: "/finder/", PublicURL: "http://finder.test/finder/", Database: filepath.Join(root, "finder.sqlite"),
		BootstrapAdmin: BootstrapAdmin{Username: "admin", PasswordEnv: "TEST_ADMIN_PASSWORD"},
		Sources: []SourceConfig{
			{Name: "Demo", Files: demo, Trash: filepath.Join(root, "demo", "trash")},
			{Name: "Archive", Files: archive, ReadOnly: true},
		},
	}
	now := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	app, err := Open(t.Context(), cfg, Dependencies{
		Now:       func() time.Time { return now },
		LookupEnv: func(name string) (string, bool) { return adminTestPassword, name == cfg.BootstrapAdmin.PasswordEnv },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	return app, cfg, &now
}

func (c adminTestClient) login(t *testing.T, username, password, mode string) adminTestClient {
	t.Helper()
	route := adminTestBase + "/auth/login?username=" + url.QueryEscape(username) + "&session=" + mode
	if mode == "finder-web" {
		w := c.request(t, "POST", route, "", password, http.StatusNoContent)
		for _, cookie := range w.Result().Cookies() {
			if cookie.Name == mainCookie {
				c.cookie = cookie
				return c
			}
		}
		t.Fatal("login did not issue a web session cookie")
	}
	w := c.request(t, "POST", route, "", password, http.StatusOK)
	c.bearer = strings.TrimSpace(w.Body.String())
	if c.bearer == "" {
		t.Fatal("login did not issue a native session token")
	}
	return c
}

func TestAdminAccountLifecycle(t *testing.T) {
	ctx := t.Context()
	app, cfg, now := adminTestApp(t)
	anon := adminTestClient{app: app, ctx: ctx, clock: now}
	const (
		users     = adminTestRoutes + "/users"
		status    = adminTestRoutes + "/status"
		retention = adminTestRoutes + "/retention"
		create    = `{"username":"first-user","password":"fixture-member","scopes":[` +
			`{"name":"Demo","scope":"/first","permissions":{"view":true,"download":true}},` +
			`{"name":"Archive","permissions":{"view":true,"download":true,"create":true,"modify":true,"delete":true}}]}`
		createSecond = `{"username":"second-user","password":"fixture-member","scopes":[` +
			`{"name":"Demo","scope":"/first","permissions":{"view":true}}]}`
		setScopes = `{"scopes":[{"name":"Demo","scope":"/second","permissions":{"view":true,"create":true}}]}`
		setRule   = `{"name":"Demo","enabled":true,"days":12}`
	)
	anon.request(t, "GET", status, "", "", http.StatusUnauthorized)
	native := anon.login(t, "admin", adminTestPassword, "native")
	web := anon.login(t, "admin", adminTestPassword, "finder-web")
	view := adminTestJSON[struct {
		ID                    string `json:"id"`
		Username              string `json:"username"`
		Admin                 bool   `json:"admin"`
		RequiresActorPassword bool   `json:"requiresActorPassword"`
	}](t, native.request(t, "GET", status, "", "", http.StatusOK))
	if view.ID != "1" || view.Username != "admin" || !view.Admin || !view.RequiresActorPassword {
		t.Fatalf("unexpected admin status: %+v", view)
	}
	for _, actor := range []adminTestClient{native, web} {
		w := actor.request(t, "POST", users, create, "wrong", http.StatusUnauthorized)
		if len(w.Result().Cookies()) != 0 {
			t.Fatal("failed admin password confirmation changed cookies")
		}
		actor.request(t, "GET", adminTestSelf, "", "", http.StatusOK)
	}
	first := adminTestJSON[adminMember](t, native.request(t, "POST", users, create, adminTestPassword, http.StatusCreated))
	if _, err := userID(first.ID); err != nil || first.Admin || first.Current || first.Username != "first-user" {
		t.Fatalf("unexpected created member: %+v", first)
	}
	if len(first.Scopes) != 2 || first.Scopes[1].Path != "/" || first.Scopes[1].Permissions.Mask() != policy.View|policy.Download {
		t.Fatalf("unexpected read-only scope: %+v", first.Scopes)
	}
	web.request(t, "POST", users, create, adminTestPassword, http.StatusConflict)
	second := adminTestJSON[adminMember](t, web.request(t, "POST", users, createSecond, adminTestPassword, http.StatusCreated))
	member := anon.login(t, first.Username, adminTestMember, "native")
	memberWeb := anon.login(t, first.Username, adminTestMember, "finder-web")
	other := anon.login(t, second.Username, adminTestMember, "native")
	assertScopes := func(client adminTestClient, expected ...policy.Scope) {
		t.Helper()
		profile := adminTestJSON[profile](t, client.request(t, "GET", adminTestSelf, "", "", http.StatusOK))
		if profile.Permissions.Admin || len(profile.Scopes) != len(expected) {
			t.Fatalf("unexpected self: %+v", profile)
		}
		for _, scope := range expected {
			if !slices.Contains(profile.Scopes, scope) {
				t.Fatalf("self scopes %v lack expected %v", profile.Scopes, scope)
			}
		}
	}
	assertScopes(member, first.Scopes...)
	assertScopes(other, second.Scopes...)
	for _, route := range []string{status, users, retention} {
		member.request(t, "GET", route, "", "", http.StatusForbidden)
	}
	member.request(t, "POST", users, create, adminTestPassword, http.StatusForbidden)
	member.request(t, "PUT", users+"/"+second.ID+"/scopes", setScopes, adminTestPassword, http.StatusForbidden)
	member.request(t, "DELETE", users+"/"+second.ID, "", adminTestPassword, http.StatusForbidden)
	member.request(t, "PUT", retention, setRule, "", http.StatusForbidden)
	member.request(t, "GET", adminTestBase+"/users?username="+second.Username, "", "", http.StatusNotFound)

	if _, err := app.db.Writer.ExecContext(ctx, `
		INSERT INTO users (id, username, password_hash, admin)
		SELECT '18446744073709551615', 'other-admin', password_hash, 1 FROM users WHERE id = '1'`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"1", "18446744073709551615"} {
		web.request(t, "PUT", users+"/"+id+"/scopes", setScopes, adminTestPassword, http.StatusForbidden)
		web.request(t, "DELETE", users+"/"+id, "", adminTestPassword, http.StatusForbidden)
	}
	web.request(t, "PUT", users+"/"+first.ID+"/scopes", setScopes, "wrong", http.StatusUnauthorized)
	assertScopes(member, first.Scopes...)
	path := users + "/" + first.ID
	if _, err := app.db.Writer.ExecContext(ctx, `
		INSERT INTO path_acls (source, path, user_id, rights) VALUES ('Demo', '/first', ?, ?)`, first.ID, policy.All); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.Writer.ExecContext(ctx, `
		CREATE TRIGGER admin_test_scope_failure BEFORE INSERT ON path_acls
		WHEN NEW.is_scope = 1 AND NEW.path = '/second'
		BEGIN SELECT RAISE(ABORT, 'injected scope failure'); END`); err != nil {
		t.Fatal(err)
	}
	web.request(t, "PUT", path+"/scopes", setScopes, adminTestPassword, http.StatusInternalServerError)
	assertScopes(member, first.Scopes...)
	if _, err := app.db.Writer.ExecContext(ctx, `DROP TRIGGER admin_test_scope_failure`); err != nil {
		t.Fatal(err)
	}
	updated := adminTestJSON[adminMember](t, web.request(t, "PUT", path+"/scopes", setScopes, adminTestPassword, http.StatusOK))
	if updated.ID != first.ID || updated.Username != first.Username || len(updated.Scopes) != 1 || updated.Scopes[0].Path != "/second" {
		t.Fatalf("unexpected updated member: %+v", updated)
	}
	assertScopes(member, updated.Scopes...)
	assertScopes(other, second.Scopes...)
	principal := policy.Principal{UserID: first.ID, Username: first.Username}
	if err := app.policy.Authorize(ctx, principal, "Demo", "/first", policy.View); err == nil {
		t.Fatal("independent ACL still authorizes the removed scope")
	}
	if err := app.policy.Authorize(ctx, principal, "Demo", "/second", policy.Create); err != nil {
		t.Fatalf("updated scope does not authorize: %v", err)
	}
	cleared := adminTestJSON[adminMember](t, native.request(t, "PUT", path+"/scopes", `{"scopes":[]}`, adminTestPassword, http.StatusOK))
	if cleared.Scopes == nil || len(cleared.Scopes) != 0 {
		t.Fatalf("scope replacement did not clear the list: %+v", cleared.Scopes)
	}
	assertScopes(member)
	native.request(t, "PUT", path+"/scopes", setScopes, adminTestPassword, http.StatusOK)
	var originalACLs int
	if err := app.db.Reader.QueryRowContext(ctx, `SELECT count(*) FROM path_acls WHERE user_id = ? AND is_scope = 0`, first.ID).Scan(&originalACLs); err != nil || originalACLs != 1 {
		t.Fatalf("independent ACL was changed by scope replacement: got %d, error %v", originalACLs, err)
	}

	type retentionList struct {
		Sources []adminRetentionRule `json:"sources"`
	}
	before := adminTestJSON[retentionList](t, web.request(t, "GET", retention, "", "", http.StatusOK))
	if !reflect.DeepEqual(before.Sources, []adminRetentionRule{{Name: "Demo", Days: 30}}) {
		t.Fatalf("unexpected retention defaults: %+v", before.Sources)
	}
	web.request(t, "PUT", retention, `{"name":"Archive","enabled":true,"days":12}`, "", http.StatusForbidden)
	web.request(t, "PUT", retention, `{"name":"Missing","enabled":true,"days":12}`, "", http.StatusNotFound)
	retained := adminTestJSON[adminRetentionRule](t, web.request(t, "PUT", retention, setRule, "", http.StatusOK))
	if retained != (adminRetentionRule{Name: "Demo", Enabled: true, Days: 12}) {
		t.Fatalf("unexpected retention update: %+v", retained)
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	app, err := Open(ctx, cfg, Dependencies{
		Now:       func() time.Time { return *now },
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	native.app, web.app, member.app, memberWeb.app, other.app, anon.app = app, app, app, app, app, app
	assertScopes(member, updated.Scopes...)
	assertScopes(other, second.Scopes...)
	listed := adminTestJSON[adminDirectory](t, native.request(t, "GET", users, "", "", http.StatusOK))
	if len(listed.Users) != 4 || !listed.Users[0].Current || listed.Users[0].ID != view.ID ||
		!reflect.DeepEqual(listed.Sources, []adminSource{{Name: "Demo"}, {Name: "Archive", ReadOnly: true}}) ||
		!reflect.DeepEqual(listed.Users[1], updated) {
		t.Fatalf("unexpected directory after restart: %+v", listed)
	}
	after := adminTestJSON[retentionList](t, native.request(t, "GET", retention, "", "", http.StatusOK))
	if !reflect.DeepEqual(after.Sources, []adminRetentionRule{retained}) {
		t.Fatalf("retention did not persist: %+v", after)
	}
	if _, err := app.db.Writer.ExecContext(ctx, `INSERT INTO avatars (user_id, png) VALUES (?, X'00')`, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.Writer.ExecContext(ctx, `
		INSERT INTO finder_credentials (user_id, scope, credential_id, record) VALUES (?, 'native', 'fixture', X'00')`, first.ID); err != nil {
		t.Fatal(err)
	}
	w := web.request(t, "DELETE", path, "", adminTestPassword, http.StatusNoContent)
	if w.Body.Len() != 0 {
		t.Fatalf("delete returned a body: %q", w.Body.String())
	}
	for _, table := range []string{"sessions", "path_acls", "avatars", "finder_credentials"} {
		var count int
		if err := app.db.Reader.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE user_id = ?`, first.ID).Scan(&count); err != nil || count != 0 {
			t.Fatalf("deleted user's %s records: got %d, error %v", table, count, err)
		}
	}
	member.request(t, "GET", adminTestSelf, "", "", http.StatusUnauthorized)
	memberWeb.request(t, "GET", adminTestSelf, "", "", http.StatusUnauthorized)
	assertScopes(other, second.Scopes...)
	native.request(t, "DELETE", path, "", adminTestPassword, http.StatusNotFound)
	anon.request(t, "POST", adminTestBase+"/auth/login?username=first-user&session=native", "", adminTestMember, http.StatusUnauthorized)
}

func TestAdminRejectsAmbiguousInput(t *testing.T) {
	app, _, now := adminTestApp(t)
	client := (adminTestClient{app: app, ctx: t.Context(), clock: now}).login(t, "admin", adminTestPassword, "native")
	const valid = `{"username":"candidate","password":"fixture-member","scopes":[]}`
	for _, body := range []string{
		`{"username":"candidate","password":"fixture-member","scopes":[],"admin":true}`,
		`{"Username":"candidate","password":"fixture-member","scopes":[]}`,
		`{"username":"one","username":"two","password":"fixture-member","scopes":[]}`,
		`{"username":"candidate","password":"fixture-member","scopes":null}`,
		`{"username":"candidate","password":"fixture-member"}`,
		`{"username":"candidate","password":"fixture-member","scopes":[null]}`,
		`{"username":"candidate","password":"fixture-member","scopes":[{"name":"Demo","permissions":{"view":true,"admin":true}}]}`,
		`{"username":"candidate","password":"fixture-member","scopes":[{"name":"Demo","permissions":{"view":false,"v\u0069ew":true}}]}`,
		`{"username":"candidate","password":"fixture-member","scopes":[{"name":"Demo"}]}`,
		`{"username":"candidate","password":"fixture-member","scopes":[{"name":"Demo","scope":"/first/../second","permissions":{}}]}`,
		`{"username":"candidate","password":"fixture-member","scopes":[{"name":"Missing","permissions":{}}]}`,
		`{"username":"candidate","password":"fixture-member","scopes":[{"name":"Demo","permissions":{}},{"name":"Demo","permissions":{}}]}`,
		valid + ` {}`,
	} {
		client.request(t, "POST", adminTestRoutes+"/users", body, adminTestPassword, http.StatusBadRequest)
	}
	member := adminTestJSON[adminMember](t, client.request(t, "POST", adminTestRoutes+"/users", valid, adminTestPassword, http.StatusCreated))
	path := adminTestRoutes + "/users/" + member.ID
	client.request(t, "PUT", path+"/scopes", `{"scopes":[],"username":"rename"}`, adminTestPassword, http.StatusBadRequest)
	client.request(t, "DELETE", path, `{"admin":true}`, adminTestPassword, http.StatusBadRequest)
	client.request(t, "DELETE", path, "", adminTestPassword, http.StatusNoContent)
	for _, body := range []string{
		`{"name":"Demo","enabled":null,"days":30}`,
		`{"name":"Demo","days":30}`,
		`{"name":"Demo","enabled":true,"days":0}`,
		`{"name":"Demo","enabled":true,"days":3651}`,
		`{"name":"Demo","enabled":true,"days":30,"admin":true}`,
	} {
		client.request(t, "PUT", adminTestRoutes+"/retention", body, "", http.StatusBadRequest)
	}
	client.request(t, "PUT", adminTestRoutes+"/retention", `{"name":"Demo","enabled":false,"days":3650}`, "", http.StatusOK)
}

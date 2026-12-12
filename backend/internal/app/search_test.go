package app

import (
	"context"
	"encoding/json"
	"io"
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
)

const searchFixturePassword = "synthetic-search-password"

type searchFixture struct {
	app    *App
	cfg    Config
	server *httptest.Server
	deps   Dependencies
}

func openSearchFixture(t testing.TB, cfg Config) searchFixture {
	t.Helper()
	cfg.BaseURL = "/finder/"
	cfg.BootstrapAdmin = BootstrapAdmin{Username: "admin", PasswordEnv: "SEARCH_FIXTURE_PASSWORD"}
	deps := Dependencies{LookupEnv: func(name string) (string, bool) {
		return searchFixturePassword, name == cfg.BootstrapAdmin.PasswordEnv
	}}
	a, err := Open(t.Context(), cfg, deps)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(a)
	t.Cleanup(func() {
		server.Close()
		_ = a.Close()
	})
	return searchFixture{app: a, cfg: cfg, server: server, deps: deps}
}

func (f searchFixture) login(t testing.TB, user, mode string) (string, *http.Cookie) {
	t.Helper()
	params := url.Values{"username": {user}, "session": {mode}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.server.URL+"/finder/api/auth/login?"+params.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Password", url.PathEscape(searchFixturePassword))
	res, err := f.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNoContent {
		for _, cookie := range res.Cookies() {
			if cookie.Name == mainCookie {
				return "", cookie
			}
		}
	}
	body, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != http.StatusOK || len(body) == 0 || mode != "native" {
		t.Fatalf("search login %s/%s returned %d, error %v", user, mode, res.StatusCode, err)
	}
	return strings.TrimSpace(string(body)), nil
}

func (f searchFixture) search(t testing.TB, ctx context.Context, query url.Values, token string, cookie *http.Cookie, status int) []searchHit {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.server.URL+"/finder/api/tools/search?"+query.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	req.Header.Set("SessionId", "00000000-0000-4000-8000-000000000100")
	res, err := f.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != status {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("search %q returned %d, want %d: %s", query.Encode(), res.StatusCode, status, body)
	}
	var hits []searchHit
	if status == http.StatusOK {
		if err := json.NewDecoder(res.Body).Decode(&hits); err != nil {
			t.Fatal(err)
		}
	}
	return hits
}

func writeSearchFiles(t testing.TB, root string, names ...string) {
	t.Helper()
	for _, name := range names {
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("search data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func assertSearchPaths(t testing.TB, hits []searchHit, want ...string) {
	t.Helper()
	var paths []string
	for _, hit := range hits {
		paths = append(paths, hit.Source+":"+hit.Path)
	}
	slices.Sort(paths)
	slices.Sort(want)
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("search paths %v, want %v", paths, want)
	}
}

func TestSearchHTTPContractAndACL(t *testing.T) {
	root := t.TempDir()
	demo, archive := filepath.Join(root, "demo"), filepath.Join(root, "archive")
	writeSearchFiles(t, demo, "Team/Nested/Alpha Beta.txt", "Team/Nested/你好檔案.txt", "Team/Nested/Alpha Gap Beta.txt",
		"Team/Nested2/other-alpha.txt", "Team/Private/denied-alpha.txt",
		"Team/.hidden/hidden-alpha.txt", "Other/outside-alpha.txt", "Team/alpha-folder/item.txt")
	writeSearchFiles(t, archive, "archived-alpha.txt")
	f := openSearchFixture(t, Config{
		Database: filepath.Join(root, "main.sqlite"),
		Sources:  []SourceConfig{{Name: "Demo", Files: demo, ReadOnly: true}, {Name: "Archive", Files: archive, ReadOnly: true}},
	})
	ctx := t.Context()
	if _, err := f.app.db.Writer.ExecContext(ctx, `
INSERT INTO users(id,username,password_hash)
SELECT '2', 'team-user', password_hash FROM users WHERE id='1';
INSERT INTO users(id,username,password_hash)
SELECT '3', 'archive-user', password_hash FROM users WHERE id='1';
INSERT INTO path_acls (source,path,user_id,rights,is_scope) VALUES
  ('Demo','/Team','2',1,1), ('Archive','/','3',1,1);
INSERT INTO path_acls (source,path,user_id,rights,deny) VALUES
  ('Demo','/Team/Private','2',1,1);
`); err != nil {
		t.Fatal(err)
	}
	admin, _ := f.login(t, "admin", "native")
	team, _ := f.login(t, "team-user", "native")
	_, archived := f.login(t, "archive-user", "finder-web")

	scoped := f.search(t, ctx, url.Values{"terms": {" AlPhA   Beta "}, "scope": {"Demo:/Nested"}}, team, nil, 200)
	assertSearchPaths(t, scoped, "Demo:Alpha Beta.txt", "Demo:Alpha Gap Beta.txt")
	if hit := scoped[0]; hit.Type != "text/plain" || hit.Size != 11 || hit.Modified == "" {
		t.Fatalf("file search metadata: %+v", hit)
	}
	hits := f.search(t, ctx, url.Values{"terms": {"alpha"}, "scope": {"Demo:/Team/Nested", "Archive:/"}}, admin, nil, 200)
	assertSearchPaths(t, hits, "Demo:Alpha Beta.txt", "Demo:Alpha Gap Beta.txt", "Archive:archived-alpha.txt")
	assertSearchPaths(t, f.search(t, ctx, url.Values{"terms": {"alpha beta"}, "scope": {"Demo:Nested/"}, "sources": {"Archive"}}, team, nil, 200),
		"Demo:Alpha Beta.txt", "Demo:Alpha Gap Beta.txt")
	assertSearchPaths(t, f.search(t, ctx, url.Values{"terms": {"beta alpha"}, "sources": {"Demo"}}, team, nil, 200))
	assertSearchPaths(t, f.search(t, ctx, url.Values{"terms": {"你好"}, "sources": {"Demo"}}, team, nil, 200),
		"Demo:Nested/你好檔案.txt")
	query := url.Values{"terms": {"alpha"}, "sources": {"Demo,Archive"}}
	assertSearchPaths(t, f.search(t, ctx, query, team, nil, 200),
		"Demo:Nested/Alpha Beta.txt", "Demo:Nested/Alpha Gap Beta.txt", "Demo:Nested2/other-alpha.txt", "Demo:alpha-folder/")
	assertSearchPaths(t, f.search(t, ctx, query, "", archived, 200), "Archive:archived-alpha.txt")
	f.search(t, ctx, query, "", nil, 401)
	f.search(t, ctx, url.Values{"terms": {"alpha"}, "scope": {"Demo:/Private"}}, team, nil, 403)

	for _, params := range []url.Values{
		{"terms": {"alpha"}},
		{"terms": {"al"}, "sources": {"Demo"}},
		{"terms": {"alpha", "beta"}, "sources": {"Demo"}},
		{"terms": {"alpha"}, "limit": {"0"}, "sources": {"Demo"}},
		{"terms": {"alpha"}, "limit": {"wrong"}, "sources": {"Demo"}},
		{"terms": {"alpha"}, "scope": {"Demo"}},
		{"terms": {"alpha"}, "scope": {"Demo:/bad\\path"}},
		{"terms": {"alpha"}, "sources": {"Unknown"}},
	} {
		f.search(t, ctx, params, admin, nil, 400)
	}
	assertSearchPaths(t, f.search(t, ctx, url.Values{"terms": {"alpha*"}, "sources": {"Demo"}}, admin, nil, 200))
	if count := len(f.search(t, ctx, url.Values{"terms": {"alpha"}, "sources": {"Demo"}, "limit": {"1"}}, admin, nil, 200)); count != 1 {
		t.Fatalf("limit=1 returned %d rows", count)
	}
	// Use the same token and existing search.sqlite after a scope change.
	if _, err := f.app.db.Writer.ExecContext(ctx,
		"UPDATE path_acls SET path='/Team/Nested' WHERE source='Demo' AND user_id='2' AND is_scope=1"); err != nil {
		t.Fatal(err)
	}
	assertSearchPaths(t, f.search(t, ctx, query, team, nil, 200), "Demo:Alpha Beta.txt", "Demo:Alpha Gap Beta.txt")
}

func TestSearchExternalChangesRebuildAndInstanceIsolation(t *testing.T) {
	root := t.TempDir()
	files, other := filepath.Join(root, "first"), filepath.Join(root, "second")
	writeSearchFiles(t, files, "folder/alpha-rename.txt", "folder/alpha-deleted.txt", "folder/alpha-replaced.txt")
	writeSearchFiles(t, other, "folder/alpha-other-app.txt")
	cfg := Config{Database: filepath.Join(root, "first.sqlite"), Sources: []SourceConfig{{Name: "Demo", Files: files, ReadOnly: true}}}
	first := openSearchFixture(t, cfg)
	second := openSearchFixture(t, Config{Database: filepath.Join(root, "second.sqlite"),
		Sources: []SourceConfig{{Name: "Demo", Files: other, ReadOnly: true}}})
	ctx := t.Context()
	token, _ := first.login(t, "admin", "native")
	otherToken, _ := second.login(t, "admin", "native")
	query := url.Values{"terms": {"alpha"}, "scope": {"Demo:/folder"}}
	assertSearchPaths(t, first.search(t, ctx, query, token, nil, 200),
		"Demo:alpha-deleted.txt", "Demo:alpha-rename.txt", "Demo:alpha-replaced.txt")
	assertSearchPaths(t, second.search(t, ctx, query, otherToken, nil, 200), "Demo:alpha-other-app.txt")
	old, err := first.app.sources["Demo"].StatRead("folder/alpha-rename.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(files, "folder/alpha-rename.txt"), filepath.Join(files, "folder/alpha-renamed.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(files, "folder/alpha-deleted.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(files, "folder/alpha-replaced.txt"), filepath.Join(root, "retained-original")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "folder/alpha-other-app.txt"), filepath.Join(files, "folder/alpha-replaced.txt")); err != nil {
		t.Fatal(err)
	}
	writeSearchFiles(t, files, "folder/alpha-added.txt")
	stale, err := first.app.workspaceInodeCandidates(ctx, "Demo", 0, old.Identity.Inode)
	if err != nil || !slices.Equal(stale, []string{"/folder/alpha-rename.txt"}) {
		t.Fatalf("expected old candidate before HTTP refresh, got %v, error %v", stale, err)
	}
	assertSearchPaths(t, first.search(t, ctx, query, token, nil, 200), "Demo:alpha-added.txt", "Demo:alpha-renamed.txt")
	paths, err := first.app.workspaceInodeCandidates(ctx, "Demo", 0, old.Identity.Inode)
	if err != nil || !slices.Equal(paths, []string{"/folder/alpha-renamed.txt"}) {
		t.Fatalf("rename inode lookup got %v, error %v", paths, err)
	}
	assertSearchPaths(t, second.search(t, ctx, query, otherToken, nil, 200), "Demo:alpha-other-app.txt")

	first.server.Close()
	if err := first.app.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cfg.Database + ".search/search.sqlite"); err != nil {
		t.Fatal(err)
	}
	reopened := openSearchFixture(t, first.cfg)
	assertSearchPaths(t, reopened.search(t, ctx, query, token, nil, 200), "Demo:alpha-added.txt", "Demo:alpha-renamed.txt")
}

func TestSearchHTTPRefreshesChangedScopeWithoutPeriodicPass(t *testing.T) {
	root := t.TempDir()
	files := filepath.Join(root, "files")
	writeSearchFiles(t, files, "Team/Folder/alpha-before.txt", "Team/Folder/Denied/existing.txt", "Other/survives-refresh.txt")
	f := openSearchFixture(t, Config{Database: filepath.Join(root, "finder.sqlite"),
		Sources: []SourceConfig{{Name: "Demo", Files: files, ReadOnly: true}}})
	ctx := t.Context()
	if err := f.app.searchIndex.Close(); err != nil {
		t.Fatal(err)
	}
	idx, err := f.app.openSearchIndex(ctx, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	f.app.searchIndex = idx
	if _, err := f.app.db.Writer.ExecContext(ctx, `
INSERT INTO users(id,username,password_hash)
SELECT '2', 'team-user', password_hash FROM users WHERE id='1';
INSERT INTO path_acls (source,path,user_id,rights,is_scope) VALUES ('Demo','/Team','2',1,1);
INSERT INTO path_acls (source,path,user_id,rights,deny) VALUES ('Demo','/Team/Folder/Denied','2',1,1);
`); err != nil {
		t.Fatal(err)
	}
	token, _ := f.login(t, "team-user", "native")
	admin, _ := f.login(t, "admin", "native")
	query := url.Values{"terms": {"alpha"}, "scope": {"Demo:/Folder"}}
	assertSearchPaths(t, f.search(t, ctx, query, token, nil, 200), "Demo:alpha-before.txt")
	outside, err := f.app.sources["Demo"].StatRead("Other/survives-refresh.txt")
	if err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(files, "Team/Folder/alpha-before.txt")
	newPath := filepath.Join(files, "Team/Folder/alpha-after.txt")
	if err := os.Rename(oldPath, newPath); err != nil {
		t.Fatal(err)
	}
	writeSearchFiles(t, files, "Team/Folder/Denied/alpha-secret.txt")
	assertSearchPaths(t, f.search(t, ctx, query, token, nil, 200), "Demo:alpha-after.txt")
	assertSearchPaths(t, f.search(t, ctx, url.Values{"terms": {"alpha"}, "scope": {"Demo:/Team/Folder"}}, admin, nil, 200),
		"Demo:alpha-after.txt", "Demo:Denied/alpha-secret.txt")
	paths, err := f.app.workspaceInodeCandidates(ctx, "Demo", 0, outside.Identity.Inode)
	if err != nil || !slices.Equal(paths, []string{"/Other/survives-refresh.txt"}) {
		t.Fatalf("scope refresh touched sibling index rows: %v, error %v", paths, err)
	}
}

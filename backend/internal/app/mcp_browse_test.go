package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
)

const mcpBrowseFixtureOrigin = "https://finder.example.test"

type mcpBrowseFixture struct {
	t     *testing.T
	app   *App
	files string
	clock *atomic.Int64
}

func newMCPBrowseFixture(t *testing.T) mcpBrowseFixture {
	t.Helper()
	root := t.TempDir()
	files := filepath.Join(root, "exports", "files")
	for _, dir := range []string{files, filepath.Join(files, "team", "docs"), filepath.Join(files, "outside"), filepath.Join(root, "read-only")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for name, contents := range map[string]string{
		"team/notes-a.txt": "aaaa", "team/notes-b.txt": "bbbbbbbbbbbb", "team/notes-z.txt": "zz",
		"team/.notes-hidden": "hid", "team/docs/notes-c.txt": "cccccccc", "outside/notes-denied.txt": "denied",
	} {
		file := filepath.Join(files, name)
		if err := os.WriteFile(file, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		stamp := time.Date(2026, 2, 5, 12, 0, 0, 0, time.UTC)
		if name == "team/notes-z.txt" {
			stamp = stamp.AddDate(0, -1, 0)
		}
		if err := os.Chtimes(file, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	clock := new(atomic.Int64)
	clock.Store(time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC).Unix())
	a, err := Open(t.Context(), Config{
		BaseURL: "/finder/", PublicURL: mcpBrowseFixtureOrigin + "/finder/", Database: filepath.Join(root, "finder.sqlite"),
		Sources: []SourceConfig{
			{Name: "Demo", Files: files, Trash: filepath.Join(root, "exports", "trash")},
			{Name: "Read only", Files: filepath.Join(root, "read-only"), ReadOnly: true},
		},
		MCP:            MCPConfig{Enabled: true, ResourceURL: mcpBrowseFixtureOrigin + "/mcp"},
		BootstrapAdmin: BootstrapAdmin{Username: "admin", PasswordEnv: "TEST_MCP_BROWSE_PASSWORD"},
	}, Dependencies{
		Now:       func() time.Time { return time.Unix(clock.Load(), 0) },
		LookupEnv: func(string) (string, bool) { return "browse-fixture-password!", true },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := a.Close(); err != nil {
			t.Error(err)
		}
	})
	hash, err := hashPassword("browse-fixture-password!")
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.db.Writer.ExecContext(t.Context(), `
INSERT INTO users(id,username,password_hash) VALUES('42','team-user',?);
INSERT INTO groups(id,name) VALUES(6,'fixture-group');
INSERT INTO group_members(group_id,user_id) VALUES(6,'42');
INSERT INTO path_acl_policies(source,path,deny_all) VALUES('Demo','/outside',1);
`, hash)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Writer.ExecContext(t.Context(), `
INSERT INTO path_acls(source,path,user_id,rights,is_scope) VALUES('Demo','/team','42',?,1)
`, int(policy.All)); err != nil {
		t.Fatal(err)
	}
	return mcpBrowseFixture{t: t, app: a, files: files, clock: clock}
}

func (f mcpBrowseFixture) issue(username string, extra ...string) string {
	f.t.Helper()
	headers := map[string]string{"X-Password": url.PathEscape("browse-fixture-password!")}
	r := webTestRequest(f.app, http.MethodPost,
		mcpBrowseFixtureOrigin+"/finder/api/auth/login?username="+username+"&session=finder-web", headers)
	if r.Code != http.StatusNoContent {
		f.t.Fatalf("login HTTP %d: %s", r.Code, r.Body)
	}
	request := f.request("/finder/api/finder/mcp/tokens", map[string]any{
		"name": "Synthetic browse test", "preset": "inherit", "extra_scopes": extra,
	})
	request.Header.Set("X-Finder-Username", username)
	request.Header.Set("Origin", mcpBrowseFixtureOrigin)
	for _, cookie := range r.Result().Cookies() {
		request.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	f.app.ServeHTTP(w, request)
	if w.Code != http.StatusCreated {
		f.t.Fatalf("issue PAT HTTP %d: %s", w.Code, w.Body)
	}
	var issued struct{ Token string }
	if err := json.Unmarshal(w.Body.Bytes(), &issued); err != nil || issued.Token == "" {
		f.t.Fatalf("issue PAT did not return a token: %v", err)
	}
	return issued.Token
}

func (f mcpBrowseFixture) request(path string, body map[string]any) *http.Request {
	f.t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	r := httptest.NewRequestWithContext(f.t.Context(), http.MethodPost, mcpBrowseFixtureOrigin+path, bytes.NewReader(data))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json")
	return r
}

func (f mcpBrowseFixture) rpc(token, method string, params map[string]any, status int) map[string]any {
	f.t.Helper()
	r := f.request("/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	r.Header.Set("MCP-Protocol-Version", "2025-11-25")
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	f.app.ServeHTTP(w, r)
	if w.Code != status {
		f.t.Fatalf("%s %v: HTTP %d, want %d: %s", method, params, w.Code, status, w.Body)
	}
	var reply struct {
		Result map[string]any            `json:"result"`
		Error  *struct{ Message string } `json:"error"`
	}
	dec := json.NewDecoder(w.Body)
	dec.UseNumber()
	if err := dec.Decode(&reply); err != nil {
		f.t.Fatal(err)
	}
	if status == http.StatusOK && reply.Error != nil {
		f.t.Fatalf("%s %v: %s", method, params, reply.Error.Message)
	}
	return reply.Result
}

func (f mcpBrowseFixture) tool(token, name string, args map[string]any, code string) map[string]any {
	f.t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	reply := f.rpc(token, "tools/call", map[string]any{"name": name, "arguments": args}, http.StatusOK)
	body, ok := reply["structuredContent"].(map[string]any)
	if !ok {
		f.t.Fatalf("%s %v missing structuredContent: %#v", name, args, reply)
	}
	if code == "" {
		if reply["isError"] != false {
			f.t.Fatalf("%s %v failed: %#v", name, args, body)
		}
		for _, tool := range f.app.mcpBrowseTools() {
			if tool.Name == name {
				if invalid := mcpInvalidArgument(tool.OutputSchema, body, "result"); invalid != "" {
					f.t.Fatalf("%s output violates its schema at %s: %#v", name, invalid, body)
				}
				break
			}
		}
	} else {
		detail, _ := body["error"].(map[string]any)
		if reply["isError"] != true || detail["code"] != code {
			f.t.Fatalf("%s %v: want %s, got %#v", name, args, code, body)
		}
	}
	return body
}

func mcpBrowseFixtureItems(body map[string]any, key string) []any {
	items, _ := body[key].([]any)
	return items
}

func mcpBrowseFixturePaths(body map[string]any) []string {
	var paths []string
	for _, row := range mcpBrowseFixtureItems(body, "items") {
		paths = append(paths, row.(map[string]any)["path"].(string))
	}
	return paths
}

func TestMCPBrowseCatalogMetadataQuotaAndInfo(t *testing.T) {
	f := newMCPBrowseFixture(t)
	pat := f.issue("team-user", "finder:download")
	admin := f.issue("admin", "finder:admin")
	tools := f.rpc(admin, "tools/list", map[string]any{}, http.StatusOK)
	found := map[string]map[string]any{}
	for _, value := range mcpBrowseFixtureItems(tools, "tools") {
		tool := value.(map[string]any)
		found[tool["name"].(string)] = tool
	}
	for _, tool := range f.app.mcpBrowseTools() {
		listed := found[tool.Name]
		for _, field := range []string{"inputSchema", "outputSchema"} {
			schema, _ := listed[field].(map[string]any)
			if schema["type"] != "object" || schema["additionalProperties"] != false {
				t.Errorf("%s.%s is incomplete: %#v", tool.Name, field, schema)
			}
		}
	}
	f.rpc(pat, "tools/call", map[string]any{
		"name": "get_access_rules", "arguments": map[string]any{"source": "Demo", "path": "/"},
	}, http.StatusForbidden)
	listed := f.tool(pat, "list_sources", nil, "")
	wantSource := map[string]any{"source": "Demo", "available": true, "read_only": false}
	if !reflect.DeepEqual(listed["items"], []any{wantSource}) {
		t.Fatalf("projected sources: %#v", listed)
	}
	args := map[string]any{"source": "Demo", "path": "/notes-b.txt", "include_hash": true}
	item := f.tool(pat, "get_item_info", args, "")
	file := f.tool(pat, "read_file", args, "")
	if item["hash"] != digest([]byte("bbbbbbbbbbbb")) || item["size"] != json.Number("12") ||
		item["version"] != file["version"] || item["mime"] != "text/plain" || item["type"] != "file" ||
		item["modified_at"] != "2026-02-05T12:00:00Z" {
		t.Fatalf("live file information: %#v", item)
	}
	rights := item["effective_permissions"].(map[string]any)
	wantRights := map[string]any{
		"read": true, "create": true, "modify": true, "delete": true, "download": true,
		"share": false, "purge": false, "admin": false,
	}
	if !reflect.DeepEqual(rights, wantRights) {
		t.Fatalf("rights: %#v", rights)
	}
	readOnly := f.tool(admin, "get_item_info", map[string]any{"source": "Read only", "path": "/"}, "")
	readOnlyRights := readOnly["effective_permissions"].(map[string]any)
	if readOnlyRights["read"] != true || readOnlyRights["admin"] != true ||
		readOnlyRights["create"] != false || readOnlyRights["modify"] != false || readOnlyRights["delete"] != false {
		t.Fatalf("physical read-only rights: %#v", readOnlyRights)
	}
	quota := f.tool(pat, "get_quota_usage", map[string]any{"source": "Demo"}, "")
	wantQuota := map[string]any{
		"source": "Demo", "path": "/", "kind": "scope", "limit_bytes": nil, "used_bytes": json.Number("29"),
		"reserved_bytes": json.Number("0"), "remaining_bytes": nil, "meter": "index_size", "measurement_status": "ready",
	}
	if !reflect.DeepEqual(quota["items"], []any{wantQuota}) {
		t.Fatalf("quota: %#v", quota)
	}
	status := f.tool(pat, "get_index_status", map[string]any{"source": "Demo"}, "")
	wantStatus := map[string]any{"source": "Demo", "state": "ready", "last_scan_at": nil, "index_version": nil}
	if !reflect.DeepEqual(status["items"], []any{wantStatus}) {
		t.Fatalf("index status: %#v", status)
	}
	list := f.rpc(pat, "resources/list", map[string]any{}, http.StatusOK)
	if len(mcpBrowseFixtureItems(list, "resources")) == 0 {
		t.Fatalf("missing Finder info resource: %#v", list)
	}
	content := f.rpc(pat, "resources/read", map[string]any{"uri": mcpBrowseInfoURI}, http.StatusOK)
	entries := mcpBrowseFixtureItems(content, "contents")
	if len(entries) != 1 {
		t.Fatalf("Finder resource contents: %#v", content)
	}
	entry := entries[0].(map[string]any)
	var info map[string]any
	if err := json.Unmarshal([]byte(entry["text"].(string)), &info); err != nil ||
		entry["uri"] != mcpBrowseInfoURI || !reflect.DeepEqual(info["sources"], []any{wantSource}) {
		t.Fatalf("Finder resource: %#v, %v", content, err)
	}
}

func TestMCPBrowseFilterOrderingAndCursorInvalidation(t *testing.T) {
	f := newMCPBrowseFixture(t)
	pat := f.issue("team-user")
	other := f.issue("team-user")
	dir := map[string]any{"source": "Demo", "path": "/", "sort": "size_desc", "limit": 1}
	first := f.tool(pat, "list_directory", dir, "")
	if paths := mcpBrowseFixturePaths(first); !reflect.DeepEqual(paths, []string{"/notes-b.txt"}) || first["truncated"] != true {
		t.Fatalf("first directory page: %#v", first)
	}
	dir["cursor"] = first["next_cursor"]
	next := f.tool(pat, "list_directory", dir, "")
	if paths := mcpBrowseFixturePaths(next); !reflect.DeepEqual(paths, []string{"/notes-a.txt"}) {
		t.Fatalf("second directory page: %#v", next)
	}
	f.tool(other, "list_directory", dir, "CURSOR_EXPIRED")
	dir["sort"] = "name_desc"
	f.tool(pat, "list_directory", dir, "CURSOR_EXPIRED")
	dir["sort"] = "size_desc"
	changed := filepath.Join(f.files, "team", "notes-b.txt")
	if err := os.WriteFile(changed, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2026, 2, 5, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(changed, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	f.tool(pat, "list_directory", dir, "CURSOR_EXPIRED")

	query := map[string]any{
		"query": "NOTES", "sort": "path_desc", "type": "file", "min_size": 4, "max_size": 8,
		"modified_after": "2026-02-01T00:00:00Z", "modified_before": "2026-03-01T00:00:00Z", "limit": 2,
	}
	page := f.tool(pat, "search_files", query, "")
	if paths := mcpBrowseFixturePaths(page); !reflect.DeepEqual(paths, []string{"/notes-b.txt", "/notes-a.txt"}) ||
		page["truncated"] != true {
		t.Fatalf("filtered search: %#v", page)
	}
	query["cursor"] = page["next_cursor"]
	next = f.tool(pat, "search_files", query, "")
	if paths := mcpBrowseFixturePaths(next); !reflect.DeepEqual(paths, []string{"/docs/notes-c.txt"}) ||
		next["truncated"] != false || next["next_cursor"] != nil {
		t.Fatalf("final search page: %#v", next)
	}
	f.clock.Add(int64(mcpCursorLifetime/time.Second) + 1)
	f.tool(pat, "search_files", query, "CURSOR_EXPIRED")
	delete(query, "cursor")
	query["path_prefix"] = "/docs"
	nested := f.tool(pat, "search_files", query, "")
	if paths := mcpBrowseFixturePaths(nested); !reflect.DeepEqual(paths, []string{"/docs/notes-c.txt"}) {
		t.Fatalf("scoped search: %#v", nested)
	}
	query["min_size"] = 9
	f.tool(pat, "search_files", query, "INVALID_ARGUMENT")
	query["min_size"], query["max_size"] = 1.5, 8
	f.tool(pat, "search_files", query, "INVALID_ARGUMENT")
}

func TestMCPBrowseAccessRuleTransactionsAndLivePermission(t *testing.T) {
	f := newMCPBrowseFixture(t)
	pat := f.issue("team-user")
	admin := f.issue("admin", "finder:admin")
	search := map[string]any{"query": "notes", "source": "Demo", "limit": 1}
	first := f.tool(pat, "search_files", search, "")
	search["cursor"] = first["next_cursor"]

	target := map[string]any{"source": "Demo", "path": "/team/notes-b.txt"}
	rule := map[string]any{
		"source": target["source"], "path": target["path"], "subject": map[string]any{"type": "group", "name": "fixture-group"},
		"permissions": "deny", "request_id": jobs.NewID(),
	}
	result := f.tool(admin, "set_access_rule", rule, "")
	if result["permissions"] != "deny" || len(result) != 4 {
		t.Fatalf("set result: %#v", result)
	}
	explicit := f.tool(admin, "get_access_rules", target, "")
	deny := explicit["deny"].(map[string]any)
	if explicit["explicit"] != true || !reflect.DeepEqual(deny["groups"], []any{"fixture-group"}) {
		t.Fatalf("ACL scan: %#v", explicit)
	}
	denied := map[string]any{"source": "Demo", "path": "/notes-b.txt"}
	f.tool(pat, "get_item_info", denied, "FORBIDDEN")
	f.tool(pat, "search_files", search, "CURSOR_EXPIRED")
	quota := f.tool(pat, "get_quota_usage", nil, "")
	if value := mcpBrowseFixtureItems(quota, "items")[0].(map[string]any)["used_bytes"]; value != json.Number("17") {
		t.Fatalf("quota included inaccessible bytes: %#v", quota)
	}

	denyID := rule["request_id"]
	rule["permissions"] = "inherit"
	f.tool(admin, "set_access_rule", rule, "CONFLICT")
	rule["request_id"] = jobs.NewID()
	f.tool(admin, "set_access_rule", rule, "")
	got := f.tool(admin, "get_access_rules", target, "")
	if got["explicit"] != false {
		t.Fatalf("inherit left an explicit ACL: %#v", got)
	}
	rule["permissions"], rule["request_id"] = "deny", denyID
	f.tool(admin, "set_access_rule", rule, "")
	f.tool(pat, "get_item_info", denied, "")
	hidden := f.tool(admin, "get_access_rules", map[string]any{"source": "Demo", "path": "/outside"}, "")
	if hidden["deny_all"] != true || hidden["explicit"] != true {
		t.Fatalf("deny_all rule is missing: %#v", hidden)
	}
}

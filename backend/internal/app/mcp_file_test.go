package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
)

type mcpFileFixture struct {
	t    *testing.T
	app  *App
	root string
	now  atomic.Int64
}

func newMCPFileFixture(t *testing.T) *mcpFileFixture {
	t.Helper()
	parent := t.TempDir()
	f := &mcpFileFixture{t: t, root: filepath.Join(parent, "files")}
	f.now.Store(time.Now().Unix())
	for _, name := range []string{"shared", "other"} {
		if err := os.MkdirAll(filepath.Join(f.root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	f.put("shared/note.txt", "A😀éZ\r\nsecond\nthird")
	f.put("shared/bin.dat", "\x00\x01\x02\x03")
	f.put("shared/doc.pdf", "%PDF-1.7\nfixture\n%%EOF\n")
	app, err := Open(t.Context(), Config{
		BaseURL: "/finder/", PublicURL: "https://finder.example.invalid/finder/",
		Database:       filepath.Join(parent, "state.sqlite"),
		BootstrapAdmin: BootstrapAdmin{Username: "mcp-file-admin", PasswordEnv: "MCP_FILE_FIXTURE"},
		Sources:        []SourceConfig{{Name: "Demo", Files: f.root, Trash: filepath.Join(parent, "trash")}},
		MCP:            MCPConfig{Enabled: true},
	}, Dependencies{
		Now: func() time.Time { return time.Unix(f.now.Load(), 0) },
		LookupEnv: func(name string) (string, bool) {
			return "synthetic-test-only-password", name == "MCP_FILE_FIXTURE"
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	})
	f.app = app
	f.addUser("241")
	f.addUser("242")
	return f
}

func (f *mcpFileFixture) put(name, data string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.root, name), []byte(data), 0640); err != nil {
		f.t.Fatal(err)
	}
}

func (f *mcpFileFixture) contents(name string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, name))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

func (f *mcpFileFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.app.db.Writer.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *mcpFileFixture) addUser(id string) {
	f.t.Helper()
	f.exec(`INSERT INTO users(id,username,password_hash,user_data)
VALUES(?,?,'','{"profile":{"account":{"permissions":{"share":true}}}}')`, id, "mcp-fixture-"+id)
	f.exec(`INSERT INTO path_acls(source,path,user_id,rights,is_scope) VALUES('Demo','/shared',?,?,1)`, id, policy.All)
}

func (f *mcpFileFixture) grant(user, id, scopes string) string {
	f.t.Helper()
	issued, expire := f.now.Load(), f.now.Load()+3600
	f.exec(`INSERT INTO mcp_grants(id,user_id,name,audience,scopes,created_at,expires_at)
VALUES(?,?,'synthetic',?,?,?,?)`, id, user, f.app.cfg.MCP.ResourceURL, scopes, issued, expire)
	token := mcpOpaque("fmpat_")
	f.exec(`INSERT INTO mcp_credentials(digest,grant_id,kind,expires_at) VALUES(?,?,'pat',?)`, digest([]byte(token)), id, expire)
	return token
}

func (f *mcpFileFixture) rpc(token, method string, params map[string]any, status int) map[string]any {
	f.t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		f.t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "https://finder.example.invalid/mcp", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", mcpLegacyVersion)
	rec := httptest.NewRecorder()
	f.app.ServeHTTP(rec, req)
	if rec.Code != status {
		f.t.Fatalf("%s %v: HTTP %d, want %d: %s", method, params, rec.Code, status, rec.Body.String())
	}
	var response map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		f.t.Fatalf("invalid MCP response: %v", err)
	}
	return response
}

func (f *mcpFileFixture) call(token, name string, args map[string]any, status int, code string) map[string]any {
	f.t.Helper()
	raw := f.rpc(token, "tools/call", map[string]any{"name": name, "arguments": args}, status)
	if status != http.StatusOK {
		return nil
	}
	result, ok := raw["result"].(map[string]any)
	if !ok {
		f.t.Fatalf("%s has no result: %v", name, raw)
	}
	fields, ok := result["structuredContent"].(map[string]any)
	if !ok {
		f.t.Fatalf("%s has no structured content: %v", name, result)
	}
	if code == "" && result["isError"] != false {
		f.t.Fatalf("%s failed: %v", name, fields)
	}
	if code != "" {
		detail, _ := fields["error"].(map[string]any)
		if result["isError"] != true || detail["code"] != code {
			f.t.Fatalf("%s returned %v, want %s", name, fields, code)
		}
	}
	return fields
}

func (f *mcpFileFixture) get(link, rangeHeader string, status int) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodGet, link, nil)
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	rec := httptest.NewRecorder()
	f.app.ServeHTTP(rec, req)
	if rec.Code != status {
		f.t.Fatalf("GET %s: HTTP %d, want %d: %s", req.URL.Path, rec.Code, status, rec.Body.String())
	}
	return rec
}

func mcpFileTestRequestID(n int) string {
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", n)
}

func TestMCPFileChunkAndResource(t *testing.T) {
	f := newMCPFileFixture(t)
	token := f.grant("241", "file-read", "finder:read")
	args := map[string]any{
		"source": "Demo", "path": "/note.txt", "max_chars": 2, "include_total_lines": true, "include_hash": true,
	}
	initial := f.call(token, "read_file", args, http.StatusOK, "")
	if initial["content"] != "A😀" || initial["total_lines"] != float64(3) || initial["next_start_line"] != float64(1) ||
		initial["next_line_char_offset"] != float64(2) || initial["hash"] != digest([]byte(f.contents("shared/note.txt"))) {
		t.Fatalf("unexpected first chunk: %v", initial)
	}
	info := f.call(token, "get_item_info", map[string]any{"source": "Demo", "path": "/note.txt"}, http.StatusOK, "")
	if initial["version"] != info["version"] {
		t.Fatalf("read_file version %v did not match metadata version %v", initial["version"], info["version"])
	}
	args["expected_version"], args["start_line"], args["line_char_offset"] =
		initial["version"], initial["next_start_line"], initial["next_line_char_offset"]
	delete(args, "max_chars")
	args["limit_lines"] = 1
	second := f.call(token, "read_file", args, http.StatusOK, "")
	if second["content"] != "éZ\r\n" || second["next_start_line"] != float64(2) || second["next_line_char_offset"] != float64(0) {
		t.Fatalf("unexpected second chunk: %v", second)
	}
	f.put("shared/note.txt", "changed note")
	f.call(token, "read_file", args, http.StatusOK, "CONFLICT")

	for _, name := range []string{"bin.dat", "doc.pdf"} {
		binary := f.call(token, "read_file", map[string]any{"source": "Demo", "path": "/" + name}, http.StatusOK, "")
		uri, _ := binary["resource_uri"].(string)
		if binary["kind"] != "resource" || binary["content"] != nil || !strings.HasPrefix(uri, "finder://finder.example.invalid/file/") {
			t.Fatalf("expected binary resource: %v", binary)
		}
		read := f.rpc(token, "resources/read", map[string]any{"uri": uri}, http.StatusOK)
		result, ok := read["result"].(map[string]any)
		if !ok {
			t.Fatalf("resource returned no result: %v", read)
		}
		out := result["contents"].([]any)
		if len(out) != 1 || out[0].(map[string]any)["blob"] != base64.StdEncoding.EncodeToString([]byte(f.contents("shared/"+name))) {
			t.Fatalf("unexpected binary content: %v", out)
		}
		f.put("shared/"+name, "changed resource")
		read = f.rpc(token, "resources/read", map[string]any{"uri": uri}, http.StatusOK)
		if read["error"] == nil || read["result"] != nil {
			t.Fatalf("stale binary reference returned bytes: %v", read)
		}
	}
}

func TestMCPFileCreateEditAndOverwrite(t *testing.T) {
	f := newMCPFileFixture(t)
	token := f.grant("241", "file-write", "finder:read finder:create finder:modify")
	before := f.contents("shared/note.txt")
	read := f.call(token, "read_file", map[string]any{"source": "Demo", "path": "/note.txt"}, http.StatusOK, "")
	edit := map[string]any{"source": "Demo", "path": "/note.txt", "old_str": "second", "new_str": "middle",
		"expected_version": read["version"], "request_id": mcpFileTestRequestID(1)}
	f.call(token, "edit_file", edit, http.StatusOK, "UNSUPPORTED")
	edit["request_id"], edit["save_as"] = mcpFileTestRequestID(2), "/edited.txt"
	out := f.call(token, "edit_file", edit, http.StatusOK, "")
	want := strings.Replace(before, "second", "middle", 1)
	if got := f.contents("shared/edited.txt"); got != want || f.contents("shared/note.txt") != before ||
		out["path"] != "/edited.txt" || out["hash"] != digest([]byte(want)) {
		t.Fatalf("save_as exported %q with result %v", got, out)
	}
	replay := f.call(token, "edit_file", edit, http.StatusOK, "")
	if !reflect.DeepEqual(replay, out) {
		t.Fatalf("request replay changed result: %v and %v", out, replay)
	}
	edit["request_id"] = mcpFileTestRequestID(3)
	f.call(token, "edit_file", edit, http.StatusOK, "CONFLICT")
	edit["request_id"], edit["save_as"], edit["expected_hash"] = mcpFileTestRequestID(4), "/hash-mismatch.txt", digest([]byte("other"))
	f.call(token, "edit_file", edit, http.StatusOK, "CONFLICT")
	f.exec(`UPDATE path_acls SET rights=? WHERE user_id='241' AND is_scope=1`, policy.View|policy.Modify)
	edit["request_id"], edit["save_as"] = mcpFileTestRequestID(2), "/edited.txt"
	delete(edit, "expected_hash")
	f.call(token, "edit_file", edit, http.StatusOK, "FORBIDDEN")
	f.exec(`UPDATE path_acls SET rights=? WHERE user_id='241' AND is_scope=1`, policy.All)

	create := map[string]any{"source": "Demo", "path": "/created.txt", "content": "", "request_id": mcpFileTestRequestID(5)}
	created := f.call(token, "write_file", create, http.StatusOK, "")
	if got := f.contents("shared/created.txt"); got != "" || created["size"] != float64(0) {
		t.Fatalf("empty create: %q, %v", got, created)
	}
	create["request_id"], create["content"] = mcpFileTestRequestID(6), "colliding"
	f.call(token, "write_file", create, http.StatusOK, "CONFLICT")
	if f.contents("shared/created.txt") != "" {
		t.Fatal("create replaced an occupied destination")
	}
	f.app.cfg.MCP.ExclusiveWriteSources = []string{"Demo"}
	replace := map[string]any{"source": "Demo", "path": "/note.txt", "content": "replacement", "overwrite": true,
		"request_id": mcpFileTestRequestID(7)}
	f.call(token, "write_file", replace, http.StatusOK, "INVALID_ARGUMENT")
	replace["request_id"], replace["expected_hash"] = mcpFileTestRequestID(8), digest([]byte(before))
	replaced := f.call(token, "write_file", replace, http.StatusOK, "")
	if got := f.contents("shared/note.txt"); got != "replacement" || replaced["version"] == read["version"] {
		t.Fatalf("exclusive replacement returned %q, %v", got, replaced)
	}
	meta, err := os.Stat(filepath.Join(f.root, "shared", "note.txt"))
	if err != nil || meta.Mode().Perm() != 0640 {
		t.Fatalf("exclusive replacement did not preserve mode: %v %v", meta, err)
	}
	delete(edit, "save_as")
	edit["request_id"], edit["expected_version"] = mcpFileTestRequestID(9), read["version"]
	f.call(token, "edit_file", edit, http.StatusOK, "CONFLICT")
	edit["request_id"], edit["expected_version"], edit["old_str"] = mcpFileTestRequestID(10), replaced["version"], "replacement"
	f.call(token, "edit_file", edit, http.StatusOK, "")
	if f.contents("shared/note.txt") != "middle" {
		t.Fatal("exclusive edit did not publish its exact replacement")
	}
}

func TestMCPFilePublicationRechecksOpenedRevision(t *testing.T) {
	f := newMCPFileFixture(t)
	token := f.grant("241", "file-generation-recheck", "finder:read finder:create")
	grant, err := f.app.mcpBearer(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	original, err := f.app.mcpOpenFile(t.Context(), grant, "Demo", "/note.txt", policy.View)
	if err != nil {
		t.Fatal(err)
	}
	defer original.File.Close()
	disk := original.Source
	parent, err := disk.OpenWriteDir(source.FilesArea, "shared")
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	parentIdentity, err := parent.Self()
	if err != nil {
		t.Fatal(err)
	}
	stage, err := disk.OpenWriteDir(source.StageArea, ".")
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()
	staged, err := stage.Create("synthetic-mcp-stage", 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer staged.Close()
	if err := mcpStageFile(staged, original, false, []byte("synthetic copy")); err != nil {
		t.Fatal(err)
	}
	f.put("shared/incoming.txt", "incoming")
	if err := os.Rename(filepath.Join(f.root, "shared", "incoming.txt"), filepath.Join(f.root, "shared", "note.txt")); err != nil {
		t.Fatal(err)
	}
	bound := mcpFileMutation{source: "Demo", input: "/shared/note.txt", output: "/shared/edited.txt", edit: true}
	_, err = mcpPublishFile(disk, parent, stage, parentIdentity, "synthetic-mcp-stage", bound, original, staged)
	if code, _ := mcpErrorDetails(err); code != "CONFLICT" {
		t.Fatalf("publication accepted a replaced source: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "shared", "edited.txt")); !os.IsNotExist(err) {
		t.Fatalf("publication left a destination after conflict: %v", err)
	}
	if f.contents("shared/note.txt") != "incoming" {
		t.Fatal("conflict did not preserve the replacement")
	}
}

func TestMCPFileDownloadLiveGrantAndGeneration(t *testing.T) {
	f := newMCPFileFixture(t)
	read := f.grant("241", "file-download-no-scope", "finder:read")
	token := f.grant("241", "file-download", "finder:read finder:download")
	catalog := f.rpc(token, "tools/list", nil, http.StatusOK)
	tools := catalog["result"].(map[string]any)["tools"].([]any)
	var requiresID bool
	for _, entry := range tools {
		tool := entry.(map[string]any)
		if tool["name"] == "get_download_url" {
			required := tool["inputSchema"].(map[string]any)["required"].([]any)
			requiresID = slices.Contains(required, any("request_id"))
		}
	}
	if !requiresID {
		t.Fatal("MCP catalog does not require request_id for get_download_url")
	}
	args := map[string]any{"source": "Demo", "path": "/note.txt"}
	f.call(token, "get_download_url", args, http.StatusOK, "INVALID_ARGUMENT")
	args["request_id"] = "invalid-uuid"
	f.call(token, "get_download_url", args, http.StatusOK, "INVALID_ARGUMENT")
	args["request_id"] = mcpFileTestRequestID(11)
	f.call(read, "get_download_url", args, http.StatusForbidden, "")
	issue := func() string {
		t.Helper()
		result := f.call(token, "get_download_url", args, http.StatusOK, "")
		link := result["url"].(string)
		if !strings.HasPrefix(link, "https://finder.example.invalid/mcp/download?token=") {
			t.Fatalf("download did not use origin root: %s", link)
		}
		return link
	}
	first := issue()
	f.now.Add(1)
	if retry := issue(); retry != first {
		t.Fatalf("download retry issued a different link: %s", retry)
	}
	download := f.get(first, "bytes=0-2", http.StatusPartialContent)
	body := []byte(f.contents("shared/note.txt"))
	if !bytes.Equal(download.Body.Bytes(), body[:3]) || download.Header().Get("Content-Range") != fmt.Sprintf("bytes 0-2/%d", len(body)) ||
		download.Header().Get("Cache-Control") != "private, no-store" || download.Header().Get("Referrer-Policy") != "no-referrer" ||
		!strings.HasPrefix(download.Header().Get("Content-Disposition"), "attachment;") {
		t.Fatalf("unexpected download body or headers: %v, %q", download.Header(), download.Body.Bytes())
	}
	original := filepath.Join(f.root, "shared", "note.txt")
	meta, err := os.Stat(original)
	if err != nil {
		t.Fatal(err)
	}
	f.put("shared/new.txt", f.contents("shared/note.txt"))
	temp := filepath.Join(f.root, "shared", "new.txt")
	if err := os.Chtimes(temp, meta.ModTime(), meta.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(temp, original); err != nil {
		t.Fatal(err)
	}
	f.get(first, "", http.StatusNotFound)
	f.call(token, "get_download_url", args, http.StatusOK, "CONFLICT")
	args["request_id"] = mcpFileTestRequestID(12)
	link := issue()
	f.exec(`UPDATE path_acls SET rights=? WHERE user_id='241' AND is_scope=1`, policy.View)
	f.get(link, "", http.StatusNotFound)
	f.call(token, "get_download_url", args, http.StatusOK, "FORBIDDEN")
	f.exec(`UPDATE path_acls SET rights=? WHERE user_id='241' AND is_scope=1`, policy.All)
	args["expires_in"], args["request_id"] = 1, mcpFileTestRequestID(13)
	short := issue()
	f.now.Add(1)
	f.get(short, "", http.StatusNotFound)
	if retry := issue(); retry != short {
		t.Fatal("retry changed the lifetime of an expired download")
	}
	f.exec("UPDATE mcp_grants SET revoked_at=? WHERE id='file-download'", f.now.Load())
	f.get(link, "", http.StatusNotFound)
	f.call(token, "get_download_url", args, http.StatusUnauthorized, "")
}

func TestMCPShareLifecycleAcrossMCPAndPublicHTTP(t *testing.T) {
	f := newMCPFileFixture(t)
	share := f.grant("241", "share-manage", "finder:share")
	revoke := f.grant("241", "share-revoke", "finder:revoke")
	other := f.grant("242", "share-other", "finder:share finder:revoke")
	first := f.call(share, "create_share", map[string]any{"source": "Demo", "path": "/note.txt",
		"password": "synthetic", "request_id": mcpFileTestRequestID(21)}, http.StatusOK, "")
	id := first["share_id"].(string)
	public := "https://finder.example.invalid/finder/public/api/share/info?hash=" + url.QueryEscape(id)
	if first["url"] != "https://finder.example.invalid/finder/public/share/"+id+"/" || first["status"] != "active" {
		t.Fatalf("unexpected create result: %v", first)
	}
	f.get(public, "", http.StatusOK)
	upload := f.call(share, "create_share", map[string]any{"source": "Demo", "path": "/", "allow_upload": true,
		"upload_only": true, "max_upload_size": 4, "request_id": mcpFileTestRequestID(22)}, http.StatusOK, "")
	uploadID := upload["share_id"].(string)
	if upload["upload_only"] != true || upload["allow_upload"] != true || upload["max_upload_size"] != float64(4) {
		t.Fatalf("unexpected upload share result: %v", upload)
	}

	page := f.call(revoke, "list_shares", map[string]any{"limit": 1}, http.StatusOK, "")
	more := f.call(revoke, "list_shares", map[string]any{"limit": 1, "cursor": page["next_cursor"]}, http.StatusOK, "")
	gotIDs := []string{}
	for _, page := range []map[string]any{page, more} {
		for _, row := range page["items"].([]any) {
			item := row.(map[string]any)
			if item["url"] != nil || item["password"] != nil {
				t.Fatalf("share list returned private data: %v", item)
			}
			gotIDs = append(gotIDs, item["share_id"].(string))
		}
	}
	if len(gotIDs) != 2 || !slices.Contains(gotIDs, id) || !slices.Contains(gotIDs, uploadID) || more["next_cursor"] != nil {
		t.Fatalf("unexpected share pages: %v, %v", page, more)
	}
	updated := f.call(share, "update_share", map[string]any{"share_id": id, "max_downloads": 2,
		"request_id": mcpFileTestRequestID(23)}, http.StatusOK, "")
	if updated["max_downloads"] != float64(2) || updated["url"] != nil {
		t.Fatalf("unexpected update result: %v", updated)
	}
	f.call(revoke, "list_shares", map[string]any{"limit": 1, "cursor": page["next_cursor"]}, http.StatusOK, "CURSOR_EXPIRED")
	revokeArgs := map[string]any{"share_id": id, "request_id": mcpFileTestRequestID(24)}
	f.call(share, "revoke_share", revokeArgs, http.StatusForbidden, "")
	f.call(other, "revoke_share", revokeArgs, http.StatusOK, "NOT_FOUND")
	stopped := f.call(revoke, "revoke_share", revokeArgs, http.StatusOK, "")
	if stopped["revoked"] != true {
		t.Fatalf("unexpected revoke response: %v", stopped)
	}
	f.get(public, "", http.StatusNotFound)
	f.call(revoke, "revoke_share", revokeArgs, http.StatusOK, "")
	listed := f.call(revoke, "list_shares", map[string]any{"source": "Demo", "path": "/note.txt"}, http.StatusOK, "")
	items := listed["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["status"] != "revoked" {
		t.Fatalf("expected revoked share in list: %v", listed)
	}
}

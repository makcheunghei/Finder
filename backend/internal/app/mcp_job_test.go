package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/store"
)

type mcpJobFixture struct {
	t      *testing.T
	app    *App
	server *httptest.Server
	origin string
	root   string
	cfg    Config
	now    atomic.Int64
	bearer string
	cookie *http.Cookie
}

const mcpJobTestPassword = "synthetic-mcp-jobs-password"

func newMCPJobFixture(t *testing.T) *mcpJobFixture {
	t.Helper()
	temp := t.TempDir()
	f := &mcpJobFixture{t: t, root: filepath.Join(temp, "files"), server: httptest.NewUnstartedServer(nil)}
	f.origin = "https://" + f.server.Listener.Addr().String()
	f.now.Store(time.Now().Unix())
	if err := os.Mkdir(f.root, 0700); err != nil {
		t.Fatal(err)
	}
	f.cfg = Config{BaseURL: "/finder/", PublicURL: f.origin + "/finder/", Database: filepath.Join(temp, "finder.sqlite"),
		MCP:            MCPConfig{Enabled: true, ResourceURL: f.origin + "/mcp"},
		BootstrapAdmin: BootstrapAdmin{Username: "admin", PasswordEnv: "FINDER_MCP_JOB_TEST"},
		Sources:        []SourceConfig{{Name: "Demo", Files: f.root, Trash: filepath.Join(temp, "trash")}},
	}
	f.open()
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { f.app.ServeHTTP(w, r) })
	f.server.StartTLS()
	t.Cleanup(func() {
		f.server.Close()
		if err := f.app.Close(); err != nil {
			t.Error(err)
		}
	})
	login := f.request(http.MethodPost, "/finder/api/auth/login?username=admin&session=finder-web", "", "", nil, map[string]string{"X-Password": mcpJobTestPassword})
	if login.Code != http.StatusNoContent {
		t.Fatalf("login HTTP %d: %s", login.Code, login.Body.String())
	}
	for _, cookie := range login.Result().Cookies() {
		if cookie.Name == mainCookie {
			f.cookie = cookie
		}
	}
	if f.cookie == nil {
		t.Fatal("missing browser cookie")
	}
	f.bearer = f.issuePAT()
	return f
}

func (f *mcpJobFixture) open() {
	f.t.Helper()
	a, err := Open(f.t.Context(), f.cfg, Dependencies{
		Now:       func() time.Time { return time.Unix(f.now.Load(), 0) },
		LookupEnv: func(string) (string, bool) { return mcpJobTestPassword, true },
	})
	if err != nil {
		f.t.Fatal(err)
	}
	f.app = a
}

func (f *mcpJobFixture) request(method, path, body, contentType string, cookie *http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, f.origin+path, strings.NewReader(body))
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	f.app.ServeHTTP(rec, req)
	return rec
}

func (f *mcpJobFixture) issuePAT() string {
	f.t.Helper()
	b := f.request(http.MethodPost, "/finder/api/finder/mcp/tokens",
		`{"name":"jobs fixture","preset":"inherit","extra_scopes":["finder:purge","finder:admin"]}`, "application/json",
		f.cookie, map[string]string{"Origin": f.origin, "X-Finder-Username": "admin"})
	if b.Code != http.StatusCreated && b.Code != http.StatusOK {
		f.t.Fatalf("issue PAT HTTP %d: %s", b.Code, b.Body.String())
	}
	payload := adminTestJSON[map[string]any](f.t, b)
	token, _ := payload["token"].(string)
	if token == "" {
		f.t.Fatal("no synthetic PAT")
	}
	return token
}

func (f *mcpJobFixture) call(token, name string, args map[string]any, wantCode string) map[string]any {
	f.t.Helper()
	params := map[string]any{"name": name, "arguments": args}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
	if err != nil {
		f.t.Fatal(err)
	}
	b := f.request(http.MethodPost, "/mcp", string(body), "application/json", nil, map[string]string{
		"Authorization": "Bearer " + token, "Accept": "application/json", mcpProtocolHeader: mcpLegacyVersion,
	})
	if b.Code != http.StatusOK {
		f.t.Fatalf("%s HTTP %d: %s", name, b.Code, b.Body.String())
	}
	result := adminTestJSON[struct {
		Result struct {
			Error bool           `json:"isError"`
			Body  map[string]any `json:"structuredContent"`
		}
	}](f.t, b).Result
	if wantCode == "" {
		if result.Error || result.Body == nil {
			f.t.Fatalf("%s: %s", name, b.Body.String())
		}
	} else {
		item, _ := result.Body["error"].(map[string]any)
		if !result.Error || item["code"] != wantCode {
			f.t.Fatalf("%s: want %s, got %s", name, wantCode, b.Body.String())
		}
	}
	return result.Body
}

func (f *mcpJobFixture) start(name string, args map[string]any) string {
	f.t.Helper()
	args["request_id"] = jobs.NewID()
	return f.call(f.bearer, name, args, "")["job_id"].(string)
}

func (f *mcpJobFixture) wait(id, state string) map[string]any {
	f.t.Helper()
	timeout := time.Now().Add(6 * time.Second)
	for {
		out := f.call(f.bearer, "get_job_status", map[string]any{"job_id": id}, "")
		if out["state"] == state {
			return out
		}
		if time.Now().After(timeout) {
			f.t.Fatalf("want %s, got %+v", state, out)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *mcpJobFixture) put(name, value string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.root, name), []byte(value), 0600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *mcpJobFixture) verify(name, want string) {
	f.t.Helper()
	got, err := os.ReadFile(filepath.Join(f.root, name))
	if string(got) != want || err != nil {
		f.t.Fatalf("%s: got %q (%v), want %q", name, got, err, want)
	}
}

func (f *mcpJobFixture) trashed(name string) (string, string) {
	f.t.Helper()
	id := f.start("delete_item", map[string]any{"items": []map[string]any{{"source": "Demo", "path": name}}})
	f.wait(id, "completed")
	page := f.call(f.bearer, "list_trash", map[string]any{"source": "Demo"}, "")
	for _, row := range page["items"].([]any) {
		item := row.(map[string]any)
		if item["original_path"] == name {
			return id, item["trash_id"].(string)
		}
	}
	f.t.Fatalf("%s was absent in Trash: %v", name, page)
	return "", ""
}

func mcpTestTransfer(from, to string) map[string]any {
	return map[string]any{"from_source": "Demo", "from_path": from, "to_source": "Demo", "to_path": to}
}

func TestMCPJobWorkflowOnTemporarySource(t *testing.T) {
	f := newMCPJobFixture(t)
	f.put("letter.txt", "fixture contents")
	mkdir := map[string]any{"request_id": jobs.NewID(), "source": "Demo", "path": "/Nested/Sub", "recursive": true}
	if got := f.call(f.bearer, "create_directory", mkdir, ""); got["path"] != "/Nested/Sub" {
		t.Fatal(got)
	}
	copyArgs := map[string]any{"request_id": jobs.NewID(), "items": []map[string]any{
		mcpTestTransfer("/letter.txt", "/Nested/Sub/a.txt"), mcpTestTransfer("/letter.txt", "/Nested/Sub/b.txt"),
	}}
	copyID := f.call(f.bearer, "copy_item", copyArgs, "")["job_id"].(string)
	f.wait(copyID, "completed")
	if err := f.app.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	if got := f.call(f.bearer, "copy_item", copyArgs, ""); got["job_id"] != copyID {
		t.Fatalf("replay created another job: %v", got)
	}
	copyArgs["items"] = []map[string]any{mcpTestTransfer("/letter.txt", "/other.txt")}
	f.call(f.bearer, "copy_item", copyArgs, "CONFLICT")
	f.verify("Nested/Sub/a.txt", "fixture contents")
	moveID := f.start("move_item", map[string]any{"items": []map[string]any{mcpTestTransfer("/Nested/Sub/a.txt", "/moved.txt")}})
	f.wait(moveID, "completed")
	f.verify("moved.txt", "fixture contents")

	first := f.call(f.bearer, "get_job_status", map[string]any{"job_id": copyID, "limit": 1}, "")
	if first["truncated"] != true || first["next_cursor"] == nil {
		t.Fatal(first)
	}
	last := f.call(f.bearer, "get_job_status", map[string]any{"job_id": copyID, "limit": 1, "cursor": first["next_cursor"]}, "")
	if last["truncated"] != false || len(last["items"].([]any)) != 1 {
		t.Fatal(last)
	}
	f.call(f.bearer, "get_job_status", map[string]any{"job_id": moveID, "cursor": first["next_cursor"]}, "CURSOR_EXPIRED")
	if got := f.call(f.bearer, "list_jobs", map[string]any{"source": "Demo", "kind": "copy", "state": "completed"}, ""); len(got["items"].([]any)) != 1 {
		t.Fatal(got)
	}

	_, trashID := f.trashed("/moved.txt")
	restoreID := f.start("restore_item", map[string]any{"items": []map[string]any{{"trash_id": trashID}}})
	f.wait(restoreID, "completed")
	f.verify("moved.txt", "fixture contents")
	trashJob, _ := f.trashed("/moved.txt")
	undoArgs := map[string]any{"job_id": trashJob, "action": "undo", "request_id": jobs.NewID()}
	undo := f.call(f.bearer, "control_job", undoArgs, "")["restore_job_id"].(string)
	f.wait(undo, "completed")
	f.verify("moved.txt", "fixture contents")
	if replay := f.call(f.bearer, "control_job", undoArgs, ""); replay["restore_job_id"] != undo {
		t.Fatal(replay)
	}
	conflict := f.start("copy_item", map[string]any{"items": []map[string]any{mcpTestTransfer("/letter.txt", "/moved.txt")}})
	failed := f.wait(conflict, "failed")
	token := failed["conflict"].(map[string]any)["token"]
	f.call(f.bearer, "control_job", map[string]any{"job_id": conflict, "action": "resolve", "token": token,
		"choice": "keepBoth", "request_id": jobs.NewID()}, "")
	f.wait(conflict, "completed")

	pack := f.start("compress_items", map[string]any{"source": "Demo", "paths": []string{"/moved.txt"}, "dest_path": "/made.zip", "format": "zip"})
	f.wait(pack, "completed")
	extract := f.start("extract_archive", map[string]any{"source": "Demo", "archive_path": "/made.zip", "dest_path": "/Extracted"})
	f.wait(extract, "completed")
	f.verify("Extracted/moved.txt", "fixture contents")
	index := f.start("trigger_reindex", map[string]any{"source": "Demo", "path": "/Extracted"})
	f.wait(index, "completed")

	// A saved result still requires the original operation's path rights.
	copyArgs["items"] = []map[string]any{
		mcpTestTransfer("/letter.txt", "/Nested/Sub/a.txt"), mcpTestTransfer("/letter.txt", "/Nested/Sub/b.txt"),
	}
	_, err := f.app.db.Writer.ExecContext(t.Context(),
		`INSERT INTO path_acls(source,path,user_id,rights,is_scope) VALUES('Demo','/Nested/Sub/b.txt','1',?,0)`, policy.View)
	if err != nil {
		t.Fatal(err)
	}
	f.call(f.bearer, "copy_item", copyArgs, "FORBIDDEN")
	f.wait(copyID, "completed")
}

func TestMCPPurgeBrowserGrantBinding(t *testing.T) {
	f := newMCPJobFixture(t)
	f.put("purge.txt", "a harmless fixture")
	f.put("keep.txt", "a different fixture")
	_, trashID := f.trashed("/purge.txt")
	_, keepID := f.trashed("/keep.txt")
	items := func(id string) []map[string]any { return []map[string]any{{"trash_id": id}} }
	preview := f.call(f.bearer, "delete_item", map[string]any{"permanent": true, "dry_run": true, "items": items(trashID)}, "")
	link := strings.TrimPrefix(preview["confirmation_url"].(string), f.origin)
	confirmID := filepath.Base(link)
	use := func(id string) map[string]any {
		return map[string]any{"request_id": jobs.NewID(), "permanent": true, "confirmation_id": confirmID, "items": items(id)}
	}
	f.call(f.bearer, "delete_item", use(trashID), "CONFIRMATION_REQUIRED")
	b := f.request(http.MethodGet, link, "", "", nil, map[string]string{"Authorization": "Bearer " + f.bearer})
	if b.Code != http.StatusUnauthorized {
		t.Fatalf("Bearer accepted for confirmation: HTTP %d", b.Code)
	}
	b = f.request(http.MethodGet, link, "", "", f.cookie, nil)
	if b.Code != http.StatusOK || b.Header().Get("Referrer-Policy") != "no-referrer" || !strings.Contains(b.Body.String(), "purge.txt") {
		t.Fatalf("invalid confirmation page: HTTP %d %s", b.Code, b.Body.String())
	}
	csrf := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(b.Body.String())
	if len(csrf) != 2 {
		t.Fatal("confirmation form has no CSRF value")
	}
	body := url.Values{"csrf": {csrf[1]}}.Encode()
	post := func(origin, site, form string) *httptest.ResponseRecorder {
		return f.request(http.MethodPost, link, form, "application/x-www-form-urlencoded", f.cookie,
			map[string]string{"Origin": origin, "Sec-Fetch-Site": site})
	}
	for _, invalid := range []*httptest.ResponseRecorder{
		post("null", "cross-site", body), post("null", "", body), post("null", "same-origin", "csrf=wrong"),
		post("https://other.invalid", "cross-site", body),
	} {
		if invalid.Code != http.StatusForbidden {
			t.Fatalf("invalid form POST HTTP %d: %s", invalid.Code, invalid.Body.String())
		}
	}
	if approved := post("null", "same-origin", body); approved.Code != http.StatusOK || !strings.Contains(approved.Body.String(), confirmID) {
		t.Fatalf("ordinary form: HTTP %d %s", approved.Code, approved.Body.String())
	}
	f.call(f.issuePAT(), "delete_item", use(trashID), "CONFIRMATION_REQUIRED")
	f.call(f.bearer, "delete_item", use(keepID), "CONFIRMATION_REQUIRED")
	purge := use(trashID)
	job := f.call(f.bearer, "delete_item", purge, "")["job_id"].(string)
	f.wait(job, "completed")
	if replay := f.call(f.bearer, "delete_item", purge, ""); replay["job_id"] != job {
		t.Fatal(replay)
	}
	f.call(f.bearer, "delete_item", use(trashID), "CONFIRMATION_REQUIRED")
	trashPage := f.call(f.bearer, "list_trash", map[string]any{}, "")
	left := trashPage["items"].([]any)
	if len(left) != 1 || left[0].(map[string]any)["trash_id"] != keepID {
		t.Fatalf("purge changed other items: %v", trashPage)
	}
}

func TestMCPJobGrantRevalidatedAtTransferCheckpoint(t *testing.T) {
	f := newMCPJobFixture(t)
	// Use the actual transfer delegate and revoke at the first chunk checkpoint
	// after it started copying. The worker wrapper has already admitted the task.
	data := bytes.Repeat([]byte("fixture"), 2<<20)
	f.put("large.txt", string(data))
	g, err := f.app.mcpBearer(t.Context(), f.bearer)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.app.closeJobs(); err != nil {
		t.Fatal(err)
	}
	var jobID string
	item := jobs.Item{FromSource: "Demo", FromPath: "/large.txt", ToSource: "Demo", ToPath: "/dest.txt"}
	scopes := []string{mcpJobRead, mcpJobCreate}
	err = store.Write(t.Context(), f.app.db.Writer, func(tx *sql.Tx) error {
		acl, err := f.app.policy.Snapshot(t.Context(), g.Actor)
		if err != nil {
			return err
		}
		jobID, err = f.app.insertMCPJob(t.Context(), tx, g, acl, jobs.Request{
			RequestID: jobs.NewID(), Kind: "copy", Items: []jobs.Item{item},
		}, scopes)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	revoked := false
	task := jobs.Task{JobID: jobID, Actor: g.Actor, Kind: "copy", Item: item, Checkpoint: func(ctx context.Context, progress jobs.Progress) error {
		if !revoked && progress.Copied > 0 {
			revoked = true
			_, err := f.app.db.Writer.ExecContext(ctx, "UPDATE mcp_grants SET revoked_at=? WHERE id=?", f.now.Load(), g.ID)
			return err
		}
		return nil
	}}
	if _, err := f.app.executeJob(t.Context(), task); err == nil || !revoked {
		t.Fatalf("transfer did not halt at revocation, revoked=%v err=%v", revoked, err)
	}
	for _, test := range []jobs.Task{task, {
		JobID: jobID, Kind: "copy", Item: item, Actor: g.Actor, Recovering: true,
	}, {
		JobID: jobID, Kind: "copy", Item: item, Actor: g.Actor, Canceling: true,
	}} {
		if _, err := f.app.executeJob(t.Context(), test); err == nil {
			t.Fatal("revoked execution admitted")
		}
	}
	if _, err := os.Stat(filepath.Join(f.root, "dest.txt")); !os.IsNotExist(err) {
		t.Fatal(fmt.Errorf("destination published after grant revocation: %w", err))
	}
}

func TestMCPJobReceiptEncryptionAndReopen(t *testing.T) {
	f := newMCPJobFixture(t)
	f.put("job-receipt-fixture.txt", "synthetic receipt check")
	jobID, _ := f.trashed("/job-receipt-fixture.txt")
	requestID := jobs.NewID()
	args := map[string]any{"job_id": jobID, "action": "undo", "request_id": requestID}
	result := f.call(f.bearer, "control_job", args, "")
	restoreID := result["restore_job_id"].(string)
	f.wait(restoreID, "completed")

	ctx := t.Context()
	var owner, grantID, columnType string
	var requestHash, ciphertext []byte
	err := f.app.db.Reader.QueryRowContext(ctx, `SELECT owner_id,grant_id,request_hash,typeof(result),result
		FROM finder_mcp_job_requests WHERE request_id=? AND job_id=?`, requestID, jobID).
		Scan(&owner, &grantID, &requestHash, &columnType, &ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	if columnType != "blob" || json.Valid(ciphertext) {
		t.Fatal("the job receipt is not stored as an encrypted BLOB")
	}
	plaintext, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := f.app.mcpOpenRequestResult(owner, grantID, requestID,
		mcpJobReceiptDomain("control_job", jobID), requestHash, ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	openedJSON, err := json.Marshal(opened)
	if err != nil || !bytes.Equal(openedJSON, plaintext) {
		t.Fatal("the job receipt did not open to the accepted RPC result")
	}
	for _, domain := range []string{"control_job", mcpJobReceiptDomain("control_job", restoreID)} {
		if _, err := f.app.mcpOpenRequestResult(owner, grantID, requestID, domain, requestHash, ciphertext); err == nil {
			t.Fatal("the job receipt opened outside its job and domain")
		}
	}

	assertOnDisk := func(file string) {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, plaintext) || bytes.Contains(raw, []byte(`"restore_job_id":"`+restoreID+`"`)) {
			t.Fatalf("plaintext RPC result found in %s", filepath.Base(file))
		}
		if !bytes.Contains(raw, ciphertext) {
			t.Fatalf("encrypted receipt absent from %s", filepath.Base(file))
		}
	}
	assertOnDisk(f.cfg.Database + "-wal")
	var busy, logged, checkpointed int
	if err := f.app.db.Writer.QueryRowContext(ctx, "PRAGMA wal_checkpoint(FULL)").Scan(&busy, &logged, &checkpointed); err != nil || busy != 0 {
		t.Fatalf("could not checkpoint the fixture WAL: busy=%d, error=%v", busy, err)
	}
	assertOnDisk(f.cfg.Database)

	if err := f.app.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	if replay := f.call(f.bearer, "control_job", args, ""); replay["job_id"] != jobID || replay["restore_job_id"] != restoreID {
		t.Fatal("reopening the database changed the accepted job IDs")
	}
	args["action"] = "cancel"
	f.call(f.bearer, "control_job", args, "CONFLICT")
	args["action"] = "undo"
	if _, err := f.app.db.Writer.ExecContext(ctx, "UPDATE mcp_grants SET revoked_at=? WHERE id=?", f.now.Load(), grantID); err != nil {
		t.Fatal(err)
	}
	request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "control_job", "arguments": args}})
	if err != nil {
		t.Fatal(err)
	}
	replay := f.request(http.MethodPost, "/mcp", string(request), "application/json", nil, map[string]string{
		"Authorization": "Bearer " + f.bearer, "Accept": "application/json", mcpProtocolHeader: mcpLegacyVersion,
	})
	if replay.Code != http.StatusUnauthorized {
		t.Fatalf("revoked replay returned HTTP %d", replay.Code)
	}
}

package app

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const mcpTransportTestPassword = "synthetic-mcp-passphrase"

type mcpTransportTestFixture struct {
	app   *App
	cfg   Config
	login string
	root  string
}

func newMCPTransportTestFixture(t *testing.T, publicURL string) *mcpTransportTestFixture {
	t.Helper()
	if publicURL == "" {
		publicURL = "https://finder.example.invalid/finder/"
	}
	temp := t.TempDir()
	files := filepath.Join(temp, "files")
	if err := os.MkdirAll(filepath.Join(files, "Team"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files, "note.txt"), []byte("fixture note\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f := &mcpTransportTestFixture{
		root: files,
		cfg: Config{
			BaseURL: "/finder/", PublicURL: publicURL, Database: filepath.Join(temp, "finder.sqlite"),
			Sources:        []SourceConfig{{Name: "Demo", Files: files, Trash: filepath.Join(temp, "trash")}},
			BootstrapAdmin: BootstrapAdmin{Username: "fixture-admin", PasswordEnv: "FINDER_MCP_TRANSPORT_FIXTURE"},
			MCP:            MCPConfig{Enabled: true},
		},
	}
	f.open(t)
	t.Cleanup(func() {
		if err := f.app.Close(); err != nil {
			t.Error(err)
		}
	})
	response := webTestRequest(f.app, http.MethodPost, "/finder/api/auth/login?username=fixture-admin&session=native",
		map[string]string{"X-Password": mcpTransportTestPassword})
	if response.Code != http.StatusOK {
		t.Fatalf("native fixture login: HTTP %d", response.Code)
	}
	f.login = strings.TrimSpace(response.Body.String())
	return f
}

func (f *mcpTransportTestFixture) open(t *testing.T) {
	t.Helper()
	app, err := Open(t.Context(), f.cfg, Dependencies{LookupEnv: func(name string) (string, bool) {
		return mcpTransportTestPassword, name == "FINDER_MCP_TRANSPORT_FIXTURE"
	}})
	if err != nil {
		t.Fatal(err)
	}
	f.app = app
}

func (f *mcpTransportTestFixture) issue(t *testing.T, preset, extra string) (string, string) {
	t.Helper()
	body := strings.NewReader(`{"name":"Fixture","preset":"` + preset + `","extra_scopes":` + extra + `}`)
	r := httptest.NewRequest(http.MethodPost, "/finder/api/finder/mcp/tokens", body)
	r.Header.Set("Authorization", "Bearer "+f.login)
	r.Header.Set("X-Finder-Username", "fixture-admin")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.app.ServeHTTP(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("issue synthetic PAT: HTTP %d", w.Code)
	}
	var issued struct {
		Token      string `json:"token"`
		Credential struct {
			ID string `json:"id"`
		} `json:"credential"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &issued); err != nil || issued.Token == "" || issued.Credential.ID == "" {
		t.Fatal("invalid fixture credential response", err)
	}
	return issued.Token, issued.Credential.ID
}

func (f *mcpTransportTestFixture) revoke(t *testing.T, grant string) {
	t.Helper()
	w := webTestRequest(f.app, http.MethodDelete, "/finder/api/finder/mcp/tokens/"+grant, map[string]string{
		"Authorization": "Bearer " + f.login, "X-Finder-Username": "fixture-admin",
	})
	if w.Code != http.StatusNoContent {
		t.Fatalf("revoke fixture PAT: HTTP %d", w.Code)
	}
}

func mcpTransportRequest(t *testing.T, target, token, version, name string, body map[string]any) *http.Request {
	t.Helper()
	wire, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, bytes.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if version != "" {
		r.Header.Set(mcpProtocolHeader, version)
	}
	if version == mcpCurrentVersion {
		r.Header.Set("Mcp-Method", body["method"].(string))
		if name != "" {
			r.Header.Set("Mcp-Name", name)
		}
	}
	return r
}

func mcpTransportModernBody(method string, params map[string]any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	params["_meta"] = map[string]any{
		mcpMetadataKey + "protocolVersion": mcpCurrentVersion, mcpMetadataKey + "clientCapabilities": map[string]any{},
	}
	return map[string]any{"jsonrpc": "2.0", "id": 9007199254740993, "method": method, "params": params}
}

func mcpTransportNewPayload(tool string, args map[string]any) map[string]any {
	return mcpTransportModernBody("tools/call", map[string]any{"name": tool, "arguments": args})
}

func (f *mcpTransportTestFixture) request(t *testing.T, token, version, name string, body map[string]any, status int) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	r := mcpTransportRequest(t, f.app.mcpResourceURL(), token, version, name, body)
	w := httptest.NewRecorder()
	f.app.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("MCP %v: HTTP %d, wanted %d: %.250s", body["method"], w.Code, status, w.Body.String())
	}
	var parsed map[string]any
	if w.Body.Len() != 0 {
		if err := mcpDecode(w.Body, &parsed); err != nil {
			t.Fatal(err)
		}
	}
	return w, parsed
}

func mcpTransportResult(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	result, ok := body["result"].(map[string]any)
	if !ok {
		t.Fatalf("missing RPC result %v", body)
	}
	return result
}

func TestMCPTransportRootRoutesAndProfiles(t *testing.T) {
	f := newMCPTransportTestFixture(t, "")
	pat, _ := f.issue(t, "read", `[]`)
	for _, path := range []string{mcpProtectedResource, mcpAuthMetadata} {
		w := webTestRequest(f.app, http.MethodGet, path, nil)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "https://finder.example.invalid") ||
			strings.Contains(w.Body.String(), "/finder/mcp") {
			t.Fatalf("root discovery %s: HTTP %d %s", path, w.Code, w.Body.String())
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		w := webTestRequest(f.app, method, "/mcp", nil)
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "POST" {
			t.Fatalf("%s /mcp = %d", method, w.Code)
		}
	}
	if w := webTestRequest(f.app, http.MethodPost, "/finder/mcp", nil); w.Code == http.StatusUnauthorized {
		t.Fatal("RPC was exposed under the Finder mount")
	}
	init := map[string]any{
		"jsonrpc": "2.0", "id": "init", "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
			"clientInfo": map[string]any{"name": "codex-mcp-client", "version": "0.172.0"},
		},
	}
	w, body := f.request(t, pat, "", "", init, http.StatusOK)
	if result := mcpTransportResult(t, body); w.Header().Get(mcpProtocolHeader) != mcpLegacyVersion ||
		result["protocolVersion"] != mcpLegacyVersion || w.Header().Get("Mcp-Session-Id") != "" {
		t.Fatalf("unexpected Codex profile %s", w.Header())
	}
	init["params"].(map[string]any)["protocolVersion"] = "2025-03-26"
	w, body = f.request(t, pat, "2025-03-26", "", init, http.StatusOK)
	if result := mcpTransportResult(t, body); w.Header().Get(mcpProtocolHeader) != mcpLegacyVersion ||
		result["protocolVersion"] != mcpLegacyVersion {
		t.Fatalf("old initialize proposal selected an old execution profile: %v", body)
	}
	f.request(t, pat, mcpLegacyVersion, "", map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}, http.StatusAccepted)
	discover := mcpTransportModernBody("server/discover", nil)
	w, body = f.request(t, "", mcpCurrentVersion, "", discover, http.StatusUnauthorized)
	if !strings.Contains(w.Header().Get("WWW-Authenticate"), "https://finder.example.invalid"+mcpProtectedResource) {
		t.Fatal("missing origin-root OAuth discovery challenge")
	}
	f.request(t, f.login, mcpCurrentVersion, "", discover, http.StatusUnauthorized)
	_, body = f.request(t, pat, mcpCurrentVersion, "", discover, http.StatusOK)
	if body["id"] != json.Number("9007199254740993") ||
		mcpTransportResult(t, body)["resultType"] != "complete" {
		t.Fatalf("unexpected modern discovery %v", body)
	}
	if versions := mcpTransportResult(t, body)["supportedVersions"]; !reflect.DeepEqual(versions, []any{mcpCurrentVersion, mcpLegacyVersion}) {
		t.Fatalf("unexpected advertised execution profiles: %v", versions)
	}
	_, body = f.request(t, pat, "2000-01-01", "", discover, http.StatusBadRequest)
	if failure := body["error"].(map[string]any); failure["code"] != json.Number("-32022") {
		t.Fatalf("unexpected version error %v", body)
	}
	read := mcpTransportNewPayload("read_file", map[string]any{"source": "Demo", "path": "/note.txt"})
	_, body = f.request(t, pat, mcpCurrentVersion, "write_file", read, http.StatusBadRequest)
	if body["error"].(map[string]any)["code"] != json.Number("-32020") {
		t.Fatalf("unexpected header mismatch %v", body)
	}
	w = httptest.NewRecorder()
	wrongOrigin := mcpTransportRequest(t, f.app.mcpResourceURL(), pat, mcpCurrentVersion, "read_file", read)
	wrongOrigin.Header.Set("Origin", "https://fixture.other.invalid")
	f.app.ServeHTTP(w, wrongOrigin)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin MCP returned %d", w.Code)
	}
	_, body = f.request(t, pat, mcpCurrentVersion, "read_file", read, http.StatusOK)
	result := mcpTransportResult(t, body)["structuredContent"].(map[string]any)
	if result["content"] != "fixture note\n" {
		t.Fatalf("read_file fixture result %v", result)
	}
	_, body = f.request(t, pat, mcpCurrentVersion, "", mcpTransportModernBody("tools/list", nil), http.StatusOK)
	for _, item := range mcpTransportResult(t, body)["tools"].([]any) {
		if tool := item.(map[string]any); tool["name"] == "write_file" || tool["outputSchema"] == nil {
			t.Fatalf("invalid read-only tool catalog entry %v", tool)
		}
	}
	write := mcpTransportNewPayload("write_file", map[string]any{"source": "Demo", "path": "/not-created"})
	w, _ = f.request(t, pat, mcpCurrentVersion, "write_file", write, http.StatusForbidden)
	if !strings.Contains(w.Header().Get("WWW-Authenticate"), `error="insufficient_scope"`) ||
		!strings.Contains(w.Header().Get("WWW-Authenticate"), `scope="finder:create"`) {
		t.Fatal("missing scope challenge")
	}
	_, body = f.request(t, pat, mcpCurrentVersion, mcpBrowseInfoURI,
		mcpTransportModernBody("resources/read", map[string]any{"uri": mcpBrowseInfoURI}), http.StatusOK)
	if len(mcpTransportResult(t, body)["contents"].([]any)) != 1 {
		t.Fatal("Finder info resource was not dispatched")
	}
	full, _ := f.issue(t, "inherit", `["finder:download","finder:share","finder:revoke","finder:purge","finder:admin"]`)
	_, body = f.request(t, full, mcpCurrentVersion, "", mcpTransportModernBody("tools/list", nil), http.StatusOK)
	if tools := mcpTransportResult(t, body)["tools"].([]any); len(tools) != 28 {
		t.Fatalf("admin grant has %d visible tools, wanted 28", len(tools))
	}
}

func TestMCPTransportRejectsBatchesAndOldRequests(t *testing.T) {
	f := newMCPTransportTestFixture(t, "")
	pat, _ := f.issue(t, "inherit", `[]`)
	const requestID = "00000000-0000-4000-8000-000000000744"
	call := map[string]any{
		"jsonrpc": "2.0", "id": "write", "method": "tools/call",
		"params": map[string]any{
			"name": "write_file", "arguments": map[string]any{
				"source": "Demo", "path": "/batch.txt", "content": "fixture", "request_id": requestID,
			},
		},
	}
	batchFor := func(version string) []byte {
		t.Helper()
		request := call
		if version == mcpCurrentVersion {
			request = mcpTransportModernBody("tools/call", map[string]any{
				"name": "write_file", "arguments": call["params"].(map[string]any)["arguments"],
			})
		}
		batch, err := json.Marshal([]any{request, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}})
		if err != nil {
			t.Fatal(err)
		}
		return batch
	}
	for _, version := range []string{"", "2025-03-26", "2025-06-18", mcpLegacyVersion, mcpCurrentVersion, "2000-01-01"} {
		r := httptest.NewRequest(http.MethodPost, f.app.mcpResourceURL(), bytes.NewReader(batchFor(version)))
		r.Header.Set("Authorization", "Bearer "+pat)
		r.Header.Set("Content-Type", "application/json")
		if version != "" {
			r.Header.Set(mcpProtocolHeader, version)
		}
		if version == mcpCurrentVersion {
			r.Header.Set("Mcp-Method", "tools/call")
			r.Header.Set("Mcp-Name", "write_file")
		}
		w := httptest.NewRecorder()
		f.app.ServeHTTP(w, r)
		var reply map[string]any
		if err := mcpDecode(w.Body, &reply); err != nil || w.Code != http.StatusBadRequest {
			t.Fatalf("batch with protocol %q: HTTP %d, %v", version, w.Code, err)
		}
		if failure, _ := reply["error"].(map[string]any); failure["code"] != json.Number("-32600") {
			t.Fatalf("batch with protocol %q: unexpected reply %v", version, reply)
		}
	}
	for _, version := range []string{"", "2025-03-26", "2025-06-18"} {
		_, reply := f.request(t, pat, version, "", call, http.StatusBadRequest)
		code := json.Number("-32022")
		if version == "" {
			code = "-32020"
		}
		if failure, _ := reply["error"].(map[string]any); failure["code"] != code {
			t.Fatalf("single request with protocol %q: unexpected reply %v", version, reply)
		}
	}
	var count int
	err := f.app.db.Reader.QueryRowContext(t.Context(), "SELECT count(*) FROM finder_mcp_requests WHERE request_id=?", requestID).Scan(&count)
	if err != nil || count != 0 {
		t.Fatalf("rejected requests reserved %d receipts: %v", count, err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "batch.txt")); !os.IsNotExist(err) {
		t.Fatalf("rejected requests changed the filesystem: %v", err)
	}
}

func TestMCPTransportDurableRequestReplayAndLiveACL(t *testing.T) {
	f := newMCPTransportTestFixture(t, "")
	pat, grantID := f.issue(t, "inherit", `["finder:share"]`)
	const id = "00000000-0000-4000-8000-000000000741"
	args := map[string]any{"source": "Demo", "path": "/Team/note.txt", "content": "synthetic receipt input", "request_id": id}
	write := mcpTransportNewPayload("write_file", args)
	_, first := f.request(t, pat, mcpCurrentVersion, "write_file", write, http.StatusOK)
	initial := mcpTransportResult(t, first)
	if initial["isError"] != false {
		t.Fatalf("first write failed: %v", initial)
	}
	ref := mcpRequestRecord{grantID: grantID, id: id, tool: "write_file"}
	var sealed, hash []byte
	err := f.app.db.Reader.QueryRowContext(t.Context(), `SELECT owner,digest,result FROM finder_mcp_requests
		WHERE grant_id=? AND request_id=?`, grantID, id).Scan(&ref.owner, &hash, &sealed)
	if err != nil || len(sealed) < 29 || json.Valid(sealed) || bytes.Contains(sealed, []byte("synthetic receipt input")) {
		t.Fatal("request must persist an encrypted result", err)
	}
	saved, err := f.app.mcpOpenRequestResult(ref.owner, ref.grantID, ref.id, ref.tool, hash, sealed)
	if err != nil || !reflect.DeepEqual(saved, initial["structuredContent"]) {
		t.Fatal("unable to authenticate original receipt", err)
	}
	if _, err := f.app.mcpOpenRequestResult(ref.owner, ref.grantID, ref.id, "edit_file", hash, sealed); err == nil {
		t.Fatal("receipt authenticated under a different tool")
	}
	if err := f.app.Close(); err != nil {
		t.Fatal(err)
	}
	f.open(t)
	_, second := f.request(t, pat, mcpCurrentVersion, "write_file", write, http.StatusOK)
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("replay changed after reopening SQLite: %v %v", first, second)
	}
	create := mcpTransportNewPayload("create_directory", map[string]any{"source": "Demo", "path": "/no-duplicate", "request_id": id})
	_, collision := f.request(t, pat, mcpCurrentVersion, "create_directory", create, http.StatusOK)
	if result := mcpTransportResult(t, collision); result["isError"] != true ||
		result["structuredContent"].(map[string]any)["error"].(map[string]any)["code"] != "CONFLICT" {
		t.Fatalf("a second tool accepted the same UUID: %v", collision)
	}
	_, err = f.app.db.Writer.ExecContext(t.Context(), "INSERT INTO path_acl_policies(source,path,deny_all) VALUES('Demo','/Team',1)")
	if err != nil {
		t.Fatal(err)
	}
	_, denied := f.request(t, pat, mcpCurrentVersion, "write_file", write, http.StatusOK)
	if mcpTransportResult(t, denied)["isError"] != true {
		t.Fatalf("lost ACL still allows receipt replay: %v", denied)
	}
	f.revoke(t, grantID)
	f.request(t, pat, mcpCurrentVersion, "write_file", write, http.StatusUnauthorized)
}

func TestMCPTransportRecoversOnlyAtomicReceipts(t *testing.T) {
	f := newMCPTransportTestFixture(t, "")
	pat, grantID := f.issue(t, "inherit", `[]`)
	forgetCompletion := func(id string) {
		t.Helper()
		if _, err := f.app.db.Writer.ExecContext(t.Context(), `UPDATE finder_mcp_requests
			SET completed_at=NULL,result=NULL WHERE grant_id=? AND request_id=?`, grantID, id); err != nil {
			t.Fatal(err)
		}
	}
	const writeID = "00000000-0000-4000-8000-000000000742"
	write := mcpTransportNewPayload("write_file", map[string]any{"source": "Demo", "path": "/created.txt",
		"content": "fixture content", "request_id": writeID})
	_, body := f.request(t, pat, mcpCurrentVersion, "write_file", write, http.StatusOK)
	if mcpTransportResult(t, body)["isError"] != false {
		t.Fatalf("initial write failed %v", body)
	}
	forgetCompletion(writeID)
	created := filepath.Join(f.root, "created.txt")
	if err := os.Remove(created); err != nil {
		t.Fatal(err)
	}
	_, body = f.request(t, pat, mcpCurrentVersion, "write_file", write, http.StatusOK)
	result := mcpTransportResult(t, body)
	if result["isError"] != true ||
		result["structuredContent"].(map[string]any)["error"].(map[string]any)["code"] != "CONFLICT" {
		t.Fatalf("uncertain synchronous mutation was retried %v", body)
	}
	if _, err := os.Stat(created); !os.IsNotExist(err) {
		t.Fatal("replaying the uncertain UUID recreated a file", err)
	}

	const jobID = "00000000-0000-4000-8000-000000000743"
	copyItem := mcpTransportNewPayload("copy_item", map[string]any{"request_id": jobID, "items": []any{
		map[string]any{"from_source": "Demo", "from_path": "/note.txt", "to_source": "Demo", "to_path": "/copy.txt"},
	}})
	_, first := f.request(t, pat, mcpCurrentVersion, "copy_item", copyItem, http.StatusOK)
	if mcpTransportResult(t, first)["isError"] != false {
		t.Fatalf("initial job submission failed %v", first)
	}
	forgetCompletion(jobID)
	_, second := f.request(t, pat, mcpCurrentVersion, "copy_item", copyItem, http.StatusOK)
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("atomic receipt recovery returned different results: %v %v", first, second)
	}
	var sealed []byte
	err := f.app.db.Reader.QueryRowContext(t.Context(), `SELECT result FROM finder_mcp_requests
		WHERE grant_id=? AND request_id=?`, grantID, jobID).Scan(&sealed)
	if err != nil || len(sealed) < 29 || json.Valid(sealed) {
		t.Fatal("recovered job must complete its encrypted central receipt", err)
	}
	var count int
	err = f.app.db.Reader.QueryRowContext(t.Context(), "SELECT count(*) FROM finder_jobs WHERE kind='copy'").Scan(&count)
	if err != nil || count != 1 {
		t.Fatalf("atomic receipt recovery created %d copy jobs: %v", count, err)
	}
}

func TestMCPTransportProgressAndSubscription(t *testing.T) {
	server := httptest.NewUnstartedServer(nil)
	f := newMCPTransportTestFixture(t, "https://"+server.Listener.Addr().String()+"/finder/")
	server.Config.Handler = f.app
	server.StartTLS()
	defer server.Close()
	client := server.Client()
	client.Timeout = 10 * time.Second
	pat, grantID := f.issue(t, "inherit", `[]`)
	progress := mcpTransportNewPayload("read_file", map[string]any{"source": "Demo", "path": "/note.txt"})
	progress["params"].(map[string]any)["_meta"].(map[string]any)["progressToken"] = "fixture-progress"
	request := mcpTransportRequest(t, server.URL+"/mcp", pat, mcpCurrentVersion, "read_file", progress)
	request.Header.Set("Accept", "application/json, text/event-stream")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	events := bufio.NewScanner(response.Body)
	progressEvent := mcpTransportNextEvent(t, events)
	if progressEvent["method"] != "notifications/progress" ||
		progressEvent["params"].(map[string]any)["progressToken"] != "fixture-progress" {
		t.Fatalf("unexpected progress event %v", progressEvent)
	}
	complete := mcpTransportNextEvent(t, events)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || complete["id"] != json.Number("9007199254740993") ||
		mcpTransportResult(t, complete)["resultType"] != "complete" {
		t.Fatalf("invalid final progress response %v", complete)
	}

	subscribe := mcpTransportModernBody("subscriptions/listen", map[string]any{
		"notifications": map[string]any{"toolsListChanged": true},
	})
	request = mcpTransportRequest(t, server.URL+"/mcp", pat, mcpCurrentVersion, "", subscribe)
	request.Header.Set("Accept", "application/json, text/event-stream")
	response, err = client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	events = bufio.NewScanner(response.Body)
	ack := mcpTransportNextEvent(t, events)
	if ack["method"] != "notifications/subscriptions/acknowledged" ||
		ack["params"].(map[string]any)["_meta"].(map[string]any)[mcpMetadataKey+"subscriptionId"] != json.Number("9007199254740993") {
		t.Fatalf("invalid subscription acknowledgment %v", ack)
	}
	if _, err := f.app.db.Writer.ExecContext(t.Context(), "UPDATE mcp_grants SET scopes='finder:read' WHERE id=?", grantID); err != nil {
		t.Fatal(err)
	}
	if changed := mcpTransportNextEvent(t, events); changed["method"] != "notifications/tools/list_changed" {
		t.Fatalf("unexpected catalog event %v", changed)
	}
	f.revoke(t, grantID)
	for events.Scan() {
		if strings.HasPrefix(events.Text(), "data: ") {
			t.Fatal("revoked stream returned another event")
		}
	}
	if events.Err() != nil {
		t.Fatal("revoked stream did not close promptly", events.Err())
	}
}

func mcpTransportNextEvent(t *testing.T, events *bufio.Scanner) map[string]any {
	t.Helper()
	for events.Scan() {
		if line, ok := strings.CutPrefix(events.Text(), "data: "); ok {
			var result map[string]any
			if err := mcpDecode(strings.NewReader(line), &result); err != nil {
				t.Fatal(err)
			}
			return result
		}
	}
	t.Fatal("missing SSE message", events.Err())
	return nil
}

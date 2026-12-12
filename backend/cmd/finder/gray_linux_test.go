package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"finder.local/backend/internal/app"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/sys/unix"
)

const grayFixturePassword = "synthetic-gray-fixture!"
const graySharePassword = "synthetic-share+% pass!"
const grayPrefix = "/finder"
const grayCookie = "filebrowser_quantum_jwt"

// This opt-in test mounts private tmpfs and bind mounts. Run as root in a
// disposable Linux VM or an isolated Linux mount namespace with CAP_SYS_ADMIN.
func TestGrayLinuxTrial(t *testing.T) {
	binary := os.Getenv("FINDER_TEST_GRAY_BINARY")
	if binary == "" {
		t.Skip("set FINDER_TEST_GRAY_BINARY to a static Linux finder binary in an isolated mount namespace")
	}
	if os.Geteuid() != 0 {
		t.Fatal("test setup needs root to create mounts and launch Finder as UID 1000")
	}
	state := t.TempDir()
	grayChmod(t, state, 0755)
	cfg, cookie, bearer, shareCookie := seedGrayFixture(t, state)
	root := t.TempDir()
	grayMount(t, "tmpfs", root, "tmpfs", 0, "mode=755", true)
	for _, name := range []string{"state", "scratch", "proc", "etc"} {
		if err := os.Mkdir(filepath.Join(root, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(root+"/etc/web/public", 0755); err != nil {
		t.Fatal(err)
	}
	shell := root + "/etc/web/public/index.html"
	grayWrite(t, shell, []byte(`<!doctype html><script>window.finder = {{ .globalVars }};</script>`))
	grayChmod(t, shell, 0644)
	cfg.WebDist = "/etc/web"
	finder, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	grayWrite(t, filepath.Join(root, "finder"), finder)
	grayChmod(t, filepath.Join(root, "finder"), 0755)

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Listen = listener.Addr().String()
	listener.Close()
	const config = "/etc/trial.json"
	writeGrayConfig(t, root+config, cfg)
	dirty := cfg
	dirty.Database = "/state/db/dirty.sqlite"
	writeGrayConfig(t, root+"/etc/dirty.json", dirty)
	stale := cfg
	stale.Database = "/state/db/stale.sqlite"
	writeGrayConfig(t, root+"/etc/stale.json", stale)
	badSource := cfg
	badSource.Sources = []app.SourceConfig{{Name: "Demo", Files: "/scratch"}}
	writeGrayConfig(t, root+"/etc/writable-source.json", badSource)

	grayMount(t, state, root+"/state", "", unix.MS_BIND, "", true)
	grayMount(t, "", root+"/state", "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY, "", false)
	grayMount(t, "tmpfs", root+"/scratch", "tmpfs", 0, "mode=700,uid=1000,gid=1000", true)
	grayMount(t, "proc", root+"/proc", "proc", unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "", true)
	grayMount(t, "", root, "tmpfs", unix.MS_REMOUNT|unix.MS_RDONLY, "", false)
	for _, name := range []string{"etc", "state/db", "state/source/files", "state/source/vault", "state/source/park", "state/source/stage"} {
		err := os.Mkdir(filepath.Join(root, name, "synthetic-ro-check"), 0700)
		if !errors.Is(err, unix.EROFS) {
			t.Fatalf("mount backstop for %s: %v", name, err)
		}
	}
	before := grayFingerprint(t, root+"/state")
	readOnly, err := store.OpenSnapshot(t.Context(), root+cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	if readOnly.Writer != nil {
		t.Fatal("snapshot exposed a writer")
	}
	if _, err := readOnly.Reader.ExecContext(t.Context(), "PRAGMA query_only=OFF"); err != nil {
		t.Fatal(err)
	}
	if _, err := readOnly.Reader.ExecContext(t.Context(), "UPDATE shares SET downloads=4"); err == nil || !strings.Contains(err.Error(), "readonly") {
		t.Fatalf("SQLite driver did not reject a write: %v", err)
	}
	if err := readOnly.Close(); err != nil {
		t.Fatal(err)
	}

	grayArgs := []string{"-gray-read-only", "-gray-scratch", "/scratch"}
	failedStart := func(want string, args ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		out, err := grayCommand(ctx, root, args...).CombinedOutput()
		if err == nil || !strings.Contains(string(out), want) {
			t.Fatalf("expected startup refusal %q: %v\n%s", want, err, out)
		}
	}
	failedStart("must be used together", "-config", config, "-gray-read-only")
	failedStart("read-only source", append([]string{"-config", "/etc/writable-source.json"}, grayArgs...)...)
	failedStart("outside database and storage", "-config", config, "-gray-read-only", "-gray-scratch", "/state/source/park")
	failedStart("without -wal", append([]string{"-config", "/etc/dirty.json"}, grayArgs...)...)
	failedStart("all current migrations", append([]string{"-config", "/etc/stale.json"}, grayArgs...)...)
	failedStart("open store", "-config", config)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := grayCommand(ctx, root, append([]string{"-config", config}, grayArgs...)...)
	var log bytes.Buffer
	server.Stdout, server.Stderr = &log, &log
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			_ = server.Process.Kill()
			_ = server.Wait()
			t.Log(log.String())
		}
	})

	client := &http.Client{Timeout: 3 * time.Second}
	origin := "http://" + cfg.Listen
	var ready bool
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		res, err := client.Get(origin + "/health")
		if err == nil {
			res.Body.Close()
			ready = res.StatusCode == http.StatusOK && res.Header.Get("X-Finder-Mode") == "gray-read-only"
			if ready {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !ready {
		t.Fatal("gray server did not become healthy")
	}
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", server.Process.Pid))
	if err != nil || !strings.Contains(string(status), "Uid:\t1000\t1000\t1000\t1000") {
		t.Fatalf("serving process UID check: %v", err)
	}

	call := func(method, route string, cookieAuth, bearerAuth bool, want int, headers map[string]string) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, origin+route, nil)
		if err != nil {
			t.Fatal(err)
		}
		if cookieAuth {
			req.AddCookie(cookie)
		}
		if bearerAuth {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want || res.Header.Get("X-Finder-Mode") != "gray-read-only" || len(res.Cookies()) != 0 {
			t.Fatalf("%s %s: status=%d want=%d, mode=%q, cookie count=%d",
				method, route, res.StatusCode, want, res.Header.Get("X-Finder-Mode"), len(res.Cookies()))
		}
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	listing := grayPrefix + "/api/resources?source=Demo&path=/&viewTokens=true"
	download := grayPrefix + "/api/resources/download?source=Demo&file=/hello.txt"
	call(http.MethodGet, listing, false, false, http.StatusUnauthorized, nil)
	call(http.MethodGet, listing, false, false, http.StatusUnauthorized, map[string]string{"Authorization": "Bearer invalid"})
	for _, cookieAuth := range []bool{true, false} {
		body := call(http.MethodGet, listing, cookieAuth, !cookieAuth, http.StatusOK, nil)
		if !strings.Contains(body, "hello.txt") || strings.Contains(body, "private") || strings.Contains(body, "viewToken") {
			t.Fatalf("unexpected scoped listing: %s", body)
		}
		if body := call(http.MethodGet, download, cookieAuth, !cookieAuth, http.StatusOK, nil); body != "hello gray\n" {
			t.Fatalf("download body = %q", body)
		}
	}
	if body := call(http.MethodGet, download, true, false, http.StatusPartialContent, map[string]string{"Range": "bytes=0-4"}); body != "hello" {
		t.Fatalf("range body = %q", body)
	}
	call(http.MethodHead, download, false, true, http.StatusOK, nil)
	call(http.MethodGet, grayPrefix+"/api/resources/download?source=Demo&file=/private/hidden.txt", true, false, http.StatusForbidden, nil)
	call(http.MethodGet, grayPrefix+"/api/resources/download?source=Demo&file=/view-only.txt", true, false, http.StatusForbidden, nil)
	call(http.MethodGet, grayPrefix+"/api/resources?source=Demo&path=/link/outside.txt", true, false, http.StatusForbidden, nil)
	call(http.MethodGet, grayPrefix+"/api/resources?source=Demo&path=/outside.txt", true, false, http.StatusNotFound, nil)
	if body := call(http.MethodGet, grayPrefix+"/api/auth/accounts", true, false, http.StatusOK, nil); !strings.Contains(body, "expiresAt") {
		t.Fatalf("missing account state: %s", body)
	}
	if body := call(http.MethodGet, grayPrefix+"/api/users?username=self", true, false, http.StatusOK, nil); !strings.Contains(body, `"create":false`) {
		t.Fatalf("profile did not project read-only ACL: %s", body)
	}
	if body := call(http.MethodGet, grayPrefix+"/api/settings/sources", true, false, http.StatusOK, nil); !strings.Contains(body, `"readOnly":true`) {
		t.Fatalf("source did not report read-only: %s", body)
	}
	if body := call(http.MethodGet, grayPrefix+"/api/tools/search?terms=hello&sources=Demo", true, false, http.StatusOK, nil); !strings.Contains(body, "hello.txt") {
		t.Fatalf("scratch index missed mounted file: %s", body)
	}
	if body := call(http.MethodGet, grayPrefix+"/api/finder/library", true, false, http.StatusOK, nil); !strings.Contains(body, `"opened":7`) {
		t.Fatalf("recent file missing: %s", body)
	}
	if body := call(http.MethodGet, grayPrefix+"/api/finder/jobs", true, false, http.StatusOK, nil); !strings.Contains(body, "pending-gray-job") {
		t.Fatalf("pending job missing: %s", body)
	}
	call(http.MethodGet, grayPrefix+"/api/finder/jobs/pending-gray-job/input?verify=true", true, false, http.StatusForbidden, nil)
	if body := call(http.MethodGet, grayPrefix+"/api/trash?source=Demo", true, false, http.StatusOK, nil); !strings.Contains(body, "gray-trash") {
		t.Fatalf("trash fixture missing: %s", body)
	}

	checkGrayShares(t, call, shareCookie)

	for _, blocked := range []struct{ method, path string }{
		{"PATCH", "/api/finder/library"}, {"PATCH", "/api/users"}, {"POST", "/api/finder/jobs"}, {"POST", "/api/finder/jobs/pending-gray-job/cancel"},
		{"PUT", "/api/finder/jobs/pending-gray-job/input/0"}, {"PUT", "/api/finder/admin/retention"}, {"PUT", "/api/finder/avatar"},
		{"POST", "/api/auth/login"}, {"POST", "/api/auth/bearer"}, {"POST", "/api/auth/logout"}, {"POST", "/api/auth/accounts/switch"},
		{"POST", "/api/auth/native/begin-register"}, {"POST", "/api/auth/otp/generate"}, {"POST", "/api/share"},
		{"POST", "/api/resources/view-token"}, {"POST", "/public/api/resources/view-token"}, {"POST", "/api/finder/mcp/tokens"},
		{"DELETE", "/api/finder/mcp/oauth-grants/fake"}, {"POST", "/public/api/resources?hash=synthetic-share"},
	} {
		call(blocked.method, grayPrefix+blocked.path, true, false, http.StatusMethodNotAllowed, nil)
	}
	for _, route := range []string{"/mcp", "/oauth/authorize", "/oauth/token", "/oauth/revoke", "/register"} {
		call(http.MethodPost, route, false, true, http.StatusMethodNotAllowed, nil)
	}
	for _, route := range []string{"/mcp", "/oauth/authorize", "/.well-known/oauth-authorization-server",
		grayPrefix + "/api/finder/mcp/tokens"} {
		call(http.MethodGet, route, true, false, http.StatusNotFound, nil)
		call(http.MethodHead, route, true, false, http.StatusNotFound, nil)
	}

	if entries, err := filepath.Glob(root + "/scratch/finder-gray-*/search.sqlite"); err != nil || len(entries) != 1 {
		t.Fatalf("scratch index files = %d, err = %v", len(entries), err)
	}
	if err := server.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := server.Wait(); err != nil {
		stopped = true
		t.Fatalf("gray shutdown: %v\n%s", err, &log)
	}
	stopped = true
	if entries, err := os.ReadDir(root + "/scratch"); err != nil || len(entries) != 0 {
		t.Fatalf("scratch cleanup: %v, err = %v", entries, err)
	}
	assertGrayShareCounts(t, root+cfg.Database)
	after := grayFingerprint(t, root+"/state")
	if before != after {
		t.Fatalf("authoritative snapshot changed: %x -> %x", before, after)
	}
	t.Logf("UID 1000 read-only rootfs and state verified. Before/after SHA-256 manifests match: %x", after)
}

func checkGrayShares(t *testing.T, call func(string, string, bool, bool, int, map[string]string) string, cookie *http.Cookie) {
	t.Helper()
	const active = "synthetic-share"
	const disabled = "disabled-share"
	page := grayPrefix + "/public/share/"
	api := grayPrefix + "/public/api/"
	info := func(hash string) string { return api + "share/info?hash=" + hash }
	list := func(hash, path string) string {
		return api + "resources?" + url.Values{"hash": {hash}, "path": {path}, "viewTokens": {"true"}, "content": {"true"}}.Encode()
	}
	password := map[string]string{"X-SHARE-PASSWORD": url.PathEscape(graySharePassword)}
	authCookie := map[string]string{"Cookie": cookie.Name + "=" + cookie.Value}
	get := func(route string, status int, headers map[string]string) string {
		return call(http.MethodGet, route, false, false, status, headers)
	}
	assertContains := func(body string, required ...string) {
		t.Helper()
		for _, value := range required {
			if !strings.Contains(body, value) {
				t.Fatalf("missing %q in %s", value, body)
			}
		}
	}
	assertContains(get(page+active+"/", http.StatusOK, nil), `"shareHash":"synthetic-share"`)
	assertContains(get(info(active), http.StatusOK, nil),
		`"title":"Synthetic active share"`, `"hasPassword":true`, `"disableDownload":true`, `"disableFileViewer":true`)
	get(list(active, "/"), http.StatusUnauthorized, nil)
	get(list(active, "/"), http.StatusUnauthorized, map[string]string{"X-SHARE-PASSWORD": "incorrect"})
	for _, headers := range []map[string]string{password, authCookie} {
		body := get(list(active, "/"), http.StatusOK, headers)
		assertContains(body, "hello.txt", "photo.png")
		for _, hidden := range []string{"private", "outside.txt", "viewToken", `"hasPreview":true`} {
			if strings.Contains(body, hidden) {
				t.Fatalf("gray share listing exposed %q: %s", hidden, body)
			}
		}
		body = get(list(active, "/hello.txt"), http.StatusOK, headers)
		if strings.Contains(body, "hello gray") || strings.Contains(body, `"content"`) {
			t.Fatalf("gray share returned file data: %s", body)
		}
	}
	get(list(active, "/private/hidden.txt"), http.StatusForbidden, password)
	get(list(active, "/link/outside.txt"), http.StatusForbidden, password)
	get(list(active, "/../outside.txt"), http.StatusBadRequest, password)
	get(list(active, "/outside.txt"), http.StatusNotFound, password)
	get(list("other-protected-share", "/"), http.StatusUnauthorized, authCookie)

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		call(method, page+active+"/", false, false, http.StatusOK, nil)
		call(method, info(active), false, false, http.StatusOK, nil)
		call(method, list(active, "/"), false, false, http.StatusOK, password)
		for _, hash := range []string{disabled, "expired-share", "denied-root-share", "upload-only-share"} {
			call(method, page+hash+"/", false, false, http.StatusNotFound, nil)
			call(method, info(hash), false, false, http.StatusNotFound, nil)
			call(method, list(hash, "/"), false, false, http.StatusNotFound, password)
		}
		for _, hash := range []string{active, "download-disabled-share", "limit-exhausted-share"} {
			call(method, api+"resources/download?hash="+hash+"&file=/hello.txt", false, false, http.StatusNotFound,
				map[string]string{"X-SHARE-PASSWORD": password["X-SHARE-PASSWORD"], "Range": "bytes=0-4"})
		}
		for _, route := range []string{"resources/view", "resources/preview", "media/stream"} {
			call(method, api+route+"?hash="+active+"&file=/hello.txt", false, false, http.StatusNotFound, password)
		}
	}
	for _, hash := range []string{"download-disabled-share", "limit-exhausted-share"} {
		assertContains(get(info(hash), http.StatusOK, nil), `"disableDownload":true`)
		assertContains(get(list(hash, "/"), http.StatusOK, nil), "hello.txt")
	}
	call(http.MethodPost, api+"resources/view-token?hash="+active, false, false, http.StatusMethodNotAllowed, password)
	t.Log("paired active and disabled shares verified without issuing cookies, serving bytes or bypassing password, expiry or owner ACL")
}

func assertGrayShareCounts(t *testing.T, snapshot string) {
	t.Helper()
	db, err := store.OpenSnapshot(t.Context(), snapshot)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for hash, want := range map[string]int{
		"synthetic-share": 3, "disabled-share": 3, "download-disabled-share": 0, "limit-exhausted-share": 4,
	} {
		var count int
		err := db.Reader.QueryRowContext(t.Context(), "SELECT downloads FROM shares WHERE hash=?", hash).Scan(&count)
		if err != nil || count != want {
			t.Fatalf("share count %s = %d, want %d: %v", hash, count, want, err)
		}
	}
	t.Log("share download counters matched fixture values after shutdown")
}

func grayCommand(ctx context.Context, root string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/finder", args...)
	cmd.Dir = "/"
	cmd.Env = []string{"TMPDIR=/scratch"}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Chroot: root, Credential: &syscall.Credential{Uid: 1000, Gid: 1000, Groups: []uint32{1000}},
	}
	return cmd
}

func grayMount(t *testing.T, source, target, filesystem string, flags uintptr, data string, unmount bool) {
	t.Helper()
	if err := unix.Mount(source, target, filesystem, flags, data); err != nil {
		t.Fatalf("mount %s: %v", target, err)
	}
	if unmount {
		t.Cleanup(func() {
			if err := unix.Unmount(target, 0); err != nil {
				t.Error(err)
			}
		})
	}
}

func writeGrayConfig(t *testing.T, name string, cfg app.Config) {
	t.Helper()
	conf, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	grayWrite(t, name, conf)
	grayChmod(t, name, 0644)
}

func seedGrayFixture(t *testing.T, state string) (app.Config, *http.Cookie, string, *http.Cookie) {
	t.Helper()
	for _, dir := range []string{"db", "source/files/team/private", "source/vault", "source/park", "source/stage"} {
		if err := os.MkdirAll(filepath.Join(state, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		"source/files/team/hello.txt": "hello gray\n", "source/files/team/private/hidden.txt": "hidden",
		"source/files/team/view-only.txt": "view only", "source/files/team/photo.png": "synthetic image metadata",
		"source/files/outside.txt": "outside",
		"source/vault/old.txt":     "expired trash", "source/park/interrupted": "rollback", "source/stage/partial": "unfinished",
	}
	for name, data := range files {
		path := filepath.Join(state, name)
		grayWrite(t, path, []byte(data))
		grayChmod(t, path, 0644)
	}
	fileRoot := filepath.Join(state, "source/files")
	if err := os.Symlink("..", filepath.Join(fileRoot, "team/link")); err != nil {
		t.Fatal(err)
	}
	disk, err := source.Open("Demo", fileRoot, "", true)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := disk.StatRead("team/hello.txt")
	disk.Close()
	if err != nil || meta.Identity.BirthTime.IsZero() {
		t.Fatalf("fixture needs file identity: %v", err)
	}
	now := time.Now().Truncate(time.Second)
	dbPath := filepath.Join(state, "db/finder.sqlite")
	cfg := app.Config{BaseURL: grayPrefix + "/", Database: dbPath,
		BootstrapAdmin: app.BootstrapAdmin{Username: "admin", PasswordEnv: "TEST_GRAY_PASSWORD"}}
	seed, err := app.Open(t.Context(), cfg, app.Dependencies{Now: func() time.Time { return now }, LookupEnv: func(name string) (string, bool) {
		return grayFixturePassword, name == "TEST_GRAY_PASSWORD"
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	// Use a scope-bearing account for all positive and negative ACL cases.
	// Its Web cookie is issued by Finder and the legacy Bearer is an HS256
	// fixture using the documented subjectless session format.
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hash, err := bcrypt.GenerateFromPassword([]byte(grayFixturePassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	grayExec(t, db, `INSERT INTO users(id, username, password_hash) VALUES ('87', 'gray-fixture', ?)`, string(hash))
	grayExec(t, db, `INSERT INTO path_acls(source,path,user_id,rights,is_scope) VALUES ('Demo','/team','87',31,1),
		('Demo','/team/view-only.txt','87',1,0);
		INSERT INTO path_acl_policies(source,path,deny_all) VALUES ('Demo','/team/private',1);`)
	graySeedShares(t, db, now)
	seedCfg := cfg
	seedCfg.Sources = []app.SourceConfig{{Name: "Demo", Files: fileRoot, ReadOnly: true}}
	seed, err = app.Open(t.Context(), seedCfg, app.Dependencies{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, grayPrefix+"/api/auth/login?username=gray-fixture&session=finder-web", nil)
	req.Header.Set("X-Password", grayFixturePassword)
	reply := httptest.NewRecorder()
	seed.ServeHTTP(reply, req)
	shareRequest := httptest.NewRequest(http.MethodGet, grayPrefix+"/public/api/resources?hash=synthetic-share&path=/", nil)
	shareRequest.Header.Set("X-SHARE-PASSWORD", url.PathEscape(graySharePassword))
	shareReply := httptest.NewRecorder()
	seed.ServeHTTP(shareReply, shareRequest)
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	var cookie *http.Cookie
	for _, c := range reply.Result().Cookies() {
		if c.Name == grayCookie {
			cookie = c
		}
	}
	if reply.Code != http.StatusNoContent || cookie == nil {
		t.Fatalf("scope fixture Web login returned %d", reply.Code)
	}
	shareCookies := shareReply.Result().Cookies()
	if shareReply.Code != http.StatusOK || len(shareCookies) != 1 || shareCookies[0].Name != "filebrowser_share_session" {
		t.Fatalf("normal fixture could not issue a share cookie: %d", shareReply.Code)
	}
	bearer := grayLegacyBearer(t, db, now)
	birth := meta.Identity.BirthTime
	generation := fmt.Sprintf("%d:%d:%d", birth.Unix(), birth.Nanosecond(), meta.Identity.Generation)
	grayExec(t, db, `INSERT INTO finder_library(user_id,source_name,inode,generation,path,opened)
		VALUES ('87','Demo',?,?,'/team/hello.txt',7)`, fmt.Sprint(meta.Identity.Inode), generation)
	grayExec(t, db, `INSERT INTO finder_jobs(id,user_id,kind,state,source_name,path,created,updated)
		VALUES ('pending-gray-job','87','upload','running','Demo','/team',1,1);
		INSERT INTO finder_job_items(job_id,ordinal,state,to_source,to_path)
		VALUES ('pending-gray-job',0,'pending','Demo','/team/new.txt');
		INSERT INTO finder_job_inputs(job_id,ordinal,size) VALUES ('pending-gray-job',0,100);
		INSERT INTO finder_job_execution(job_id,request_hash,claimed) VALUES ('pending-gray-job',zeroblob(32),1);
		INSERT INTO finder_trash(id,user_id,source_name,original_path,deleted_ns,size,is_dir,vault_path)
		VALUES ('gray-trash','87','Demo','/team/old.txt',1,13,0,'old.txt');`)
	grayExec(t, db, `PRAGMA wal_checkpoint(TRUNCATE)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	grayChmod(t, dbPath, 0644)
	if err := os.RemoveAll(dbPath + ".search"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	dirty := filepath.Join(state, "db/dirty.sqlite")
	grayWrite(t, dirty, snapshot)
	grayChmod(t, dirty, 0644)
	grayWrite(t, dirty+"-wal", nil)
	stale := filepath.Join(state, "db/stale.sqlite")
	grayWrite(t, stale, snapshot)
	staleDB, err := sql.Open("sqlite", stale)
	if err != nil {
		t.Fatal(err)
	}
	grayExec(t, staleDB, `DELETE FROM schema_migrations WHERE name='054_mcp_jobs.sql'`)
	if err := staleDB.Close(); err != nil {
		t.Fatal(err)
	}
	grayChmod(t, stale, 0644)
	cfg.Database = "/state/db/finder.sqlite"
	cfg.Sources = []app.SourceConfig{{Name: "Demo", Files: "/state/source/files", Trash: "/state/source/vault"}}
	cfg.PublicURL = "https://finder-trial.example/finder/"
	cfg.MCP.Enabled = true
	return cfg, cookie, bearer, shareCookies[0]
}

func graySeedShares(t *testing.T, db *sql.DB, now time.Time) {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(graySharePassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	const settings = `{"shareType":"normal","title":"Synthetic active share","maxDownloads":4}`
	grayExec(t, db, `INSERT INTO shares(hash,user_id,source,path,downloads,password_hash,expire,share_settings)
		VALUES ('synthetic-share','87','Demo','/team',3,?,0,?),
		       ('disabled-share','87','Demo','/team',3,?,0,?),
		       ('other-protected-share','87','Demo','/team',3,?,0,?),
		       ('expired-share','87','Demo','/team',3,NULL,?,?),
		       ('denied-root-share','87','Demo','/team/private',0,NULL,0,'{}'),
		       ('upload-only-share','87','Demo','/team',0,NULL,0,'{"shareType":"upload"}'),
		       ('download-disabled-share','87','Demo','/team',0,NULL,0,'{"disableDownload":true}'),
		       ('limit-exhausted-share','87','Demo','/team',4,NULL,0,'{"maxDownloads":4}');
		INSERT INTO finder_disabled_shares(hash) VALUES ('disabled-share');`,
		string(hash), settings, string(hash), settings, string(hash), settings, now.Add(-time.Minute).Unix(), settings)
}

func grayLegacyBearer(t *testing.T, db *sql.DB, now time.Time) string {
	t.Helper()
	var encoded string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key = 'auth.signingKey'`).Scan(&encoded); err != nil {
		t.Fatal(err)
	}
	var keyText string
	if err := json.Unmarshal([]byte(encoded), &keyText); err != nil {
		t.Fatal(err)
	}
	key, err := base64.StdEncoding.DecodeString(keyText)
	if err != nil {
		t.Fatal(err)
	}
	exp := now.Add(14 * 24 * time.Hour).Unix()
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"typ":"JWT","alg":"HS256"}`))
	payload := fmt.Sprintf(`{"iss":"FileBrowser Quantum","aud":["finder-native","finder-password"],"iat":%d,"exp":%d,"jti":"synthetic-gray-legacy"}`, now.Unix(), exp)
	body := head + "." + base64.RawURLEncoding.EncodeToString([]byte(payload))
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(body))
	token := body + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	hash := sha256.Sum256([]byte(token))
	grayExec(t, db, `INSERT INTO sessions(digest,user_id,audience,expires_at,legacy) VALUES (?,'87','',?,1)`, hex.EncodeToString(hash[:]), exp)
	return token
}

func grayExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func grayChmod(t *testing.T, path string, mode fs.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func grayWrite(t *testing.T, path string, contents []byte) {
	t.Helper()
	if err := os.WriteFile(path, contents, 0600); err != nil {
		t.Fatal(err)
	}
}

func grayFingerprint(t *testing.T, path string) [sha256.Size]byte {
	t.Helper()
	hash := sha256.New()
	err := filepath.WalkDir(path, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		st := info.Sys().(*syscall.Stat_t)
		fmt.Fprintf(hash, "%s\x00%d %d %d %d %d %v %v\x00",
			strings.TrimPrefix(name, path), st.Ino, st.Size, st.Mode, st.Uid, st.Gid, st.Mtim, st.Ctim)
		fmt.Fprint(hash, st.Atim)
		switch {
		case info.Mode().IsRegular():
			file, err := os.Open(name)
			if err != nil {
				return err
			}
			defer file.Close()
			_, err = io.Copy(hash, file)
			return err
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(name)
			if err == nil {
				fmt.Fprint(hash, link)
			}
			return err
		default:
			return nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return [sha256.Size]byte(hash.Sum(nil))
}

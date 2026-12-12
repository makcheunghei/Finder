package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/upload"
)

type uploadFixture struct {
	t       *testing.T
	app     *App
	config  Config
	files   string
	stage   string
	clients map[string]uploadClient
}

type uploadClient struct {
	bearer string
	cookie *http.Cookie
}

func newUploadFixture(t *testing.T) *uploadFixture {
	t.Helper()
	root := t.TempDir()
	files := filepath.Join(root, "files")
	for _, name := range []string{"first", "second"} {
		if err := os.MkdirAll(filepath.Join(files, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	f := &uploadFixture{t: t, files: files, stage: filepath.Join(root, "stage"), clients: make(map[string]uploadClient)}
	f.config = Config{
		BaseURL: "/", PublicURL: "http://finder.test/", Database: filepath.Join(root, "finder.sqlite"),
		BootstrapAdmin: BootstrapAdmin{Username: "admin", PasswordEnv: "FIXTURE_PASSWORD"},
		Sources:        []SourceConfig{{Name: "Demo", Files: files, Trash: filepath.Join(root, "trash")}},
	}
	f.open()
	for i, name := range []string{"first", "second"} {
		id := fmt.Sprint(21 + i)
		f.sql(`INSERT INTO users(id,username,password_hash) SELECT ?,?,password_hash FROM users WHERE id='1'`, id, name)
		f.sql(`INSERT INTO path_acls(source,path,user_id,rights,is_scope) VALUES ('Demo',?,?,?,1)`, "/"+name, id, policy.All)
		mode, status := "native", http.StatusOK
		if name == "first" {
			mode, status = "finder-web", http.StatusNoContent
		}
		reply := f.request("", http.MethodPost, "/api/auth/login?username="+name+"&session="+mode, nil, status, "X-Password", "fixture-password")
		client := uploadClient{}
		if status == http.StatusOK {
			client.bearer = strings.TrimSpace(reply.Body.String())
		} else {
			for _, cookie := range reply.Result().Cookies() {
				if cookie.Name == mainCookie {
					client.cookie = cookie
				}
			}
		}
		if client.bearer == "" && client.cookie == nil {
			t.Fatal("fixture login returned no credentials")
		}
		f.clients[name] = client
	}
	return f
}

func (f *uploadFixture) open() {
	f.t.Helper()
	a, err := Open(f.t.Context(), f.config, Dependencies{LookupEnv: func(key string) (string, bool) {
		return "fixture-password", key == f.config.BootstrapAdmin.PasswordEnv
	}})
	if err != nil {
		f.t.Fatal(err)
	}
	f.app = a
	f.t.Cleanup(func() { _ = a.Close() })
}

func (f *uploadFixture) sql(query string, args ...any) {
	f.t.Helper()
	if _, err := f.app.db.Writer.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

const uploadJobsRoute = "/api/finder/jobs"

func (f *uploadFixture) request(user, method, route string, body []byte, want int, headers ...string) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequestWithContext(f.t.Context(), method, "http://finder.test"+route, bytes.NewReader(body))
	if client := f.clients[user]; client.cookie != nil {
		r.AddCookie(client.cookie)
		r.Header.Set("Origin", "http://finder.test")
	} else if client.bearer != "" {
		r.Header.Set("Authorization", "Bearer "+client.bearer)
	}
	for i := 0; i < len(headers); i += 2 {
		r.Header.Add(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	f.app.ServeHTTP(w, r)
	if w.Code != want {
		f.t.Fatalf("%s %s as %s: got %d, want %d: %s", method, route, user, w.Code, want, w.Body)
	}
	return w
}

func (f *uploadFixture) submit(user string, request jobs.Request) workspaceJob {
	f.t.Helper()
	if request.RequestID == "" {
		request.RequestID = jobs.NewID()
	}
	payload, err := json.Marshal(request)
	if err != nil {
		f.t.Fatal(err)
	}
	reply := f.request(user, http.MethodPost, uploadJobsRoute, payload, http.StatusAccepted, "X-Finder-Username", user)
	return adminTestJSON[workspaceJob](f.t, reply)
}

func (f *uploadFixture) put(user, id string, ordinal, offset int64, content []byte, want int, headers ...string) workspaceJobInputRow {
	f.t.Helper()
	route := fmt.Sprintf("%s/%s/input/%d?offset=%d", uploadJobsRoute, id, ordinal, offset)
	reply := f.request(user, http.MethodPut, route, content, want, headers...)
	if want == http.StatusOK {
		return adminTestJSON[workspaceJobInputRow](f.t, reply)
	}
	return workspaceJobInputRow{}
}

func (f *uploadFixture) wait(user, id string, state func(workspaceJob) bool) workspaceJob {
	f.t.Helper()
	var job workspaceJob
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		reply := f.request(user, http.MethodGet, uploadJobsRoute+"/"+id, nil, http.StatusOK)
		job = adminTestJSON[workspaceJob](f.t, reply)
		if state(job) {
			return job
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.t.Fatalf("job %s did not reach expected state: %+v", id, job)
	return job
}

func (f *uploadFixture) done(user, id, state string) workspaceJob {
	f.t.Helper()
	return f.wait(user, id, func(job workspaceJob) bool { return job.State == state })
}

func (f *uploadFixture) undo(user, id string) workspaceJob {
	f.t.Helper()
	body := []byte(fmt.Sprintf(`{"requestId":%q}`, jobs.NewID()))
	reply := f.request(user, http.MethodPost, uploadJobsRoute+"/"+id+"/undo", body, http.StatusOK)
	return adminTestJSON[workspaceJob](f.t, reply)
}

func uploadTestFile(name string, size int64) jobs.Item {
	return jobs.Item{ToSource: "Demo", ToPath: name, Options: jobs.Options{Size: &size}}
}

func uploadTestDirectory(name string) jobs.Item {
	item := uploadTestFile(name, 0)
	directory := true
	item.Directory = &directory
	return item
}

func TestUploadResumeReceiptsAcrossRestart(t *testing.T) {
	f := newUploadFixture(t)
	first := bytes.Repeat([]byte{0x4d}, upload.ChunkSize)
	tail := []byte("final bytes")
	size := int64(len(first) + len(tail))
	request := jobs.Request{RequestID: jobs.NewID(), Kind: "upload", Items: []jobs.Item{
		uploadTestFile("/sample.txt", size), uploadTestFile("/zero.txt", 0),
	}}
	job := f.submit("first", request)
	if job.State != "waiting" {
		t.Fatalf("upload started with state %s", job.State)
	}
	f.put("first", job.ID, 0, upload.ChunkSize, tail, http.StatusConflict)
	f.put("first", job.ID, 0, 0, first[:1024], http.StatusConflict)
	r := f.put("first", job.ID, 0, 0, first, http.StatusOK)
	if r.Offset != upload.ChunkSize || r.Ready || r.Name != "/sample.txt" {
		t.Fatalf("incorrect first receipt: %+v", r)
	}
	if err := f.app.Close(); err != nil {
		t.Fatal(err)
	}
	// Model a crash between syncing a subsequent stage write and committing
	// its receipt. Unacknowledged bytes must not influence either offset or SHA.
	stageName := filepath.Join(f.stage, uploadStageName(job.ID, 0))
	file, err := os.OpenFile(stageName, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := file.Write([]byte("unacknowledged data"))
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		t.Fatal(err)
	}
	f.open()
	same := f.submit("first", request)
	if same.ID != job.ID {
		t.Fatalf("requestId lost after restart: %q versus %q", same.ID, job.ID)
	}
	route := uploadJobsRoute + "/" + job.ID + "/input?verify=true"
	input := adminTestJSON[[]workspaceJobInputRow](t, f.request("first", http.MethodGet, route, nil, http.StatusOK))
	if len(input) != 2 || input[0].Offset != upload.ChunkSize || len(input[0].Chunks) != 1 ||
		input[0].Chunks[0] != fmt.Sprintf("%x", sha256.Sum256(first)) {
		t.Fatalf("wrong restart prefix: %+v", input)
	}
	duplicate := f.put("first", job.ID, 0, 0, first, http.StatusOK)
	if duplicate.Offset != r.Offset || duplicate.Ready {
		t.Fatalf("wrong duplicate receipt: %+v", duplicate)
	}
	bad := bytes.Clone(first)
	bad[0]++
	f.put("first", job.ID, 0, 0, bad, http.StatusConflict)
	writeUploadTestByte(t, stageName, bad[0])
	f.request("first", http.MethodGet, route, nil, http.StatusConflict)
	f.put("first", job.ID, 0, upload.ChunkSize, tail, http.StatusConflict)
	writeUploadTestByte(t, stageName, first[0])

	last := f.put("first", job.ID, 0, upload.ChunkSize, tail, http.StatusOK)
	if last.Offset != size || !last.Ready {
		t.Fatalf("wrong final receipt: %+v", last)
	}
	if r := f.put("first", job.ID, 1, 0, nil, http.StatusOK); !r.Ready || r.Offset != 0 {
		t.Fatalf("wrong empty file receipt: %+v", r)
	}
	done := f.done("first", job.ID, "completed")
	if done.Received == nil || *done.Received != size || done.Copied != size || done.Completed != 2 {
		t.Fatalf("wrong job summary: %+v", done)
	}
	// Retrying after publication must still answer that exact chunk, even
	// though the worker has moved the ready staging file.
	replayed := f.put("first", job.ID, 0, 0, first, http.StatusOK)
	if replayed.Offset != upload.ChunkSize || replayed.Ready {
		t.Fatalf("late replay lost its original receipt: %+v", replayed)
	}
	f.assertFile("first/sample.txt", append(first, tail...))
	f.assertFile("first/zero.txt", nil)
}

func writeUploadTestByte(t *testing.T, name string, value byte) {
	t.Helper()
	file, err := os.OpenFile(name, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := file.WriteAt([]byte{value}, 0)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		t.Fatal(err)
	}
}

func (f *uploadFixture) assertFile(name string, expected []byte) {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.files, name))
	if err != nil || !bytes.Equal(data, expected) {
		f.t.Fatalf("file %q: read %d bytes, expected %d: %v", name, len(data), len(expected), err)
	}
}

func TestUploadAuthAndCancellation(t *testing.T) {
	f := newUploadFixture(t)
	data := bytes.Repeat([]byte{'x'}, upload.ChunkSize)
	job := f.submit("second", jobs.Request{Kind: "upload", Items: []jobs.Item{
		uploadTestFile("/partial.txt", int64(len(data)+1)),
	}})
	f.put("", job.ID, 0, 0, data, http.StatusUnauthorized)
	f.put("first", job.ID, 0, 0, data, http.StatusNotFound)
	f.put("second", job.ID, 0, 0, data, http.StatusForbidden, "X-Finder-Username", "first")
	f.put("second", job.ID, 0, 0, data, http.StatusForbidden, "X-Finder-Username", "second", "X-Finder-Username", "second")
	f.put("second", job.ID, 0, 0, data, http.StatusOK, "X-Finder-Username", "second")

	f.sql(`INSERT INTO path_acl_policies(source,path,deny_all) VALUES ('Demo','/second/partial.txt',1)`)
	f.put("second", job.ID, 0, upload.ChunkSize, []byte("!"), http.StatusForbidden)
	route := uploadJobsRoute + "/" + job.ID
	f.request("second", http.MethodGet, route+"/input?verify=true", nil, http.StatusNotFound)
	f.sql(`DELETE FROM path_acl_policies WHERE source='Demo' AND path='/second/partial.txt'`)
	f.request("first", http.MethodPost, route+"/cancel", nil, http.StatusNotFound)
	f.request("second", http.MethodPost, route+"/cancel", nil, http.StatusOK)
	f.done("second", job.ID, "cancelled")
	f.put("second", job.ID, 0, 0, data, http.StatusConflict)
	for _, name := range []string{filepath.Join(f.stage, uploadStageName(job.ID, 0)), filepath.Join(f.files, "second", "partial.txt")} {
		if _, err := os.Stat(name); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("cancelled upload left %s: %v", name, err)
		}
	}
}

func TestUploadReadyBytesVerifiedBeforePublishing(t *testing.T) {
	f := newUploadFixture(t)
	if err := f.app.closeJobs(); err != nil {
		t.Fatal(err)
	}
	data := []byte("ready bytes")
	job := f.submit("second", jobs.Request{Kind: "upload", Items: []jobs.Item{
		uploadTestFile("/ready.txt", int64(len(data))),
	}})
	if receipt := f.put("second", job.ID, 0, 0, data, http.StatusOK); !receipt.Ready {
		t.Fatalf("upload failed to reach ready: %+v", receipt)
	}
	writeUploadTestByte(t, filepath.Join(f.stage, uploadStageName(job.ID, 0)), 'R')
	if err := f.app.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	f.done("second", job.ID, "failed")
	if _, err := os.Stat(filepath.Join(f.files, "second", "ready.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("worker published a changed ready stage: %v", err)
	}
}

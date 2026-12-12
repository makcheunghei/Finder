package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"finder.local/backend/internal/jobs"
)

func TestJobHTTPScopedControls(t *testing.T) {
	root := t.TempDir()
	files := filepath.Join(root, "files")
	for _, name := range []string{"first", "second"} {
		if err := os.MkdirAll(filepath.Join(files, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{
		BaseURL: "/finder/", PublicURL: "http://finder.test/finder/", Database: filepath.Join(root, "finder.sqlite"),
		BootstrapAdmin: BootstrapAdmin{Username: "admin", PasswordEnv: "JOB_TEST_PASSWORD"},
		Sources:        []SourceConfig{{Name: "Demo", Files: files, Trash: filepath.Join(root, "trash")}},
	}
	deps := Dependencies{LookupEnv: func(key string) (string, bool) {
		return adminTestPassword, key == "JOB_TEST_PASSWORD"
	}}
	a, err := Open(t.Context(), cfg, deps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	_, err = a.db.Writer.ExecContext(t.Context(), `INSERT INTO users(id,username,password_hash)
		SELECT '21','first',password_hash FROM users WHERE id='1' UNION ALL
		SELECT '22','second',password_hash FROM users WHERE id='1';
		INSERT INTO path_acls(source,path,user_id,rights,is_scope)
		VALUES ('Demo','/first','21',31,1), ('Demo','/second','22',31,1);`)
	if err != nil {
		t.Fatal(err)
	}
	requestClock := time.Now()
	anon := adminTestClient{app: a, ctx: t.Context(), clock: &requestClock}
	first := anon.login(t, "first", adminTestPassword, "finder-web")
	second := anon.login(t, "second", adminTestPassword, "native")
	call := func(client adminTestClient, method, suffix string, payload any, status int) workspaceJob {
		t.Helper()
		var body string
		if payload != nil {
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			body = string(raw)
		}
		response := client.request(t, method, workspaceTestJobs+suffix, body, "", status)
		if status >= 400 {
			return workspaceJob{}
		}
		return adminTestJSON[workspaceJob](t, response)
	}
	wait := func(client adminTestClient, id, state string) workspaceJob {
		t.Helper()
		var job workspaceJob
		for until := time.Now().Add(5 * time.Second); time.Now().Before(until); time.Sleep(10 * time.Millisecond) {
			job = call(client, "GET", "/"+id, nil, http.StatusOK)
			if job.State == state {
				return job
			}
		}
		t.Fatalf("job waited for %s, last response %+v", state, job)
		return job
	}
	request := jobs.Request{RequestID: jobs.NewID(), Kind: "mkdir",
		Items: []jobs.Item{{ToSource: "Demo", ToPath: "/original"}}}
	firstJob := call(first, "POST", "", request, http.StatusAccepted)
	if firstJob.Destination != "/" || firstJob.Items[0].ToPath != "/original" {
		t.Fatalf("submitted paths escaped the client scope: %+v", firstJob)
	}
	if replay := call(first, "POST", "", request, http.StatusAccepted); replay.ID != firstJob.ID {
		t.Fatalf("request ID replay admitted a second job: %s vs %s", replay.ID, firstJob.ID)
	}
	secondJob := call(second, "POST", "", request, http.StatusAccepted)
	if secondJob.ID == firstJob.ID {
		t.Fatal("same request ID in a different account returned the other account's job")
	}
	call(second, "POST", "/"+firstJob.ID+"/cancel", nil, http.StatusNotFound)
	request.Items[0].ToPath = "/different"
	call(first, "POST", "", request, http.StatusConflict)
	wait(first, firstJob.ID, "completed")
	wait(second, secondJob.ID, "completed")

	original := filepath.Join(files, "first", "original")
	if err := os.WriteFile(filepath.Join(original, "note"), []byte("recover me"), 0600); err != nil {
		t.Fatal(err)
	}
	drop := call(first, "POST", "", jobs.Request{RequestID: jobs.NewID(), Kind: "trash",
		Items: []jobs.Item{{FromSource: "Demo", FromPath: "/original/note"}}}, http.StatusAccepted)
	wait(first, drop.ID, "completed")
	if err := os.Remove(original); err != nil {
		t.Fatal(err)
	}
	undoRequest := jobs.Action{RequestID: jobs.NewID()}
	undo := call(first, "POST", fmt.Sprintf("/%s/undo", drop.ID), undoRequest, http.StatusOK)
	if replay := call(first, "POST", "/"+drop.ID+"/undo", undoRequest, http.StatusOK); replay.ID != undo.ID {
		t.Fatal("undo request replay changed the job ID")
	}
	blocked := wait(first, undo.ID, "failed")
	if blocked.Ordinal == nil || blocked.Code == nil || *blocked.Code != 422 || blocked.RetryPath != "/original/note" {
		t.Fatalf("missing parent did not produce a scoped retarget decision: %+v", blocked)
	}
	call(first, "POST", "/"+undo.ID+"/retarget", jobs.Action{
		Ordinal: blocked.Ordinal, Destination: "/restored",
	}, http.StatusOK)
	wait(first, undo.ID, "completed")
	data, err := os.ReadFile(filepath.Join(files, "first", "restored"))
	if err != nil || string(data) != "recover me" {
		t.Fatalf("retargeted object: %q, %v", data, err)
	}

	call(first, "POST", "/"+firstJob.ID+"/dismiss", nil, http.StatusOK)
	checkDismissedList := func() {
		t.Helper()
		list := adminTestJSON[[]workspaceJob](t, first.request(t, "GET", workspaceTestJobs, "", "", http.StatusOK))
		undoVisible := false
		for _, job := range list {
			switch job.ID {
			case firstJob.ID:
				t.Fatalf("dismissed job %s reappeared in the job list", job.ID)
			case undo.ID:
				undoVisible = true
			}
		}
		if !undoVisible {
			t.Fatalf("undismissed job %s disappeared from the job list", undo.ID)
		}
	}
	checkDismissedList()

	// Exercise the real recursive executor after the parent ordinal has
	// already consumed several decisions of different kinds.
	for _, dir := range []string{"incoming", "occupied"} {
		parent := filepath.Join(files, "first", dir)
		if err := os.Mkdir(parent, 0700); err != nil {
			t.Fatal(err)
		}
		for i := range 6 {
			name := filepath.Join(parent, fmt.Sprintf("%02d.txt", i))
			if err := os.WriteFile(name, []byte(dir), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	copyPath := func(from, to string) workspaceJob {
		return call(first, "POST", "", jobs.Request{RequestID: jobs.NewID(), Kind: "copy", Items: []jobs.Item{{
			FromSource: "Demo", FromPath: from, ToSource: "Demo", ToPath: to,
		}}}, http.StatusAccepted)
	}
	resolve := func(id, target, choice string, all bool) string {
		t.Helper()
		failed := wait(first, id, "failed")
		if failed.Conflict == nil || failed.Conflict.Path != target {
			t.Fatalf("expected conflict at %s: %+v", target, failed)
		}
		token := failed.Conflict.Token
		call(first, "POST", "/"+id+"/resolve", jobs.Action{Token: token, Choice: choice, ApplyAll: all}, http.StatusOK)
		return token
	}
	batch := copyPath("/incoming", "/occupied")
	resolve(batch.ID, "/occupied", "merge", false)
	resolve(batch.ID, "/occupied/00.txt", "keepBoth", false)
	resolve(batch.ID, "/occupied/01.txt", "skip", false)
	next := wait(first, batch.ID, "failed").Conflict
	if next == nil || next.Path != "/occupied/02.txt" {
		t.Fatalf("expected the third child conflict: %+v", next)
	}
	// Keep the worker at a reversible boundary until pause is requested.
	func() {
		release, err := a.lockJobPaths(t.Context(), jobPath{"Demo", "/first"})
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		call(first, "POST", "/"+batch.ID+"/resolve",
			jobs.Action{Token: next.Token, Choice: "replace", ApplyAll: true}, http.StatusOK)
		call(first, "POST", "/"+batch.ID+"/pause", nil, http.StatusOK)
	}()
	checkCounts := func(job workspaceJob, completed, copied int64) {
		t.Helper()
		if job.Count != 7 || job.Completed != completed || job.Skipped == nil || *job.Skipped != 1 ||
			job.Copied != copied || job.Total != int64(len("incoming")*5) || !job.Known {
			t.Fatalf("merge counts: state=%s count=%d completed=%d skipped=%v bytes=%d/%d known=%t",
				job.State, job.Count, job.Completed, job.Skipped, job.Copied, job.Total, job.Known)
		}
	}
	checkCounts(wait(first, batch.ID, "paused"), 2, int64(len("incoming")))
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), cfg, deps)
	if err != nil {
		t.Fatal(err)
	}
	a, first.app = reopened, reopened
	checkDismissedList()
	checkCounts(wait(first, batch.ID, "paused"), 2, int64(len("incoming")))
	call(first, "POST", "/"+batch.ID+"/resume", nil, http.StatusOK)
	checkCounts(wait(first, batch.ID, "completed"), 7, int64(len("incoming")*5))
	page := adminTestJSON[struct{ Items []workspaceJobItem }](t,
		first.request(t, "GET", workspaceTestJobs+"/"+batch.ID+"/items?first=0", "", "", http.StatusOK))
	if len(page.Items) != 7 || page.Items[0].State != "merged" || page.Items[1].Ordinal != 1 ||
		!strings.HasSuffix(page.Items[1].ToPath, " 2.txt") || page.Items[2].Ordinal != 2 ||
		page.Items[2].Path != "/incoming/01.txt" || page.Items[2].State != "skipped" {
		t.Fatalf("expanded merge items: %+v", page.Items)
	}
	for i := range 6 {
		want := "incoming"
		if i < 2 {
			want = "occupied"
		}
		name := filepath.Join(files, "first", "occupied", fmt.Sprintf("%02d.txt", i))
		got, err := os.ReadFile(name)
		if err != nil || string(got) != want {
			t.Fatalf("merge child %d: got %q (%v), want %q", i, got, err, want)
		}
	}

	stale := copyPath("/incoming/00.txt", "/occupied/00.txt")
	stalePrompt := wait(first, stale.ID, "failed").Conflict
	if stalePrompt == nil {
		t.Fatal("expected the original replacement prompt")
	}
	replacement := filepath.Join(files, "first", "external-replacement")
	if err := os.WriteFile(replacement, []byte("external replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	collision := filepath.Join(files, "first", "occupied", "00.txt")
	if err := os.Rename(replacement, collision); err != nil {
		t.Fatal(err)
	}
	call(first, "POST", "/"+stale.ID+"/resolve",
		jobs.Action{Token: stalePrompt.Token, Choice: "replace", ApplyAll: true}, http.StatusOK)
	freshPrompt := wait(first, stale.ID, "failed").Conflict
	if freshPrompt == nil || freshPrompt.Token == stalePrompt.Token {
		t.Fatalf("external replacement did not get a fresh prompt: %+v", freshPrompt)
	}
	call(first, "POST", "/"+stale.ID+"/resolve",
		jobs.Action{Token: stalePrompt.Token, Choice: "replace"}, http.StatusConflict)
	resolve(stale.ID, "/occupied/00.txt", "skip", false)
	wait(first, stale.ID, "completed")
	got, err := os.ReadFile(collision)
	if err != nil || string(got) != "external replacement" {
		t.Fatalf("new external bytes after stale decision and skip: %q (%v)", got, err)
	}
}

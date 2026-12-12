package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"finder.local/backend/internal/jobs"
)

func TestTrashHTTPUndoAcrossAppRestartAndRestoreReplace(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	files := filepath.Join(root, "files")
	if err := os.Mkdir(files, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		BaseURL: "/finder/", PublicURL: "http://finder.test/finder/",
		Database:       filepath.Join(root, "db.sqlite"),
		BootstrapAdmin: BootstrapAdmin{Username: "admin", PasswordEnv: "TRASH_TEST_PASSWORD"},
		Sources:        []SourceConfig{{Name: "Demo", Files: files, Trash: filepath.Join(root, "trash")}},
	}
	start := func() *App {
		t.Helper()
		instance, err := Open(ctx, cfg, Dependencies{
			LookupEnv: func(name string) (string, bool) { return adminTestPassword, name == cfg.BootstrapAdmin.PasswordEnv },
		})
		if err != nil {
			t.Fatal(err)
		}
		return instance
	}
	a := start()
	t.Cleanup(func() { _ = a.Close() })
	var bearer string
	request := func(method, route string, body any, status int) *httptest.ResponseRecorder {
		t.Helper()
		var payload []byte
		if body != nil {
			var err error
			payload, err = json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
		}
		r := httptest.NewRequestWithContext(ctx, method, "http://finder.test/finder"+route, bytes.NewReader(payload))
		if bearer == "" {
			r.Header.Set("X-Password", url.PathEscape(adminTestPassword))
		} else {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		if body != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s got status %d, want %d: %s", method, route, w.Code, status, w.Body.String())
		}
		return w
	}
	bearer = strings.TrimSpace(request("POST", "/api/auth/login?username=admin&session=native", nil, http.StatusOK).Body.String())
	const jobsURL = "/api/finder/jobs"
	submit := func(input jobs.Request) workspaceJob {
		t.Helper()
		input.RequestID = jobs.NewID()
		return adminTestJSON[workspaceJob](t, request("POST", jobsURL, input, http.StatusAccepted))
	}
	waitJob := func(id, state string) workspaceJob {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			result := adminTestJSON[workspaceJob](t, request("GET", jobsURL+"/"+id, nil, http.StatusOK))
			if result.State == state {
				return result
			}
			if result.State == "failed" || result.State == "cancelled" || time.Now().After(deadline) {
				t.Fatalf("job %s is %s, want %s: %+v", id, result.State, state, result)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}
	file := filepath.Join(files, "note.txt")
	write := func(contents string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	assertContents := func(contents string) {
		t.Helper()
		actual, err := os.ReadFile(file)
		if err != nil || string(actual) != contents {
			t.Fatalf("note.txt = %q, %v; want %q", actual, err, contents)
		}
	}
	listTrash := func() []workspaceTrashItem {
		t.Helper()
		return adminTestJSON[workspaceTrashPage](t, request("GET", "/api/trash?source=Demo", nil, http.StatusOK)).Items
	}
	deleteNote := func() workspaceJob {
		t.Helper()
		return waitJob(submit(jobs.Request{Kind: "trash", Items: []jobs.Item{{
			FromSource: "Demo", FromPath: "/note.txt",
		}}}).ID, "completed")
	}

	write("original edition")
	deleted := deleteNote()
	if deleted.Undoable == nil || !*deleted.Undoable || len(listTrash()) != 1 {
		t.Fatalf("trash failed to publish a visible row and Undo receipt: %+v", deleted)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	a = start()
	waitJob(submit(jobs.Request{Kind: "restore", UndoJob: deleted.ID}).ID, "completed")
	assertContents("original edition")
	if len(listTrash()) != 0 {
		t.Fatal("Undo should consume the deleted item's visible Trash row")
	}

	deleteNote()
	trashID := listTrash()[0].ID
	write("external edition")
	if _, err := a.db.Writer.ExecContext(ctx, `INSERT INTO shares(hash,user_id,source,path)
VALUES('note-share','1','Demo','/note.txt')`); err != nil {
		t.Fatal(err)
	}
	const shareURL = "/public/api/share/info?hash=note-share"
	request("GET", shareURL, nil, http.StatusOK)
	restore := submit(jobs.Request{Kind: "restore", Items: []jobs.Item{{Options: jobs.Options{TrashID: trashID}}}})
	waiting := waitJob(restore.ID, "failed")
	if waiting.Code == nil || *waiting.Code != http.StatusConflict || strings.TrimSpace(waiting.Reason) == "" {
		t.Fatalf("expected a reason for the restore collision: %+v", waiting)
	}
	conflict := waiting.Conflict
	if conflict == nil || conflict.Token == "" || conflict.Path != "/note.txt" {
		t.Fatalf("expected restore conflict for the existing file, got %+v", conflict)
	}
	request("POST", jobsURL+"/"+restore.ID+"/resolve", jobs.Action{Token: conflict.Token, Choice: "replace"}, http.StatusOK)
	waitJob(restore.ID, "completed")
	assertContents("original edition")
	request("GET", shareURL, nil, http.StatusNotFound)
	if rows := listTrash(); len(rows) != 1 || rows[0].ID == trashID {
		t.Fatalf("replaced edition should have a distinct Trash row: %+v", rows)
	}

	waitJob(submit(jobs.Request{Kind: "restore", UndoJob: restore.ID}).ID, "completed")
	assertContents("external edition")
	request("GET", shareURL, nil, http.StatusNotFound)
	beforeFiles := listTrash()
	if len(beforeFiles) != 1 || beforeFiles[0].OriginalPath != "/note.txt" {
		t.Fatalf("Undo should preserve the edition it moved away: %+v", beforeFiles)
	}

	// Exercise the final move/replace leg used by FileProvider after the
	// staged edit has been uploaded to a sibling .FinderEdit-* pathname.
	const edit = ".FinderEdit-http-test"
	editFile := filepath.Join(files, edit)
	if err := os.WriteFile(editFile, []byte("edition from Files"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Writer.ExecContext(ctx, `INSERT INTO shares(hash,user_id,source,path)
VALUES('files-share','1','Demo','/note.txt')`); err != nil {
		t.Fatal(err)
	}
	move := submit(jobs.Request{Kind: "move", Items: []jobs.Item{{
		FromSource: "Demo", FromPath: "/" + edit, ToSource: "Demo", ToPath: "/note.txt",
	}}})
	conflict = waitJob(move.ID, "failed").Conflict
	if conflict == nil || conflict.Token == "" || conflict.Path != "/note.txt" {
		t.Fatalf("expected FileProvider replacement conflict, got %+v", conflict)
	}
	request("POST", jobsURL+"/"+move.ID+"/resolve", jobs.Action{Token: conflict.Token, Choice: "replace"}, http.StatusOK)
	waitJob(move.ID, "completed")
	assertContents("edition from Files")
	if _, err := os.Stat(editFile); !os.IsNotExist(err) {
		t.Fatalf("successful Files move left its staged pathname: %v", err)
	}
	request("GET", "/public/api/share/info?hash=files-share", nil, http.StatusNotFound)
	rows := listTrash()
	if len(rows) != 2 {
		t.Fatalf("Files replacement failed to retain the old destination: %+v", rows)
	}
	for _, row := range rows {
		if row.ID == beforeFiles[0].ID {
			continue
		}
		previous, err := os.ReadFile(filepath.Join(cfg.Sources[0].Trash, row.ID))
		if err != nil || string(previous) != "external edition" {
			t.Fatalf("Files replacement retained %q, %v; want the displaced edition", previous, err)
		}
	}
}

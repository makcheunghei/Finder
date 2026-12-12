package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/source"
)

func (f *uploadFixture) conflict(user, id, previous string) workspaceJobConflict {
	f.t.Helper()
	job := f.wait(user, id, func(job workspaceJob) bool {
		return job.Conflict != nil && job.Conflict.Token != previous
	})
	return *job.Conflict
}

func (f *uploadFixture) resolve(user, id, token, decision string, want int) {
	f.t.Helper()
	body := []byte(fmt.Sprintf(`{"token":%q,"choice":%q,"applyAll":false}`, token, decision))
	f.request(user, http.MethodPost, uploadJobsRoute+"/"+id+"/resolve", body, want)
}

func TestMutationUploadFolderKeepBothAndUndo(t *testing.T) {
	f := newUploadFixture(t)
	collision := filepath.Join(f.files, "first", "Bundle")
	if err := os.WriteFile(collision, []byte("existing entry"), 0600); err != nil {
		t.Fatal(err)
	}
	payload := []byte("imported bytes")
	job := f.submit("first", jobs.Request{Kind: "upload", Items: []jobs.Item{
		uploadTestDirectory("/Bundle"),
		uploadTestDirectory("/Bundle/Nested"),
		uploadTestFile("/Bundle/Nested/item.txt", int64(len(payload))),
	}})
	f.put("first", job.ID, 2, 0, payload, http.StatusOK)
	conflict := f.conflict("first", job.ID, "")
	f.resolve("first", job.ID, conflict.Token, "keepBoth", http.StatusOK)
	done := f.done("first", job.ID, "completed")
	if len(done.Items) != 3 || done.Items[2].ToPath != "/Bundle (1)/Nested/item.txt" {
		t.Fatalf("manifest children did not follow their directory: %+v", done.Items)
	}
	f.assertFile("first/Bundle", []byte("existing entry"))
	f.assertFile("first/Bundle (1)/Nested/item.txt", payload)
	undo := f.undo("first", job.ID)
	f.done("first", undo.ID, "completed")
	f.assertFile("first/Bundle", []byte("existing entry"))
	if _, err := os.Stat(filepath.Join(f.files, "first", "Bundle (1)")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("undo did not remove the new empty directory: %v", err)
	}
}

func TestMutationReplacementTokenAndUndo(t *testing.T) {
	f := newUploadFixture(t)
	target := filepath.Join(f.files, "second", "note.txt")
	if err := os.WriteFile(target, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	body := []byte("imported")
	job := f.submit("second", jobs.Request{Kind: "upload", Items: []jobs.Item{uploadTestFile("/note.txt", int64(len(body)))}})
	f.put("second", job.ID, 0, 0, body, http.StatusOK)
	conflict := f.conflict("second", job.ID, "")
	if !slices.Contains(conflict.Choices, "replace") {
		t.Fatalf("replace missing: %+v", conflict)
	}
	if err := os.WriteFile(target, []byte("external"), 0600); err != nil {
		t.Fatal(err)
	}
	f.resolve("second", job.ID, conflict.Token, "replace", http.StatusOK)
	fresh := f.conflict("second", job.ID, conflict.Token)
	f.assertFile("second/note.txt", []byte("external"))
	f.resolve("second", job.ID, conflict.Token, "replace", http.StatusConflict)

	f.resolve("second", job.ID, fresh.Token, "replace", http.StatusOK)
	f.done("second", job.ID, "completed")
	f.assertFile("second/note.txt", body)
	trash := adminTestJSON[workspaceTrashPage](t, f.request("second", http.MethodGet, "/api/trash", nil, http.StatusOK))
	if len(trash.Items) != 1 || trash.Items[0].OriginalPath != "/note.txt" {
		t.Fatalf("replaced edition missing from Trash: %+v", trash)
	}
	undo := f.undo("second", job.ID)
	f.done("second", undo.ID, "completed")
	f.assertFile("second/note.txt", []byte("external"))
}

func TestMutationRecoversPublicationReceiptAndPreservesNewRevision(t *testing.T) {
	f := newUploadFixture(t)
	if err := f.app.closeJobs(); err != nil {
		t.Fatal(err)
	}
	body := []byte("pending publication receipt")
	job := f.submit("first", jobs.Request{Kind: "upload", Items: []jobs.Item{uploadTestFile("/note.txt", int64(len(body)))}})
	f.put("first", job.ID, 0, 0, body, http.StatusOK)

	// Stop between a durable rename and the transaction recording it. The
	// running job on disk should recover this exact publication on restart.
	disk := f.app.sources["Demo"]
	stage, err := disk.OpenWriteDir(source.StageArea, ".")
	if err != nil {
		t.Fatal(err)
	}
	parent, err := disk.OpenWriteDir(source.FilesArea, "first")
	if err != nil {
		_ = stage.Close()
		t.Fatal(err)
	}
	name := uploadStageName(job.ID, 0)
	info, err := stage.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	parentInfo, err := parent.Self()
	if err != nil {
		t.Fatal(err)
	}
	intent, err := json.Marshal(mutationReceipt{Path: "/first/note.txt", StageName: name, Stage: info, Parent: parentInfo.Identity})
	if err != nil {
		t.Fatal(err)
	}
	f.sql(`UPDATE finder_job_items SET mutation_receipt=?, state='running' WHERE job_id=?`, string(intent), job.ID)
	f.sql(`UPDATE finder_jobs SET state='running' WHERE id=?`, job.ID)
	f.sql(`UPDATE finder_job_work SET attempts=1 WHERE job_id=?`, job.ID)
	if err := stage.RenameNoReplace(name, parent, "note.txt"); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(stage.Sync(), parent.Sync(), stage.Close(), parent.Close(), f.app.Close()); err != nil {
		t.Fatal(err)
	}

	f.open()
	recovered := f.done("first", job.ID, "completed")
	if recovered.Undoable == nil || !*recovered.Undoable {
		t.Fatalf("recovery lost its Undo receipt: %+v", recovered)
	}
	f.assertFile("first/note.txt", body)
	revised := []byte("changed after publication")
	if err := os.WriteFile(filepath.Join(f.files, "first", "note.txt"), revised, 0600); err != nil {
		t.Fatal(err)
	}
	undo := f.undo("first", job.ID)
	f.done("first", undo.ID, "failed")
	f.assertFile("first/note.txt", revised)
}

func TestMutationCreateAndLibrary(t *testing.T) {
	f := newUploadFixture(t)
	for i := range 2 {
		job := f.submit("first", jobs.Request{
			Kind: "mkdir", AutoName: true, Items: []jobs.Item{{ToSource: "Demo", ToPath: "/New"}},
		})
		want := "/New"
		if i == 1 {
			want = "/New (1)"
		}
		if done := f.done("first", job.ID, "completed"); done.Items[0].ToPath != want {
			t.Fatalf("auto-name wanted %q, got %+v", want, done.Items)
		}
	}
	job := f.submit("first", jobs.Request{Kind: "create", Items: []jobs.Item{{ToSource: "Demo", ToPath: "/blank.txt"}}})
	f.done("first", job.ID, "completed")
	f.assertFile("first/blank.txt", nil)

	enabled := true
	steps := []struct {
		kind string
		item jobs.Item
	}{
		{"pin", jobs.Item{FromSource: "Demo", FromPath: "/New"}},
		{"shortcut", jobs.Item{FromSource: "Demo", FromPath: "/New", Options: jobs.Options{Alias: "My folder"}}},
		{"tag", jobs.Item{FromSource: "Demo", FromPath: "/blank.txt", Options: jobs.Options{Tag: "Fixture", Enabled: &enabled}}},
		{"unpin", jobs.Item{FromSource: "Demo", FromPath: "/New"}},
	}
	var unpin string
	for _, step := range steps {
		job := f.submit("first", jobs.Request{Kind: step.kind, Items: []jobs.Item{step.item}})
		f.done("first", job.ID, "completed")
		unpin = job.ID
	}
	undo := f.undo("first", unpin)
	f.done("first", undo.ID, "completed")
	read := func(user string) []workspaceMark {
		return adminTestJSON[[]workspaceMark](t, f.request(user, http.MethodGet, "/api/finder/library", nil, http.StatusOK))
	}
	marks := read("first")
	if len(marks) != 2 || marks[0].Path != "/New" || !marks[0].Favorite || marks[0].Alias != "My folder" ||
		marks[1].Path != "/blank.txt" || !slices.Equal(marks[1].Tags, []string{"Fixture"}) {
		t.Fatalf("wrong library marks: %+v", marks)
	}
	if marks := read("second"); len(marks) != 0 {
		t.Fatalf("library crossed account scope: %+v", marks)
	}
}

func TestMutationFileProviderEditChain(t *testing.T) {
	f := newUploadFixture(t)
	original := []byte("before third-party editing")
	if err := os.WriteFile(filepath.Join(f.files, "second", "edit.txt"), original, 0600); err != nil {
		t.Fatal(err)
	}
	staged := "/.FinderEdit-" + jobs.NewID()
	content := []byte("saved by third-party editor")
	job := f.submit("second", jobs.Request{Kind: "upload", Items: []jobs.Item{uploadTestFile(staged, int64(len(content)))}})
	f.put("second", job.ID, 0, 0, content, http.StatusOK)
	f.done("second", job.ID, "completed")
	f.assertFile("second/edit.txt", original)

	move := f.submit("second", jobs.Request{Kind: "move", Items: []jobs.Item{
		{FromSource: "Demo", FromPath: staged, ToSource: "Demo", ToPath: "/edit.txt"},
	}})
	conflict := f.conflict("second", move.ID, "")
	if conflict.Source != "Demo" || conflict.Path != "/edit.txt" || !slices.Contains(conflict.Choices, "replace") {
		t.Fatalf("FileProvider could not use the move conflict: %+v", conflict)
	}
	f.resolve("second", move.ID, conflict.Token, "replace", http.StatusOK)
	f.done("second", move.ID, "completed")
	f.assertFile("second/edit.txt", content)
	if _, err := os.Stat(filepath.Join(f.files, "second", staged)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("FileProvider staging file remained visible: %v", err)
	}
	trash := adminTestJSON[workspaceTrashPage](t, f.request("second", http.MethodGet, "/api/trash", nil, http.StatusOK))
	if len(trash.Items) != 1 || trash.Items[0].OriginalPath != "/edit.txt" {
		t.Fatalf("FileProvider's old edition missing from Trash: %+v", trash)
	}
}

func TestMutationCancelRetainsCommittedUploadItems(t *testing.T) {
	f := newUploadFixture(t)
	if err := os.WriteFile(filepath.Join(f.files, "first", "existing"), []byte("before"), 0600); err != nil {
		t.Fatal(err)
	}
	job := f.submit("first", jobs.Request{Kind: "upload", Items: []jobs.Item{
		uploadTestFile("/new", 5), uploadTestFile("/existing", 5),
	}})
	f.put("first", job.ID, 0, 0, []byte("first"), http.StatusOK)
	f.put("first", job.ID, 1, 0, []byte("later"), http.StatusOK)
	f.conflict("first", job.ID, "")
	f.request("first", http.MethodPost, uploadJobsRoute+"/"+job.ID+"/cancel", nil, http.StatusOK)
	cancelled := f.done("first", job.ID, "cancelled")
	if cancelled.Completed != 1 || cancelled.Undoable == nil || !*cancelled.Undoable {
		t.Fatalf("cancellation lost its committed item: %+v", cancelled)
	}
	f.assertFile("first/new", []byte("first"))
	f.assertFile("first/existing", []byte("before"))
	if _, err := os.Stat(filepath.Join(f.stage, uploadStageName(job.ID, 1))); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("cancelled conflict left a stage: %v", err)
	}
}

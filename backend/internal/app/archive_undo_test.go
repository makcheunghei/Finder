package app

import (
	"archive/tar"
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"finder.local/backend/internal/trash"
)

func TestArchiveUndoZIPAfterRestart(t *testing.T) {
	f := newUploadFixture(t)
	body := []byte("ordinary source text\n")
	writeArchiveFixture(t, f, "note.txt", body)
	request := jobs.Request{RequestID: jobs.NewID(), Kind: "archive", Items: []jobs.Item{{
		FromSource: "Demo", ToSource: "Demo", ToPath: "/bundle.zip",
		Options: jobs.Options{Paths: []string{"/note.txt"}, ArchiveFormat: "zip"},
	}}}
	job := f.submit("first", request)
	f.done("first", job.ID, "completed")
	output := filepath.Join(f.files, "first", "bundle.zip")
	reader, err := zip.OpenReader(output)
	if err != nil {
		t.Fatal(err)
	}
	if len(reader.File) != 1 || reader.File[0].Name != "note.txt" {
		t.Fatalf("unexpected ZIP contents: %v", reader.File)
	}
	member, err := reader.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	got, readErr := io.ReadAll(member)
	if err := errors.Join(readErr, member.Close(), reader.Close(), f.app.Close()); err != nil || string(got) != string(body) {
		t.Fatalf("read ZIP member: %q, %v", got, err)
	}
	f.open()
	if replay := f.submit("first", request); replay.ID != job.ID || replay.State != "completed" {
		t.Fatalf("archive request did not replay its completed job: %+v", replay)
	}
	f.done("first", f.undo("first", job.ID).ID, "completed")
	assertArchiveAbsent(t, output)
	f.assertFile("first/note.txt", body)
}

func TestArchiveUndoExtractRejectsChangedChild(t *testing.T) {
	f := newUploadFixture(t)
	seedArchiveExtract(t, f)
	job := f.submit("first", archiveTestExtract("/seed.tar.gz", "/expanded"))
	f.done("first", job.ID, "completed")
	root := filepath.Join(f.files, "first", "expanded")
	before, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(root, "nested", "item.txt")
	member, err := os.Stat(child)
	if err != nil {
		t.Fatal(err)
	}
	modified := []byte("edited\n")
	if int64(len(modified)) != member.Size() {
		t.Fatal("fixture must keep the same file size")
	}
	if err := os.WriteFile(child, modified, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(child, member.ModTime(), member.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(root)
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("fixture modified more than a descendant's revision: %v", err)
	}
	failed := f.done("first", f.undo("first", job.ID).ID, "failed")
	if failed.Code == nil || *failed.Code != http.StatusConflict {
		t.Fatalf("Undo accepted an edited descendant: %+v", failed)
	}
	f.assertFile("first/expanded/nested/item.txt", modified)
	items := adminTestJSON[workspaceTrashPage](t, f.request("first", http.MethodGet, "/api/trash", nil, http.StatusOK)).Items
	if len(items) != 0 {
		t.Fatalf("conflicting Undo moved the live directory: %+v", items)
	}
}

func TestArchiveUndoReplaceResumesAfterVaultRename(t *testing.T) {
	f := newUploadFixture(t)
	seedArchiveExtract(t, f)
	writeArchiveFixture(t, f, "expanded/original/old.txt", []byte("first occupant"))
	job := f.submit("first", archiveTestExtract("/seed.tar.gz", "/expanded"))
	conflict := f.conflict("first", job.ID, "")
	if !slices.Contains(conflict.Choices, "replace") {
		t.Fatalf("directory replacement unavailable: %+v", conflict)
	}
	root := filepath.Join(f.files, "first", "expanded")
	if err := os.Rename(root, root+"-outside"); err != nil {
		t.Fatal(err)
	}
	old := []byte("current occupant")
	writeArchiveFixture(t, f, "expanded/original/old.txt", old)
	f.resolve("first", job.ID, conflict.Token, "replace", http.StatusOK)
	fresh := f.conflict("first", job.ID, conflict.Token)
	f.assertFile("first/expanded/original/old.txt", old)
	f.resolve("first", job.ID, conflict.Token, "replace", http.StatusConflict)
	f.resolve("first", job.ID, fresh.Token, "replace", http.StatusOK)
	f.done("first", job.ID, "completed")
	f.assertFile("first/expanded/nested/item.txt", []byte("packed\n"))
	var step jobs.UndoStep
	var raw, oldID string
	ctx := t.Context()
	if err := f.app.db.Reader.QueryRowContext(ctx, `SELECT u.step, r.trash_id FROM finder_job_undo_steps u
		JOIN finder_trash_undo_refs r USING(job_id, ordinal) WHERE u.job_id=?`, job.ID).Scan(&raw, &oldID); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(raw), &step); err != nil {
		t.Fatal(err)
	}
	if err := f.app.closeJobs(); err != nil {
		t.Fatal(err)
	}
	undo := f.undo("first", job.ID)
	if err := store.Write(ctx, f.app.db.Writer, func(tx *sql.Tx) error {
		return jobs.InsertItem(ctx, tx, undo.ID, 0, step.Item, &step)
	}); err != nil {
		t.Fatal(err)
	}
	markArchiveRunning(f, undo.ID)
	assertArchiveCleanupProtected(t, f, oldID)
	original, err := loadMutationReceipt(ctx, f.app.db.Reader, jobs.Task{JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	vault := f.app.mutationVault()
	interrupted := errors.New("interrupted after the Undo vault rename")
	vault.Fault = func(point trash.Point) error {
		if point == trash.AfterRename {
			return interrupted
		}
		return nil
	}
	_, err = vault.Put(ctx, trash.PutRequest{Key: trash.Key{JobID: undo.ID, Purpose: "undo-publication"},
		OwnerID: "21", Source: "Demo", Path: step.Item.ToPath, Expected: original.Published,
		ExpectedParent: &source.WriteInfo{Identity: original.Parent, Mode: fs.ModeDir}})
	if !mutationTrashPending(err) || !errors.Is(err, interrupted) {
		t.Fatalf("expected interrupted Undo vault operation: %v", err)
	}
	assertArchiveAbsent(t, root)
	if err := f.app.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	f.done("first", undo.ID, "completed")
	f.assertFile("first/expanded/original/old.txt", old)
	f.assertFile("first/expanded-outside/original/old.txt", []byte("first occupant"))
	assertArchiveAbsent(t, filepath.Join(root, "nested"))
	items := adminTestJSON[workspaceTrashPage](t, f.request("first", http.MethodGet, "/api/trash", nil, http.StatusOK)).Items
	if len(items) != 1 || items[0].ID == oldID || items[0].OriginalPath != "/expanded" {
		t.Fatalf("Undo did not leave exactly the removed publication in Trash: %+v", items)
	}
}

func TestArchivePublicationRestartsAndRollsBack(t *testing.T) {
	for _, name := range []string{"renamed", "input-changed", "destination-occupied"} {
		t.Run(name, func(t *testing.T) {
			f := newUploadFixture(t)
			seedArchiveExtract(t, f)
			old := []byte("displaced directory")
			writeArchiveFixture(t, f, "expanded/original/old.txt", old)
			o := prepareArchiveReplace(t, f)
			root := filepath.Join(f.files, "first", "expanded")
			assertArchiveAbsent(t, root)
			assertArchiveCleanupProtected(t, f, o.receipt.TrashID)
			switch name {
			case "renamed":
				parent, err := openMutationParent(o.to, o.receipt.Path, o.receipt.Parent)
				if err != nil {
					t.Fatal(err)
				}
				if err := o.stage.RenameNoReplace(o.name, parent, "expanded"); err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(o.stage.Sync(), parent.Sync(), parent.Close()); err != nil {
					t.Fatal(err)
				}
			case "input-changed":
				writeArchiveFixture(t, f, "seed.tar.gz", []byte("input replaced outside Finder"))
			case "destination-occupied":
				writeArchiveFixture(t, f, "expanded/foreign.txt", []byte("new external occupant"))
			}
			if err := errors.Join(o.stage.Close(), f.app.Close()); err != nil {
				t.Fatal(err)
			}
			f.open()
			switch name {
			case "renamed":
				done := f.done("first", o.task.JobID, "completed")
				if done.Undoable == nil || !*done.Undoable {
					t.Fatalf("recovered publication lost Undo: %+v", done)
				}
				f.assertFile("first/expanded/nested/item.txt", []byte("packed\n"))
				f.done("first", f.undo("first", o.task.JobID).ID, "completed")
				f.assertFile("first/expanded/original/old.txt", old)
			case "input-changed":
				f.done("first", o.task.JobID, "failed")
				f.assertFile("first/expanded/original/old.txt", old)
			case "destination-occupied":
				f.done("first", o.task.JobID, "failed")
				f.assertFile("first/expanded/foreign.txt", []byte("new external occupant"))
				vault := filepath.Join(f.config.Sources[0].Trash, o.receipt.TrashID, "original", "old.txt")
				if got, err := os.ReadFile(vault); err != nil || string(got) != string(old) {
					t.Fatalf("rollback lost the old edition: %q, %v", got, err)
				}
			}
			assertArchiveAbsent(t, filepath.Join(o.to.StagePath, o.name))
		})
	}
}

func prepareArchiveReplace(t *testing.T, f *uploadFixture) *archiveJob {
	t.Helper()
	if err := f.app.closeJobs(); err != nil {
		t.Fatal(err)
	}
	request := archiveTestExtract("/seed.tar.gz", "/expanded")
	job := f.submit("first", request)
	markArchiveRunning(f, job.ID)
	ctx := t.Context()
	actor, err := f.app.jobActor(ctx, "21")
	if err != nil {
		t.Fatal(err)
	}
	acl, err := f.app.policy.Snapshot(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	item := request.Items[0]
	if err := normalizeArchiveJobItem(acl, request.Kind, &item); err != nil {
		t.Fatal(err)
	}
	task := jobs.Task{JobID: job.ID, Kind: request.Kind, Item: item, Actor: actor,
		Authorize: func(ctx context.Context, src, path string, action policy.Action) error {
			return f.app.authorizeJobPath(ctx, actor.UserID, src, path, action)
		}}
	disk := f.app.sources["Demo"]
	stage, err := disk.OpenWriteDir(source.StageArea, ".")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stage.Close() })
	o := &archiveJob{app: f.app, task: task, from: disk, to: disk, stage: stage, name: mutationStageName(task)}
	if err := o.build(ctx); err != nil {
		t.Fatal(err)
	}
	if result, err := o.choose(ctx); err != nil || result.Conflict == nil {
		t.Fatalf("expected a conflict before displacement: %+v, %v", result, err)
	} else {
		c := result.Conflict
		o.task.Decision = &jobs.Decision{Choice: "replace", Source: c.Source, Path: c.Path, Fingerprint: c.Fingerprint}
	}
	if result, err := o.choose(ctx); err != nil || result.Conflict != nil || o.receipt.Replace == nil {
		t.Fatalf("replacement intent was not recorded: %+v, %v", result, err)
	}
	o.receipt, err = f.app.trashMutationTarget(ctx, o.task, disk, o.receipt)
	if err != nil || o.receipt.TrashID == "" {
		t.Fatalf("replacement did not move into Trash: %+v, %v", o.receipt, err)
	}
	return o
}

func assertArchiveCleanupProtected(t *testing.T, f *uploadFixture, id string) {
	t.Helper()
	target, err := trash.ReadCleanupTarget(t.Context(), f.app.db.Reader, "21", id)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.app.mutationVault().Cleanup(t.Context(), trash.CleanupRequest{
		Key: trash.Key{JobID: jobs.NewID()}, Target: target,
		Authorize: func(targetPath string, action policy.Action) error {
			return f.app.authorizeJobPath(t.Context(), target.OwnerID, target.Source, targetPath, action)
		},
	})
	if !errors.Is(err, trash.ErrCleanupProtected) {
		t.Fatalf("cleanup did not protect live archive replacement %s: %v", id, err)
	}
}

func markArchiveRunning(f *uploadFixture, id string) {
	f.sql(`UPDATE finder_jobs SET state='running', count=1 WHERE id=?`, id)
	f.sql(`UPDATE finder_job_items SET state='running' WHERE job_id=?`, id)
	f.sql(`UPDATE finder_job_work SET attempts=1 WHERE job_id=?`, id)
}

func seedArchiveExtract(t *testing.T, f *uploadFixture) {
	t.Helper()
	name := filepath.Join(f.files, "first", "seed.tar.gz")
	writeArchiveTestTar(t, name, tar.Header{Name: "nested/item.txt", Mode: 0644, ModTime: time.Unix(1234567890, 0)}, []byte("packed\n"))
}

func writeArchiveFixture(t *testing.T, f *uploadFixture, name string, body []byte) {
	t.Helper()
	name = filepath.Join(f.files, "first", name)
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, body, 0644); err != nil {
		t.Fatal(err)
	}
}

func assertArchiveAbsent(t *testing.T, name string) {
	t.Helper()
	if _, err := os.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected %s to be absent: %v", name, err)
	}
}

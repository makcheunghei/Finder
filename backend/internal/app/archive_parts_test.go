package app

import (
	"archive/zip"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"finder.local/backend/internal/archive"
	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
)

func directFixture(t *testing.T, f *uploadFixture, extra string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for _, name := range []string{"Notes/香港.txt", "Guide.txt", "Empty/", extra} {
		if name == "" {
			continue
		}
		member, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if name != "Empty/" {
			if _, err = member.Write([]byte(name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	writeArchiveFixture(t, f, "Atlas.ZIP", b.Bytes())
	return b.Bytes()
}

func directRequest(dir string) jobs.Request {
	r := archiveTestExtract("/Atlas.ZIP", dir)
	r.Items[0].ExistingDirectory = true
	r.AutoName = true
	r.RequestID = jobs.NewID()
	return r
}

const listingURL = "/api/finder/archive?source=Demo&path=%2FAtlas.ZIP"

func TestArchivePreviewAndDirectExtraction(t *testing.T) {
	f := newUploadFixture(t)
	data := directFixture(t, f, "Atlas.ZIP")
	writeArchiveFixture(t, f, "Guide.txt", []byte("original"))
	writeArchiveFixture(t, f, "Notes/old.txt", []byte("old"))
	f.request("", "GET", listingURL, nil, 401)
	f.request("second", "GET", listingURL, nil, 404)
	f.request("first", "GET", listingURL+"&path=/other", nil, 400)
	w := f.request("first", "GET", listingURL, nil, 200)
	l := adminTestJSON[archive.Listing](t, w)
	if l.Format != "zip" || len(l.Entries) != 5 || l.TotalSize != int64(len("Guide.txtNotes/香港.txtAtlas.ZIP")) {
		t.Fatalf("listing: %+v", l)
	}
	assertArchiveAbsent(t, filepath.Join(f.files, "first", "Empty"))
	for _, dest := range []string{"/", "/Destination"} {
		if dest != "/" {
			writeArchiveFixture(t, f, "Destination/old.txt", []byte("original"))
		}
		req := directRequest(dest)
		job := f.submit("first", req)
		done := f.done("first", job.ID, "completed")
		if done.Completed != 4 || done.Count != 4 || done.Copied != l.TotalSize || done.Undoable == nil || !*done.Undoable {
			t.Fatalf("job: %+v", done)
		}
		if replay := f.submit("first", req); replay.ID != job.ID {
			t.Fatal("duplicate job")
		}
		roots := []string{"Guide.txt", "Notes", "Atlas.ZIP", "Empty"}
		if dest == "/" {
			roots = []string{"Guide (1).txt", "Notes (1)", "Atlas (1).ZIP", "Empty"}
		}
		base := filepath.Join("first", dest)
		f.assertFile(filepath.Join(base, roots[0]), []byte("Guide.txt"))
		f.assertFile(filepath.Join(base, roots[1], "香港.txt"), []byte("Notes/香港.txt"))
		f.assertFile(filepath.Join(base, roots[2]), []byte("Atlas.ZIP"))
		if st, err := os.Stat(filepath.Join(f.files, base, "Empty")); err != nil || !st.IsDir() {
			t.Fatal("missing empty folder")
		}
		if items, err := os.ReadDir(f.app.sources["Demo"].StagePath); err != nil || len(items) != 0 {
			t.Fatalf("stage not empty: %v %v", items, err)
		}
		if err := f.app.Close(); err != nil {
			t.Fatal(err)
		}
		f.open()
		f.done("first", f.undo("first", job.ID).ID, "completed")
		for _, name := range roots {
			assertArchiveAbsent(t, filepath.Join(f.files, base, name))
		}
		f.assertFile("first/Notes/old.txt", []byte("old"))
		f.assertFile("first/Guide.txt", []byte("original"))
		f.assertFile("first/Atlas.ZIP", data)
	}
	f.assertFile("first/Destination/old.txt", []byte("original"))
}

func TestArchiveDirectRejectsInvalidOrForbidden(t *testing.T) {
	f := newUploadFixture(t)
	directFixture(t, f, "../escape")
	f.request("first", "GET", listingURL, nil, 422)
	f.done("first", f.submit("first", directRequest("/")).ID, "failed")
	assertArchiveAbsent(t, filepath.Join(f.files, "first", "Guide.txt"))
	directFixture(t, f, "")
	req := directRequest("/")
	req.Items[0].ExistingDirectory = false
	rejectP3bJob(t, f, "first", req, 400)
	f.done("first", f.submit("first", directRequest("/missing")).ID, "failed")
	assertArchiveAbsent(t, filepath.Join(f.files, "first", "missing"))
	f.sql("UPDATE path_acls SET rights=? WHERE user_id='21'", policy.View)
	f.request("first", "GET", listingURL, nil, 403)
	rejectP3bJob(t, f, "first", directRequest("/"), 403)
}

func TestArchivePartsRestart(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		f := newUploadFixture(t)
		directFixture(t, f, "")
		if err := f.app.closeJobs(); err != nil {
			t.Fatal(err)
		}
		req := directRequest("/")
		job := f.submit("first", req)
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
		task := jobs.Task{JobID: job.ID, Kind: "extract", Item: req.Items[0], Actor: actor, AutoName: true}
		if err = normalizeArchiveJobItem(acl, task.Kind, &task.Item); err != nil {
			t.Fatal(err)
		}
		disk := f.app.sources["Demo"]
		stage, err := disk.OpenWriteDir(source.StageArea, ".")
		if err != nil {
			t.Fatal(err)
		}
		o := archiveJob{app: f.app, task: task, from: disk, to: disk, stage: stage, name: mutationStageName(task)}
		if err = o.build(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err = o.commitParts(ctx); err != nil {
			t.Fatal(err)
		}
		if cancel {
			f.sql("UPDATE finder_jobs SET state='cancelling' WHERE id=?", job.ID)
		}
		if err = errors.Join(stage.Close(), f.app.Close()); err != nil {
			t.Fatal(err)
		}
		f.open()
		if cancel {
			f.done("first", job.ID, "cancelled")
			assertArchiveAbsent(t, filepath.Join(f.files, "first", "Guide.txt"))
		} else {
			f.done("first", job.ID, "paused")
			f.request("first", "POST", uploadJobsRoute+"/"+job.ID+"/resume", nil, 200)
			f.done("first", job.ID, "completed")
			f.assertFile("first/Guide.txt", []byte("Guide.txt"))
		}
		if items, err := os.ReadDir(disk.StagePath); err != nil || len(items) != 0 {
			t.Fatalf("stage: %v %v", items, err)
		}
	}
}

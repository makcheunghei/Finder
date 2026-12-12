package app

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
)

func TestP3bRetentionWorkerSkipsReadOnlySources(t *testing.T) {
	f := newPreviewFixture(t)
	if f.app.stopRetention != nil {
		t.Fatal("retention started without a writable source")
	}
}

func rejectP3bJob(t *testing.T, f *uploadFixture, user string, request jobs.Request, want int) {
	t.Helper()
	request.RequestID = jobs.NewID()
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	f.request(user, http.MethodPost, uploadJobsRoute, body, want)
}

func vaultP3bFile(t *testing.T, f *uploadFixture, name, contents string) (string, string) {
	t.Helper()
	writeP3bFile(t, f, "first/"+name, contents)
	job := f.submit("first", jobs.Request{Kind: "trash", Items: []jobs.Item{{FromSource: "Demo", FromPath: "/" + name}}})
	f.done("first", job.ID, "completed")
	for _, entry := range listP3bTrash(t, f) {
		if entry.OriginalPath == "/"+name {
			return entry.ID, job.ID
		}
	}
	t.Fatalf("trashed fixture %q is missing", name)
	return "", ""
}

func listP3bTrash(t *testing.T, f *uploadFixture) []workspaceTrashItem {
	t.Helper()
	return adminTestJSON[workspaceTrashPage](t, f.request("first", http.MethodGet, "/api/trash?source=Demo", nil, http.StatusOK)).Items
}

func TestP3bArchiveDispatchHonorsOriginalPayloads(t *testing.T) {
	f := newUploadFixture(t)
	writeP3bFile(t, f, "first/note.txt", "P3b archive fixture")
	requests := []jobs.Request{
		// The P0 envelope accepts a set of paths and an explicit format.
		{Kind: "archive", Items: []jobs.Item{{
			FromSource: "Demo", ToSource: "Demo", ToPath: "/bundle.zip",
			Options: jobs.Options{Paths: []string{"/note.txt"}, ArchiveFormat: "zip"},
		}}},
		// Build 17 supplies a first path as well as the selected paths.
		{Kind: "archive", AutoName: true, Items: []jobs.Item{{
			FromSource: "Demo", FromPath: "/note.txt", ToSource: "Demo", ToPath: "/note.txt.zip",
			Options: jobs.Options{Paths: []string{"/note.txt"}},
		}}},
		{Kind: "extract", AutoName: true, Items: []jobs.Item{{
			FromSource: "Demo", FromPath: "/bundle.zip", ToSource: "Demo", ToPath: "/extracted",
		}}},
	}
	for _, request := range requests {
		job := f.submit("first", request)
		done := f.done("first", job.ID, "completed")
		if done.Completed != 1 || done.Count != 1 {
			t.Fatalf("%s produced incorrect counters: %+v", request.Kind, done)
		}
	}
	contents, err := os.ReadFile(filepath.Join(f.files, "first", "extracted", "note.txt"))
	if err != nil || string(contents) != "P3b archive fixture" {
		t.Fatalf("dispatched extract produced %q: %v", contents, err)
	}
}

func TestP3bEmptyFreezesSelectionAndCanBeCancelled(t *testing.T) {
	f := newUploadFixture(t)
	oldID, _ := vaultP3bFile(t, f, "old.txt", "confirmed selection")
	request := jobs.Request{Kind: "empty", Confirmed: true, Source: "Demo", RequestID: jobs.NewID()}
	rejectP3bJob(t, f, "first", jobs.Request{Kind: "purge", Items: []jobs.Item{{Options: jobs.Options{TrashID: oldID}}}}, http.StatusBadRequest)
	rejectP3bJob(t, f, "first", jobs.Request{Kind: "empty"}, http.StatusBadRequest)
	rejectP3bJob(t, f, "first", jobs.Request{Kind: "empty", Confirmed: true, Items: []jobs.Item{{Options: jobs.Options{TrashID: oldID}}}}, http.StatusBadRequest)
	var empty workspaceJob
	var lateID string
	func() {
		release, err := f.app.lockJobPaths(t.Context(), jobPath{source: "Demo", path: "/first/old.txt"})
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		empty = f.submit("first", request)
		lateID, _ = vaultP3bFile(t, f, "late.txt", "moved after confirmation")
	}()
	done := f.done("first", empty.ID, "completed")
	if done.Completed != 1 || done.Count != 1 {
		t.Fatalf("empty should cover the pinned item only: %+v", done)
	}
	if err := f.app.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	if replay := f.submit("first", request); replay.ID != empty.ID || replay.State != "completed" {
		t.Fatalf("confirmed empty replay made another job: %+v", replay)
	}
	assertLate := func() {
		t.Helper()
		if entries := listP3bTrash(t, f); len(entries) != 1 || entries[0].ID != lateID {
			t.Fatalf("expected only the later Trash entry, got %+v", entries)
		}
	}
	assertLate()

	var cancelled workspaceJob
	func() {
		release, err := f.app.lockJobPaths(t.Context(), jobPath{source: "Demo", path: "/first/late.txt"})
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		cancelled = f.submit("first", jobs.Request{Kind: "empty", Confirmed: true})
		f.request("first", http.MethodPost, uploadJobsRoute+"/"+cancelled.ID+"/cancel", nil, http.StatusOK)
	}()
	f.done("first", cancelled.ID, "cancelled")
	assertLate()
	f.done("first", f.submit("first", jobs.Request{Kind: "purge", Confirmed: true, Items: []jobs.Item{{
		Options: jobs.Options{TrashID: lateID},
	}}}).ID, "completed")
	if entries := listP3bTrash(t, f); len(entries) != 0 {
		t.Fatalf("purge left visible entries: %+v", entries)
	}
	f.done("first", f.submit("first", jobs.Request{Kind: "empty", Confirmed: true}).ID, "completed")
}

func TestP3bArchiveLocksEverySelectionAndRechecksDownload(t *testing.T) {
	f := newUploadFixture(t)
	for _, folder := range []string{"alpha", "beta", "bundles"} {
		if err := os.Mkdir(filepath.Join(f.files, "first", folder), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeP3bFile(t, f, "first/alpha/report.txt", "approved input")
	writeP3bFile(t, f, "first/beta/notes.txt", "separately permitted input")
	request := jobs.Request{Kind: "archive", Items: []jobs.Item{{
		FromSource: "Demo", FromPath: "/alpha/report.txt",
		ToSource: "Demo", ToPath: "/bundles/monthly.zip",
		Options: jobs.Options{Paths: []string{"/alpha/report.txt", "/beta/notes.txt"}},
	}}}
	var job workspaceJob
	func() {
		release, err := f.app.lockJobPaths(t.Context(), jobPath{"Demo", "/first/beta"})
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		job = f.submit("first", request)
		f.done("first", job.ID, "running")
		// An independently permitted sibling job can still run while the
		// archive waits on the second selection.
		f.done("first", f.submit("first", jobs.Request{Kind: "create",
			Items: []jobs.Item{{ToSource: "Demo", ToPath: "/alpha/independent.txt"}},
		}).ID, "completed")
		f.sql(`INSERT INTO path_acls(source,path,user_id,rights,is_scope) VALUES('Demo','/first/beta','21',?,0)`, policy.View)
	}()
	failed := f.done("first", job.ID, "failed")
	if failed.Completed != 0 || failed.Count != 1 {
		t.Fatalf("archive with revoked download reported completion: %+v", failed)
	}
	bundle := filepath.Join(f.files, "first", "bundles", "monthly.zip")
	if _, err := os.Lstat(bundle); !os.IsNotExist(err) {
		t.Fatalf("archive published after permission change: %v", err)
	}
	rejectP3bJob(t, f, "first", request, http.StatusForbidden)
	f.sql(`DELETE FROM path_acls WHERE source='Demo' AND path='/first/beta'`)
	f.done("first", f.submit("first", request).ID, "completed")
	archive, err := zip.OpenReader(bundle)
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	names := make([]string, 0, len(archive.File))
	for _, member := range archive.File {
		names = append(names, member.Name)
	}
	slices.Sort(names)
	if want := []string{"alpha/report.txt", "beta/notes.txt"}; !slices.Equal(names, want) {
		t.Fatalf("archive members %v, want %v", names, want)
	}
}

func TestP3bArchiveLocksCanonicalInputsAndDestinationParent(t *testing.T) {
	a := &App{jobEngine: jobs.New(jobs.Config{})}
	task := jobs.Task{Kind: "archive", Item: jobs.Item{
		FromSource: "Demo", FromPath: "/team/alpha/report.txt", ToSource: "Shared", ToPath: "/bundles/monthly.zip",
		Options: jobs.Options{Paths: []string{"/team/alpha/report.txt", "/team/beta/notes.txt"}},
	}}
	release, err := a.lockJobTask(t.Context(), task)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, target := range []jobPath{
		{"Demo", "/team/alpha/report.txt"}, {"Demo", "/team/beta"}, {"Shared", "/bundles/another.zip"},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		unlock, err := a.lockJobPaths(ctx, target)
		cancel()
		if err == nil {
			unlock()
			t.Fatalf("archive lock missed %+v", target)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("waiting for %+v: %v", target, err)
		}
	}
}

package transfer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"finder.local/backend/internal/trash"
	"golang.org/x/sys/unix"
)

type testTransfer struct {
	root   string
	target string
	kind   string
	item   jobs.Item
}

func newTestTransfer(t *testing.T) testTransfer {
	t.Helper()
	f := testTransfer{root: t.TempDir(), kind: "move", item: jobs.Item{
		FromSource: "source", FromPath: "/folder", ToSource: "target", ToPath: "/folder",
	}}
	if other := os.Getenv("FINDER_TEST_TARGET_TMPDIR"); other != "" {
		target, err := os.MkdirTemp(other, "finder-transfer-")
		if err != nil {
			t.Fatal(err)
		}
		f.target = target
		t.Cleanup(func() {
			if err := os.RemoveAll(target); err != nil {
				t.Error(err)
			}
		})
	}
	for _, area := range []string{"source", "target"} {
		if err := os.MkdirAll(f.name(area, "files"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f testTransfer) name(relative ...string) string {
	if f.target != "" && len(relative) > 0 && relative[0] == "target" {
		return filepath.Join(append([]string{f.target}, relative[1:]...)...)
	}
	return filepath.Join(append([]string{f.root}, relative...)...)
}

func (f testTransfer) open(t *testing.T) (Service, func()) {
	t.Helper()
	db, err := store.Open(t.Context(), f.name("test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	s := Service{DB: db, Sources: make(map[string]*source.Source)}
	for _, name := range []string{"source", "target"} {
		disk, err := source.Open(name, f.name(name, "files"), f.name(name, "trash"), false)
		if err != nil {
			t.Fatal(err)
		}
		s.Sources[name] = disk
	}
	if f.target != "" {
		from, err := s.Sources["source"].OpenWriteDir(source.FilesArea, ".")
		if err != nil {
			t.Fatal(err)
		}
		defer from.Close()
		to, err := s.Sources["target"].OpenWriteDir(source.FilesArea, ".")
		if err != nil {
			t.Fatal(err)
		}
		defer to.Close()
		if from.SameMount(to) {
			t.Fatal("FINDER_TEST_TARGET_TMPDIR must use a separate mount")
		}
	}
	s.Trash = trash.Service{DB: db, Sources: s.Sources}
	return s, func() {
		t.Helper()
		for _, disk := range s.Sources {
			if err := disk.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func (f testTransfer) task(id string) jobs.Task {
	return jobs.Task{JobID: id, Actor: policy.Principal{UserID: "1"}, Kind: f.kind, Item: f.item}
}

func dbTask(t *testing.T, db *store.DB, task jobs.Task) {
	t.Helper()
	ctx := t.Context()
	if _, err := db.Writer.ExecContext(ctx, `INSERT OR IGNORE INTO users(id,username,password_hash) VALUES ('1','fixture','')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Writer.ExecContext(ctx, `INSERT INTO finder_jobs(id,user_id,kind,state,source_name,path,created,updated)
		VALUES (?,'1',?,'running',?,?,0,0)`, task.JobID, task.Kind, task.Item.FromSource, task.Item.FromPath); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Writer.ExecContext(ctx, `INSERT INTO finder_job_items(job_id,ordinal,state,from_source,from_path,to_source,to_path)
		VALUES (?,?,'running',?,?,?,?)`, task.JobID, task.Ordinal, task.Item.FromSource, task.Item.FromPath,
		task.Item.ToSource, task.Item.ToPath); err != nil {
		t.Fatal(err)
	}
}

func makeTree(t *testing.T, f testTransfer) time.Time {
	t.Helper()
	root := f.name("source", "files", "folder")
	if err := os.MkdirAll(filepath.Join(root, "empty"), 0751); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("visible.txt", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(root, "visible.txt")
	write(t, name, "before", 0640)
	if err := unix.Setxattr(name, "user.test", []byte{0, 3, 1}, 0); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(1696032000, 321456789)
	if err := os.Chtimes(name, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	return stamp
}

func write(t *testing.T, file, content string, mode fs.FileMode) {
	t.Helper()
	if err := os.WriteFile(file, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, name, want string) {
	t.Helper()
	actual, err := os.ReadFile(name)
	if err != nil || string(actual) != want {
		t.Fatalf("%s: got %q, %v, want %q", name, actual, err, want)
	}
}

func assertMoved(t *testing.T, f testTransfer, stamp time.Time) {
	t.Helper()
	root := f.name("target", "files", "folder")
	name := filepath.Join(root, "visible.txt")
	read(t, name, "before")
	info, err := os.Stat(name)
	if err != nil || info.Mode().Perm() != 0640 || !info.ModTime().Equal(stamp) {
		t.Fatalf("stat %s: %v, %v", name, info, err)
	}
	var attr [5]byte
	if n, err := unix.Getxattr(name, "user.test", attr[:]); err != nil || n != 3 || attr != [5]byte{0, 3, 1} {
		t.Fatalf("xattr: %v, %d, %v", attr, n, err)
	}
	if link, err := os.Readlink(filepath.Join(root, "link")); err != nil || link != "visible.txt" {
		t.Fatalf("symlink: %q, %v", link, err)
	}
	if entries, err := os.ReadDir(filepath.Join(root, "empty")); err != nil || len(entries) != 0 {
		t.Fatalf("empty directory: %v, %v", entries, err)
	}
	if _, err := os.Lstat(f.name("source", "files", "folder")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("original source still exists: %v", err)
	}
	noPrivateCopies(t, f)
}

func noPrivateCopies(t *testing.T, f testTransfer) {
	t.Helper()
	for _, dir := range []string{f.name("source", "park"), f.name("target", "stage")} {
		if contents, err := os.ReadDir(dir); err != nil || len(contents) != 0 {
			t.Fatalf("unexpected private copies in %s: %v, %v", dir, contents, err)
		}
	}
}

type atPoint func(Point) error

func (f atPoint) Reached(p Point) error { return f(p) }

func TestTransferCrashWorker(t *testing.T) {
	root := os.Getenv("FINDER_TEST_TRANSFER_ROOT")
	if root == "" {
		return
	}
	f := testTransfer{root: root, target: os.Getenv("FINDER_TEST_TRANSFER_TARGET"), kind: "move", item: jobs.Item{
		FromSource: "source", FromPath: "/folder", ToSource: "target", ToPath: "/folder",
	}}
	s, close := f.open(t)
	defer close()
	s.Observe = atPoint(func(p Point) error {
		if p == Point(os.Getenv("FINDER_TEST_TRANSFER_POINT")) {
			os.Exit(73)
		}
		return nil
	})
	t.Fatalf("expected crash hook, got %v", func() error {
		_, err := s.Run(t.Context(), f.task("move"))
		return err
	}())
}

func (f testTransfer) crash(t *testing.T, p Point) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestTransferCrashWorker$")
	cmd.Env = append(os.Environ(), "FINDER_TEST_TRANSFER_ROOT="+f.root, "FINDER_TEST_TRANSFER_TARGET="+f.target, "FINDER_TEST_TRANSFER_POINT="+string(p))
	out, err := cmd.CombinedOutput()
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.ExitCode() != 73 {
		t.Fatalf("%s: child did not stop at hook: %v\n%s", p, err, out)
	}
}

func TestMoveRecoveryAcrossProcesses(t *testing.T) {
	for _, p := range []Point{AfterStage, AfterPublish, AfterPark, BeforeVerify, AfterVerify} {
		t.Run(string(p), func(t *testing.T) {
			f := newTestTransfer(t)
			stamp := makeTree(t, f)
			task := f.task("move")
			s, close := f.open(t)
			dbTask(t, s.DB, task)
			close()
			f.crash(t, p)
			s, close = f.open(t)
			defer close()
			task.Recovering = true
			for range 2 {
				res, err := s.Run(t.Context(), task)
				if err != nil || res.State != "completed" || !res.Published || res.Copied != 6 || res.Undo == nil {
					t.Fatalf("%s: %+v, %v", p, res, err)
				}
			}
			assertMoved(t, f, stamp)
		})
	}
}

func TestMoveRestoresAfterCollisionAndOldFDWrite(t *testing.T) {
	f := newTestTransfer(t)
	makeTree(t, f)
	fd, err := os.OpenFile(f.name("source", "files", "folder", "visible.txt"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	task := f.task("move")
	s, close := f.open(t)
	dbTask(t, s.DB, task)
	close()
	f.crash(t, AfterPark)
	if _, err := fd.WriteAt([]byte("latest"), 0); err != nil {
		t.Fatal(err)
	}
	if err := fd.Sync(); err != nil {
		t.Fatal(err)
	}
	write(t, f.name("source", "files", "folder"), "external occupant", 0600)
	s, close = f.open(t)
	defer close()
	task.Recovering = true
	res, err := s.Run(t.Context(), task)
	if err != nil || !res.Published || res.State != "failed" || res.RecoveryPath == "" || res.RecoveryPath == "/folder" {
		t.Fatalf("safety result: %+v, %v", res, err)
	}
	read(t, f.name("source", "files", "folder"), "external occupant")
	read(t, f.name("source", "files", res.RecoveryPath, "visible.txt"), "latest")
	read(t, f.name("target", "files", "folder", "visible.txt"), "before")
	noPrivateCopies(t, f)
}

func TestF5RevalidatesDestinationAfterRestart(t *testing.T) {
	f := newTestTransfer(t)
	makeTree(t, f)
	task := f.task("move")
	s, close := f.open(t)
	dbTask(t, s.DB, task)
	close()
	f.crash(t, AfterVerify)
	write(t, f.name("target", "files", "folder", "visible.txt"), "new destination", 0640)
	s, close = f.open(t)
	defer close()
	res, err := s.Run(t.Context(), task)
	if err != nil || res.State != "failed" || res.RecoveryPath != "/folder" {
		t.Fatalf("failed move should have restored source: %+v, %v", res, err)
	}
	read(t, f.name("source", "files", "folder", "visible.txt"), "before")
	read(t, f.name("target", "files", "folder", "visible.txt"), "new destination")
	noPrivateCopies(t, f)
}

func TestMergeDurablePartsAndStaleDecision(t *testing.T) {
	f := newTestTransfer(t)
	f.kind = "copy"
	for _, disk := range []string{"source", "target"} {
		dir := f.name(disk, "files", "folder")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for i := range 60 {
			write(t, filepath.Join(dir, fmt.Sprintf("%02d.txt", i)), disk, 0640)
		}
	}
	s, close := f.open(t)
	task := f.task("merge")
	dbTask(t, s.DB, task)
	decide := func(old jobs.Result, choice string) {
		t.Helper()
		if old.Conflict == nil {
			t.Fatalf("wanted conflict, got %+v", old)
		}
		task.Decision = &jobs.Decision{Source: old.Conflict.Source, Path: old.Conflict.Path, Choice: choice, Fingerprint: old.Conflict.Fingerprint}
	}
	run := func() jobs.Result {
		t.Helper()
		res, err := s.Run(t.Context(), task)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	decide(run(), "merge")
	decide(run(), "keepBoth")
	decide(run(), "skip")
	stale := run()
	decide(stale, "replace")
	write(t, f.name("target", "files", "folder", "02.txt"), "external", 0640)
	fresh := run()
	if fresh.Conflict == nil || fresh.Conflict.Fingerprint == stale.Conflict.Fingerprint || fresh.Conflict.Path != "/folder/02.txt" {
		t.Fatalf("stale decision should prompt again: %+v", fresh)
	}
	read(t, f.name("target", "files", "folder", "02.txt"), "external")
	task.Checkpoint = func(context.Context, jobs.Progress) error { return jobs.ErrPaused }
	if _, err := s.Run(t.Context(), task); !errors.Is(err, jobs.ErrPaused) {
		t.Fatalf("pause: %v", err)
	}
	query := func() {
		t.Helper()
		var completed, skipped, total, copied int
		err := s.DB.Reader.QueryRowContext(t.Context(), `SELECT
			count(*) FILTER (WHERE state IN ('completed','merged','skipped')),count(*) FILTER (WHERE state='skipped'),
			count(*),sum(copied) FROM finder_job_merge_parts WHERE job_id='merge'`).Scan(&completed, &skipped, &total, &copied)
		if err != nil || completed != 2 || skipped != 1 || total != 60 || copied != 6 {
			t.Fatalf("interim merge report: completed %d skipped %d count %d copied %d (%v)", completed, skipped, total, copied, err)
		}
	}
	query()
	close()
	s, close = f.open(t)
	defer close()
	query()
	task.Checkpoint = nil
	task.Recovering = true
	for i := 2; i < 60; i++ {
		next := run()
		if next.Conflict == nil || next.Conflict.Path != fmt.Sprintf("/folder/%02d.txt", i) {
			t.Fatalf("conflict %d: %+v", i, next)
		}
		decide(next, "replace")
	}
	result := run()
	if result.State != "merged" || result.Copied != 59*6 || result.Undo == nil {
		t.Fatalf("merged result: %+v", result)
	}
	read(t, f.name("target", "files", "folder", "00 2.txt"), "source")
	read(t, f.name("target", "files", "folder", "01.txt"), "target")
	read(t, f.name("target", "files", "folder", "02.txt"), "source")
	var count int
	if err := s.DB.Reader.QueryRowContext(t.Context(), `SELECT count(*) FROM finder_trash WHERE state='trashed'`).Scan(&count); err != nil || count != 58 {
		t.Fatalf("replace receipts: %d, %v", count, err)
	}
	undo := f.task("undo")
	undo.Undo = result.Undo
	dbTask(t, s.DB, undo)
	if res, err := s.Run(t.Context(), undo); err != nil || !res.Published {
		t.Fatalf("undo: %+v, %v", res, err)
	}
	read(t, f.name("target", "files", "folder", "02.txt"), "external")
	if _, err := os.Lstat(f.name("target", "files", "folder", "00 2.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("undo left keep-both copy: %v", err)
	}
}

func TestF1RecoveryDoesNotClobberExternalDestination(t *testing.T) {
	f := newTestTransfer(t)
	makeTree(t, f)
	task := f.task("move")
	s, close := f.open(t)
	dbTask(t, s.DB, task)
	close()
	f.crash(t, AfterStage)
	write(t, f.name("target", "files", "folder"), "external destination", 0600)
	s, close = f.open(t)
	defer close()
	task.Recovering = true
	res, err := s.Run(t.Context(), task)
	if err != nil || res.Conflict == nil || res.Published || res.Conflict.Path != "/folder" {
		t.Fatalf("missing collision: %+v, %v", res, err)
	}
	read(t, f.name("target", "files", "folder"), "external destination")
	read(t, f.name("source", "files", "folder", "visible.txt"), "before")
	noPrivateCopies(t, f)
}

func TestSameVolumeRenameRetainsSymlinkInode(t *testing.T) {
	f := newTestTransfer(t)
	makeTree(t, f)
	f.kind = "rename"
	f.item.ToSource = "source"
	f.item.FromPath, f.item.ToPath = "/folder/link", "/folder/renamed"
	task := f.task("rename")
	s, close := f.open(t)
	defer close()
	dbTask(t, s.DB, task)
	old := f.name("source", "files", "folder", "link")
	prior, err := os.Lstat(old)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Run(t.Context(), task)
	if err != nil || res.State != "completed" || res.Undo == nil {
		t.Fatalf("rename: %+v, %v", res, err)
	}
	moved := f.name("source", "files", "folder", "renamed")
	now, err := os.Lstat(moved)
	if err != nil || !os.SameFile(prior, now) {
		t.Fatalf("rename changed inode: %v, %v", now, err)
	}
	undo := f.task("undo")
	undo.Undo = res.Undo
	dbTask(t, s.DB, undo)
	if res, err := s.Run(t.Context(), undo); err != nil || !res.Published {
		t.Fatalf("undo: %+v, %v", res, err)
	}
	if link, err := os.Readlink(old); err != nil || link != "visible.txt" {
		t.Fatalf("restore link: %q, %v", link, err)
	}
}

func TestRetirementRecoveryPreservesSubtreeCollision(t *testing.T) {
	f := newTestTransfer(t)
	makeTree(t, f)
	task := f.task("move")
	s, close := f.open(t)
	dbTask(t, s.DB, task)
	close()
	f.crash(t, AfterVerify)
	s, close = f.open(t)
	defer close()
	p, err := s.load(t.Context(), task, ".")
	if err != nil {
		t.Fatal(err)
	}
	var leaf int
	for i, entry := range p.Tree.Nodes {
		if entry.Path == "visible.txt" {
			leaf = i
		}
	}
	if leaf == 0 {
		t.Fatal("missing leaf in retirement plan")
	}
	key := journalKey(task, ".")
	parked := f.name("source", "park", key, "visible.txt")
	retirement := f.name("source", "park", key+"-retire")
	if err := os.Mkdir(retirement, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(parked, filepath.Join(retirement, fmt.Sprint(leaf))); err != nil {
		t.Fatal(err)
	}
	write(t, parked, "external in parked tree", 0640)
	task.Recovering = true
	res, err := s.Run(t.Context(), task)
	if err != nil || res.State != "failed" || res.RecoveryPath != "/folder" {
		t.Fatalf("a replaced descendant needs visible recovery: %+v, %v", res, err)
	}
	read(t, f.name("source", "files", "folder", "visible.txt"), "external in parked tree")
	read(t, f.name("source", "files", "folder", "visible (recovered 1).txt"), "before")
	read(t, f.name("target", "files", "folder", "visible.txt"), "before")
	noPrivateCopies(t, f)
}

func TestInPlaceDestinationChangeAtF5RetainsSource(t *testing.T) {
	f := newTestTransfer(t)
	makeTree(t, f)
	task := f.task("move")
	s, close := f.open(t)
	defer close()
	dbTask(t, s.DB, task)
	s.Observe = atPoint(func(p Point) error {
		if p == AfterVerify {
			write(t, f.name("target", "files", "folder", "visible.txt"), "changed after verification", 0640)
		}
		return nil
	})
	res, err := s.Run(t.Context(), task)
	if err != nil || res.State != "failed" || res.RecoveryPath != "/folder" {
		t.Fatalf("source must be restored when destination changed: %+v, %v", res, err)
	}
	read(t, f.name("target", "files", "folder", "visible.txt"), "changed after verification")
	read(t, f.name("source", "files", "folder", "visible.txt"), "before")
}

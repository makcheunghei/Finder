package trash_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"finder.local/backend/internal/trash"
)

const owner = "10"

var interrupted = errors.New("synthetic process interruption")

type fixture struct {
	t     *testing.T
	ctx   context.Context
	files string
	vault string
	db    string
	svc   trash.Service
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	f := &fixture{
		t: t, ctx: t.Context(), files: filepath.Join(root, "files"),
		vault: filepath.Join(root, "trash"), db: filepath.Join(root, "finder.sqlite"),
	}
	must(t, os.Mkdir(f.files, 0700))
	f.open()
	_, err := f.svc.DB.Writer.ExecContext(f.ctx,
		`INSERT INTO users(id, username, password_hash) VALUES ('10','owner',''), ('20','other','')`)
	must(t, err)
	return f
}

func (f *fixture) open() {
	f.t.Helper()
	db, err := store.Open(f.ctx, f.db)
	must(f.t, err)
	f.t.Cleanup(func() { _ = db.Close() })
	disk, err := source.Open("Demo", f.files, f.vault, false)
	must(f.t, err)
	f.t.Cleanup(func() { _ = disk.Close() })
	f.svc = trash.Service{DB: db, Sources: map[string]*source.Source{"Demo": disk}}
}

func (f *fixture) restart() {
	f.t.Helper()
	must(f.t, f.svc.Sources["Demo"].Close())
	must(f.t, f.svc.DB.Close())
	f.open()
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) write(name, contents string) {
	f.t.Helper()
	filename := filepath.Join(f.files, name)
	must(f.t, os.MkdirAll(filepath.Dir(filename), 0700))
	must(f.t, os.WriteFile(filename, []byte(contents), 0600))
}

func assertFile(t *testing.T, path, contents string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != contents {
		t.Fatalf("%s: got %q, %v; want %q", path, data, err, contents)
	}
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s: expected absence, got %v", path, err)
	}
}

func key(job string) trash.Key {
	return trash.Key{JobID: job, Purpose: job}
}

func (f *fixture) put(job, name string) trash.Entry {
	f.t.Helper()
	entry, err := f.svc.Put(f.ctx, trash.PutRequest{Key: key(job), OwnerID: owner, Source: "Demo", Path: name})
	must(f.t, err)
	return entry
}

func (f *fixture) share(hash, path string) {
	f.t.Helper()
	_, err := f.svc.DB.Writer.ExecContext(f.ctx,
		`INSERT INTO shares(hash,user_id,source,path) VALUES (?,?,'Demo',?)`, hash, owner, path)
	must(f.t, err)
}

func (f *fixture) assertDisabled(hash string, want bool) {
	f.t.Helper()
	var disabled bool
	must(f.t, f.svc.DB.Reader.QueryRowContext(f.ctx,
		`SELECT EXISTS(SELECT 1 FROM finder_disabled_shares WHERE hash=?)`, hash).Scan(&disabled))
	if disabled != want {
		f.t.Fatalf("share %s disabled = %v, want %v", hash, disabled, want)
	}
}

func TestTrashReconcileOnEitherSideOfRename(t *testing.T) {
	for _, point := range []trash.Point{trash.AfterPlan, trash.AfterRename, trash.AfterSync} {
		t.Run(string(point), func(t *testing.T) {
			f := newFixture(t)
			f.write("report", "before trash")
			f.share("report-url", "/report")
			req := trash.PutRequest{Key: key("delete"), OwnerID: owner, Source: "Demo", Path: "/report"}
			f.svc.Fault = func(at trash.Point) error {
				if at == point {
					return interrupted
				}
				return nil
			}
			if _, err := f.svc.Put(f.ctx, req); !errors.Is(err, interrupted) || !errors.Is(err, trash.ErrPending) {
				t.Fatalf("expected pending injected failure, got %v", err)
			}
			f.assertDisabled("report-url", true)
			f.restart()
			if point == trash.AfterPlan {
				if _, err := f.svc.Reconcile(f.ctx, req.Key, owner); !errors.Is(err, trash.ErrNotFound) {
					t.Fatalf("cancellation should leave original in place: %v", err)
				}
				f.assertDisabled("report-url", false)
				assertFile(t, filepath.Join(f.files, "report"), "before trash")
				return
			}
			f.write("report", "external successor")
			entry, err := f.svc.Reconcile(f.ctx, req.Key, owner)
			must(t, err)
			replayed, err := f.svc.Put(f.ctx, req)
			must(t, err)
			if entry.ID != replayed.ID {
				t.Fatalf("operation produced two receipts: %s %s", entry.ID, replayed.ID)
			}
			if _, err := f.svc.Lookup(f.ctx, "20", entry.ID); !errors.Is(err, trash.ErrNotFound) {
				t.Fatalf("cross-account vault lookup: %v", err)
			}
			assertFile(t, filepath.Join(f.vault, entry.ID), "before trash")
			assertFile(t, filepath.Join(f.files, "report"), "external successor")
			f.assertDisabled("report-url", true)
		})
	}
}

func TestRestoreReplaceRejectsStaleDecisionAndRetainsFile(t *testing.T) {
	f := newFixture(t)
	f.write("report.txt", "from trash")
	deleted := f.put("trash", "/report.txt")
	f.write("report.txt", "first collision")
	f.share("collision-url", "/report.txt")

	req := trash.RestoreRequest{Key: key("restore"), OwnerID: owner, TrashID: deleted.ID}
	collision := func() *trash.Conflict {
		t.Helper()
		_, err := f.svc.Restore(f.ctx, req)
		var conflict *trash.Conflict
		if !errors.As(err, &conflict) || conflict.Fingerprint == "" || conflict.Path != "/report.txt" {
			t.Fatalf("expected collision for current destination, got %v", err)
		}
		return conflict
	}
	first := collision()
	must(t, os.Rename(filepath.Join(f.files, "report.txt"), filepath.Join(f.files, "first-edition.txt")))
	f.write("report.txt", "current collision")
	req.Choice, req.Fingerprint = "replace", first.Fingerprint
	next := collision()
	if next.Fingerprint == first.Fingerprint {
		t.Fatal("changed file kept old collision fingerprint")
	}
	assertFile(t, filepath.Join(f.files, "report.txt"), "current collision")

	var renames int
	f.svc.Fault = func(at trash.Point) error {
		if at == trash.AfterRename {
			renames++
			if renames == 2 {
				return interrupted
			}
		}
		return nil
	}
	req.Fingerprint = next.Fingerprint
	if _, err := f.svc.Restore(f.ctx, req); !errors.Is(err, interrupted) {
		t.Fatalf("expected crash after restored file publication, got %v (renames %d)", err, renames)
	}
	f.restart()
	entry, err := f.svc.Restore(f.ctx, req)
	must(t, err)
	if entry.ID != deleted.ID || entry.ReplacedID == "" || entry.ReplacedID == deleted.ID {
		t.Fatalf("restore and retained edition need distinct stable receipts: %+v", entry)
	}
	_, err = f.svc.Lookup(f.ctx, owner, entry.ReplacedID)
	must(t, err)
	assertFile(t, filepath.Join(f.vault, entry.ReplacedID), "current collision")
	assertFile(t, filepath.Join(f.files, "first-edition.txt"), "first collision")
	assertFile(t, filepath.Join(f.files, "report.txt"), "from trash")
	f.assertDisabled("collision-url", true)
}

func TestTrashLateLeafSwapReturnsExternalFileAfterRestart(t *testing.T) {
	f := newFixture(t)
	f.write("note.txt", "approved")
	f.share("old-url", "/note.txt")
	req := trash.PutRequest{Key: key("swap"), OwnerID: owner, Source: "Demo", Path: "/note.txt"}
	f.svc.Fault = func(at trash.Point) error {
		switch at {
		case trash.BeforeRename:
			must(t, os.Rename(filepath.Join(f.files, "note.txt"), filepath.Join(f.files, "approved.txt")))
			f.write("note.txt", "external replacement")
		case trash.AfterRename:
			return interrupted
		}
		return nil
	}
	if _, err := f.svc.Put(f.ctx, req); !errors.Is(err, interrupted) {
		t.Fatalf("expected crash with substituted leaf in vault, got %v", err)
	}
	f.write("note.txt", "later third edition")
	f.restart()
	f.svc.Fault = func(at trash.Point) error {
		if at == trash.AfterRename {
			return interrupted
		}
		return nil
	}
	if _, err := f.svc.Reconcile(f.ctx, req.Key, owner); !errors.Is(err, interrupted) {
		t.Fatalf("expected interruption during recovery publication, got %v", err)
	}
	f.restart()
	_, err := f.svc.Reconcile(f.ctx, req.Key, owner)
	var conflict *trash.Conflict
	if !errors.As(err, &conflict) || conflict.RecoveryPath == "" {
		t.Fatalf("expected a visible recovery path, got %v", err)
	}
	assertFile(t, filepath.Join(f.files, conflict.RecoveryPath), "external replacement")
	assertFile(t, filepath.Join(f.files, "approved.txt"), "approved")
	assertFile(t, filepath.Join(f.files, "note.txt"), "later third edition")
	f.assertDisabled("old-url", true)
	names, err := os.ReadDir(f.vault)
	must(t, err)
	if len(names) != 0 {
		t.Fatalf("recovery left files in vault: %v", names)
	}
}

func TestTrashRequestUsesFrozenLeafAndParent(t *testing.T) {
	f := newFixture(t)
	f.write("folder/note", "first")
	pin, err := trash.Capture(f.svc.Sources["Demo"], "/folder/note")
	must(t, err)
	must(t, os.Rename(filepath.Join(f.files, "folder"), filepath.Join(f.files, "renamed")))
	f.write("folder/note", "second")
	_, err = f.svc.Put(f.ctx, trash.PutRequest{
		Key: key("pinned"), OwnerID: owner, Source: "Demo", Path: "/folder/note",
		Expected: &pin.Object, ExpectedParent: &pin.Parent,
	})
	if !errors.Is(err, trash.ErrConflict) {
		t.Fatalf("changed scope parent or leaf should stop trash: %v", err)
	}
	assertFile(t, filepath.Join(f.files, "folder/note"), "second")
	assertFile(t, filepath.Join(f.files, "renamed/note"), "first")
}

func TestTrashDirectoryACLAndShareScope(t *testing.T) {
	f := newFixture(t)
	f.write("dir/private/note", "child")
	f.share("root-url", "/")
	f.share("dir-url", "/dir")
	f.share("child-url", "/dir/private/note")
	f.share("similar-url", "/directory")
	req := trash.PutRequest{Key: key("directory"), OwnerID: owner, Source: "Demo", Path: "/dir"}
	req.Authorize = func(name string, action policy.Action) error {
		if name == "/dir/private/note" && action&policy.Delete != 0 {
			return policy.ErrDenied
		}
		return nil
	}
	if _, err := f.svc.Put(f.ctx, req); !errors.Is(err, policy.ErrDenied) {
		t.Fatalf("trash ignored descendant delete rights: %v", err)
	}
	f.assertDisabled("child-url", false)
	assertFile(t, filepath.Join(f.files, "dir/private/note"), "child")
	req.Authorize = nil
	entry, err := f.svc.Put(f.ctx, req)
	must(t, err)
	f.assertDisabled("dir-url", true)
	f.assertDisabled("child-url", true)
	f.assertDisabled("root-url", false)
	f.assertDisabled("similar-url", false)
	assertAbsent(t, filepath.Join(f.files, "dir"))
	assertFile(t, filepath.Join(f.vault, entry.ID, "private/note"), "child")
	_, err = f.svc.Restore(f.ctx, trash.RestoreRequest{Key: key("restore"), OwnerID: owner, TrashID: entry.ID})
	must(t, err)
	f.assertDisabled("dir-url", true)
	assertFile(t, filepath.Join(f.files, "dir/private/note"), "child")
}

func TestRestoreRetargetAndKeepBoth(t *testing.T) {
	f := newFixture(t)
	f.write("folder/old.txt", "trashed")
	entry := f.put("original", "/folder/old.txt")
	must(t, os.Remove(filepath.Join(f.files, "folder")))
	req := trash.RestoreRequest{Key: key("restore"), OwnerID: owner, TrashID: entry.ID}
	_, err := f.svc.Restore(f.ctx, req)
	var missing *trash.MissingParent
	if !errors.As(err, &missing) || missing.Path != "/folder/old.txt" {
		t.Fatalf("expected actionable missing parent, got %v", err)
	}
	req.ToPath = "/target.txt"
	f.write(req.ToPath, "new")
	_, err = f.svc.Restore(f.ctx, req)
	var conflict *trash.Conflict
	if !errors.As(err, &conflict) {
		t.Fatalf("expected restore conflict, got %v", err)
	}
	req.Choice, req.Fingerprint = "keepBoth", conflict.Fingerprint
	restored, err := f.svc.Restore(f.ctx, req)
	must(t, err)
	if restored.Path == req.ToPath || filepath.Dir(restored.Path) != "/" {
		t.Fatalf("keep both chose %q", restored.Path)
	}
	assertFile(t, filepath.Join(f.files, req.ToPath), "new")
	assertFile(t, filepath.Join(f.files, restored.Path), "trashed")
	if _, err := f.svc.Lookup(f.ctx, owner, entry.ID); !errors.Is(err, trash.ErrNotFound) {
		t.Fatalf("restored listing should omit %s: %v", entry.ID, err)
	}
}

func TestRestoreKeepsVaultEntryWhenParentRebinds(t *testing.T) {
	f := newFixture(t)
	f.write("folder/old.txt", "trashed")
	entry := f.put("original", "/folder/old.txt")
	req := trash.RestoreRequest{Key: key("restore"), OwnerID: owner, TrashID: entry.ID}
	f.svc.Fault = func(at trash.Point) error {
		if at == trash.BeforeRename {
			must(t, os.Rename(filepath.Join(f.files, "folder"), filepath.Join(f.files, "moved")))
			must(t, os.Mkdir(filepath.Join(f.files, "folder"), 0700))
		}
		return nil
	}
	_, err := f.svc.Restore(f.ctx, req)
	var missing *trash.MissingParent
	if !errors.As(err, &missing) {
		t.Fatalf("expected changed parent to require retarget, got %v", err)
	}
	assertAbsent(t, filepath.Join(f.files, "folder/old.txt"))
	assertAbsent(t, filepath.Join(f.files, "moved/old.txt"))
	assertFile(t, filepath.Join(f.vault, entry.ID), "trashed")
	f.svc.Fault = nil
	req.ToPath = "/retargeted.txt"
	_, err = f.svc.Restore(f.ctx, req)
	must(t, err)
	assertFile(t, filepath.Join(f.files, "retargeted.txt"), "trashed")
}

func TestRestoreResumesAfterRetainingDestination(t *testing.T) {
	f := newFixture(t)
	f.write("note", "trashed")
	deleted := f.put("trash", "/note")
	f.write("note", "retain me")
	req := trash.RestoreRequest{Key: key("restore"), OwnerID: owner, TrashID: deleted.ID}
	_, err := f.svc.Restore(f.ctx, req)
	var conflict *trash.Conflict
	if !errors.As(err, &conflict) {
		t.Fatalf("expected destination collision, got %v", err)
	}
	req.Choice, req.Fingerprint = "replace", conflict.Fingerprint
	f.svc.Fault = func(at trash.Point) error {
		if at == trash.AfterRename {
			return interrupted
		}
		return nil
	}
	if _, err := f.svc.Restore(f.ctx, req); !errors.Is(err, interrupted) {
		t.Fatalf("expected interruption after retention rename, got %v", err)
	}
	assertAbsent(t, filepath.Join(f.files, "note"))
	f.restart()
	entry, err := f.svc.Restore(f.ctx, req)
	must(t, err)
	if entry.ReplacedID == "" {
		t.Fatal("restored receipt lost the retained edition")
	}
	assertFile(t, filepath.Join(f.vault, entry.ReplacedID), "retain me")
	assertFile(t, filepath.Join(f.files, "note"), "trashed")
}

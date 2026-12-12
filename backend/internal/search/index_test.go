package search

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestIndexMatchesAndReconciles(t *testing.T) {
	ctx := t.Context()
	var entries = []Entry{
		{Path: "/Folder/Mixed Case.txt", Device: 7, Inode: 1},
		{Path: "/Folder/a\"b.txt", Device: 7, Inode: 2},
		{Path: "/Folder/你好檔案", Device: 7, Inode: 3},
		{Path: "/Folder2/Mixed Case.txt", Device: 8, Inode: 1},
	}
	var failPass bool
	walk := func(_ context.Context, _ string, emit func(Entry) error) error {
		for _, entry := range entries {
			if err := emit(entry); err != nil {
				return err
			}
		}
		if failPass {
			return errors.New("transient directory error")
		}
		return nil
	}
	idx := openIndexForTest(t, time.Hour, map[string]Walk{"Demo": walk})
	assertMatches := func(dir, terms string, want ...string) {
		t.Helper()
		var paths []string
		if err := idx.Visit(ctx, "Demo", dir, terms, func(batch []Entry) bool {
			for _, e := range batch {
				paths = append(paths, e.Path)
			}
			return true
		}); err != nil || !reflect.DeepEqual(paths, want) {
			t.Fatalf("%s terms %q: paths %q, want %q, error %v", dir, terms, paths, want, err)
		}
	}
	assertMatches("/Folder", "MIXED case", "/Folder/Mixed Case.txt")
	assertMatches("/", "mix ca", "/Folder/Mixed Case.txt", "/Folder2/Mixed Case.txt")
	assertMatches("/", "case mixed")
	assertMatches("/", "mixed", "/Folder/Mixed Case.txt", "/Folder2/Mixed Case.txt")
	assertMatches("/", "a\"b", "/Folder/a\"b.txt")
	assertMatches("/", "a\"b OR mixed")
	assertMatches("/", "你好", "/Folder/你好檔案")
	assertMatches("/", "好檔案", "/Folder/你好檔案")
	assertMatches("/folder", "mixed")
	paths, err := idx.InodeCandidates(ctx, "Demo", 0, 1)
	if err != nil || !reflect.DeepEqual(paths, []string{"/Folder/Mixed Case.txt", "/Folder2/Mixed Case.txt"}) {
		t.Fatalf("device-independent index lookup: %v, %v", paths, err)
	}
	paths, err = idx.InodeCandidates(ctx, "Demo", 8, 1)
	if err != nil || !reflect.DeepEqual(paths, []string{"/Folder2/Mixed Case.txt"}) {
		t.Fatalf("device-specific index lookup: %v, %v", paths, err)
	}

	entries = []Entry{{Path: "/Folder/new name.txt", Device: 7, Inode: 1}}
	failPass = true
	if err := idx.Reconcile(ctx, "Demo"); err == nil {
		t.Fatal("failed scan committed")
	}
	assertMatches("/", "mixed", "/Folder/Mixed Case.txt", "/Folder2/Mixed Case.txt")
	assertMatches("/", "new name")
	failPass = false
	if err := idx.Reconcile(ctx, "Demo"); err != nil {
		t.Fatal(err)
	}
	assertMatches("/", "mixed")
	assertMatches("/", "new name", "/Folder/new name.txt")
	paths, err = idx.InodeCandidates(ctx, "Demo", 0, 1)
	if err != nil || !reflect.DeepEqual(paths, []string{"/Folder/new name.txt"}) {
		t.Fatalf("lookup after rename: %v, %v", paths, err)
	}
}

func TestIndexPeriodicPass(t *testing.T) {
	var updated atomic.Bool
	idx := openIndexForTest(t, 15*time.Millisecond, map[string]Walk{
		"Demo": func(_ context.Context, _ string, emit func(Entry) error) error {
			if updated.Load() {
				return emit(Entry{Path: "/periodic new", Device: 1, Inode: 1})
			}
			return emit(Entry{Path: "/periodic initial", Device: 1, Inode: 1})
		},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	initial, err := idx.InodeCandidates(ctx, "Demo", 1, 1)
	if err != nil || !reflect.DeepEqual(initial, []string{"/periodic initial"}) {
		t.Fatalf("initial scan: %v, %v", initial, err)
	}
	updated.Store(true)
	for ctx.Err() == nil {
		paths, err := idx.InodeCandidates(ctx, "Demo", 1, 1)
		if err != nil {
			t.Fatal(err)
		}
		if reflect.DeepEqual(paths, []string{"/periodic new"}) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("periodic pass did not replace initial name")
}

func TestIndexCancellationAndClose(t *testing.T) {
	started, finished := make(chan struct{}), make(chan struct{})
	idx := openIndexForTest(t, time.Hour, map[string]Walk{
		"Demo": func(ctx context.Context, _ string, _ func(Entry) error) error {
			close(started)
			<-ctx.Done()
			close(finished)
			return ctx.Err()
		},
	})
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := idx.InodeCandidates(ctx, "Demo", 0, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("query waiting for startup: %v", err)
	}
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
	default:
		t.Fatal("Close returned before scanner had exited")
	}
	if err := idx.Reconcile(t.Context(), "Demo"); err == nil {
		t.Fatal("reconciliation after Close succeeded")
	}
}

func openIndexForTest(t *testing.T, period time.Duration, walks map[string]Walk) *Index {
	t.Helper()
	path := filepath.Join(t.TempDir(), "derived", "search.sqlite")
	idx, err := Open(t.Context(), path, walks, period, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := idx.Close(); err != nil {
			t.Error(err)
		}
	})
	return idx
}

func TestIndexScopedMatchDrivesJoin(t *testing.T) {
	ctx := t.Context()
	idx := openIndexForTest(t, time.Hour, map[string]Walk{
		"Demo": func(_ context.Context, _ string, emit func(Entry) error) error {
			return emit(Entry{Path: "/scope/needle.txt", Device: 1, Inode: 1})
		},
	})
	if err := idx.wait(ctx, "Demo"); err != nil {
		t.Fatal(err)
	}
	rows, err := idx.reader.QueryContext(ctx, "EXPLAIN QUERY PLAN "+ftsCandidates+directoryRange+" ORDER BY i.path",
		"Demo", `"needle"`, "/scope/", "/scope0")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	t.Logf("scoped query plan: %s", strings.Join(plan, " → "))
	if len(plan) < 2 || !strings.Contains(plan[0], "SCAN names VIRTUAL TABLE") ||
		!strings.Contains(plan[1], "SEARCH i USING INTEGER PRIMARY KEY") {
		t.Fatalf("FTS must drive scoped rowid lookups, got %v", plan)
	}
}

func TestIndexOnDemandRefreshCoalesces(t *testing.T) {
	var passes atomic.Int32
	stamp := time.Now()
	live := Entry{Path: "/scope", Device: 1, Inode: 1, DirChanged: stamp}
	idx := openIndexForTest(t, time.Hour, map[string]Walk{
		"Demo": func(_ context.Context, directory string, emit func(Entry) error) error {
			if directory == "/" {
				return emit(Entry{Path: "/scope", Device: 1, Inode: 1, DirChanged: stamp.Add(-time.Second)})
			}
			if directory != "/scope" {
				return errors.New("unexpected scan scope")
			}
			passes.Add(1)
			if err := emit(live); err != nil {
				return err
			}
			return emit(Entry{Path: "/scope/needle.txt", Device: 1, Inode: 2})
		},
	})
	var requests sync.WaitGroup
	for range 8 {
		requests.Go(func() {
			if err := idx.RefreshDirectory(t.Context(), "Demo", live); err != nil {
				t.Error(err)
			}
		})
	}
	requests.Wait()
	if count := passes.Load(); count != 1 {
		t.Fatalf("concurrent refreshes scanned %d times, want 1", count)
	}
	paths, err := idx.InodeCandidates(t.Context(), "Demo", 0, 2)
	if err != nil || !reflect.DeepEqual(paths, []string{"/scope/needle.txt"}) {
		t.Fatalf("on-demand committed paths %v, error %v", paths, err)
	}
}

func TestReconcileDirectoryChecksImmediatelyBeforeCommit(t *testing.T) {
	const dir = "/scope"
	const name = "Demo"
	const inode = 2
	const oldPath = "/scope/old.txt"
	const newPath = "/scope/new.txt"
	var gone, walked bool
	idx := openIndexForTest(t, time.Hour, map[string]Walk{
		name: func(_ context.Context, directory string, emit func(Entry) error) error {
			if directory == "/" {
				return emit(Entry{Path: oldPath, Device: 1, Inode: inode})
			}
			walked = true
			if gone {
				return nil
			}
			if err := emit(Entry{Path: dir, Device: 1, Inode: 1}); err != nil {
				return err
			}
			return emit(Entry{Path: newPath, Device: 1, Inode: inode})
		},
	})
	ctx := t.Context()
	if err := idx.wait(ctx, name); err != nil {
		t.Fatal(err)
	}
	assertPath := func(want string) {
		t.Helper()
		got, err := idx.InodeCandidates(ctx, name, 1, inode)
		if err != nil || !reflect.DeepEqual(got, []string{want}) {
			t.Fatalf("committed index paths %v, want %s: %v", got, want, err)
		}
	}
	revoked := errors.New("scan permission revoked")
	check := func(context.Context) error {
		if walked {
			return revoked
		}
		return nil
	}
	if err := idx.ReconcileDirectory(ctx, name, dir, check); !errors.Is(err, revoked) {
		t.Fatalf("check after traversal: %v", err)
	}
	assertPath(oldPath)
	allow := func(context.Context) error { return nil }
	gone = true
	if err := idx.ReconcileDirectory(ctx, name, dir, allow); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("vanished root: %v", err)
	}
	assertPath(oldPath)
	gone = false
	if err := idx.ReconcileDirectory(ctx, name, dir, allow); err != nil {
		t.Fatal(err)
	}
	assertPath(newPath)
}

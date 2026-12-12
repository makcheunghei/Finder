package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"finder.local/backend/internal/transfer"
)

type cleanupTransferObserver func(transfer.Point) error

func (observe cleanupTransferObserver) Reached(point transfer.Point) error { return observe(point) }

func TestP3bRetentionWithLiveRecovery(t *testing.T) {
	root := t.TempDir()
	f := &uploadFixture{t: t, clients: make(map[string]uploadClient)}
	f.config = Config{
		BaseURL: "/", PublicURL: "http://finder.test/", Database: filepath.Join(root, "main.sqlite"),
		BootstrapAdmin: BootstrapAdmin{Username: "admin", PasswordEnv: "CLEANUP_TEST_PASSWORD"},
	}
	for _, name := range []string{"Demo", "Other"} {
		files := filepath.Join(root, name, "files")
		for _, directory := range []string{"move", "archive", "restore-parent", "undo-parent"} {
			if err := os.MkdirAll(filepath.Join(files, directory), 0700); err != nil {
				t.Fatal(err)
			}
		}
		f.config.Sources = append(f.config.Sources, SourceConfig{Name: name, Files: files, Trash: filepath.Join(root, name, "trash")})
	}
	f.open()
	a := f.app
	login := f.request("", "POST", "/api/auth/login?username=admin&session=native", nil, http.StatusOK, "X-Password", "fixture-password")
	f.clients["admin"] = uploadClient{bearer: strings.TrimSpace(login.Body.String())}

	parkHeld := make(chan struct{}, 1)
	archiveHeld := make(chan string, 1)
	pauseArchive := make(chan struct{})
	if err := a.closeJobs(); err != nil {
		t.Fatal(err)
	}
	a.jobEngine = jobs.New(jobs.Config{
		DB: a.db, Database: a.cfg.Database, Now: a.clock, Log: a.log,
		Actor: a.jobActor, Authorize: a.authorizeJobPath, Cancel: a.cancelJobPrivate, Lock: a.lockJobTask,
		Run: func(ctx context.Context, task jobs.Task) (jobs.Result, error) {
			switch {
			case task.Kind == "move" && task.Undo == nil:
				svc := transfer.Service{
					DB: a.db, Sources: a.sources, Trash: a.trashService(),
					Observe: cleanupTransferObserver(func(point transfer.Point) error {
						if point != transfer.BeforeVerify {
							return nil
						}
						parkHeld <- struct{}{}
						<-ctx.Done()
						return jobs.ErrReconcile
					}),
				}
				return svc.Run(ctx, task)
			case task.Kind == "archive" && task.Decision != nil && task.Undo == nil:
				return pauseArchiveReplacement(ctx, a, task, archiveHeld, pauseArchive)
			default:
				return a.executeJob(ctx, task)
			}
		},
	})
	if err := a.startJobs(t.Context()); err != nil {
		t.Fatal(err)
	}

	write := func(src, name, data string) fs.FileInfo {
		t.Helper()
		name = filepath.Join(root, src, "files", name)
		if err := os.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	findID := func(ownerJob string) string {
		t.Helper()
		var id string
		if err := f.app.db.Reader.QueryRowContext(t.Context(),
			`SELECT id FROM finder_trash WHERE job_id=? AND state='trashed'`, ownerJob).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	trashFile := func(src, name string) workspaceJob {
		t.Helper()
		job := f.submit("admin", jobs.Request{Kind: "trash", Items: []jobs.Item{{FromSource: src, FromPath: "/" + name}}})
		return f.done("admin", job.ID, "completed")
	}
	setRetention := func(src string, enabled bool) {
		t.Helper()
		body := fmt.Appendf(nil, `{"name":%q,"days":1,"enabled":%t}`, src, enabled)
		f.request("admin", "PUT", "/api/finder/admin/retention", body, http.StatusOK,
			"X-Password", url.PathEscape("fixture-password"))
	}
	write("Demo", "aged", "expired control on Demo")
	write("Other", "aged", "expired control on Other")
	write("Demo", "aged-after-restart", "expired on next startup")
	demoControl := findID(trashFile("Demo", "aged").ID)
	otherControl := findID(trashFile("Other", "aged").ID)
	restartControl := findID(trashFile("Demo", "aged-after-restart").ID)

	restoreInfo := write("Demo", "restore-parent/note", "pending restore original")
	undoInfo := write("Demo", "undo-parent/note", "pending undo original")
	restoreID := findID(trashFile("Demo", "restore-parent/note").ID)
	undoTrashJob := trashFile("Demo", "undo-parent/note")
	undoID := findID(undoTrashJob.ID)
	for _, parent := range []string{"restore-parent", "undo-parent"} {
		if err := os.Remove(filepath.Join(root, "Demo", "files", parent)); err != nil {
			t.Fatal(err)
		}
	}
	restore := f.submit("admin", jobs.Request{Kind: "restore", Items: []jobs.Item{{Options: jobs.Options{TrashID: restoreID}}}})
	undo := f.undo("admin", undoTrashJob.ID)
	for _, job := range []workspaceJob{restore, undo} {
		if blocked := f.done("admin", job.ID, "failed"); !slices.Contains(blocked.Actions, "retarget") {
			t.Fatalf("job lacks pending recovery action: %+v", blocked)
		}
	}

	parkInfo := write("Demo", "move/source", "source held in park")
	displacedMove := write("Other", "move/target", "previous transfer destination")
	move := f.submit("admin", jobs.Request{Kind: "move", Items: []jobs.Item{{
		FromSource: "Demo", FromPath: "/move/source", ToSource: "Other", ToPath: "/move/target",
	}}})
	conflict := f.conflict("admin", move.ID, "")
	f.resolve("admin", move.ID, conflict.Token, "replace", http.StatusOK)
	select {
	case <-parkHeld:
	case <-time.After(5 * time.Second):
		t.Fatal("transfer did not park the source before verification")
	}
	moveTrashID := findID(move.ID)
	parkDir := filepath.Join(root, "Demo", "park")
	parkNames, err := os.ReadDir(parkDir)
	if err != nil || len(parkNames) != 1 {
		t.Fatalf("expected one real park entry: %v, %v", parkNames, err)
	}
	parkPath := filepath.Join(parkDir, parkNames[0].Name())
	assertCleanupFile(t, parkPath, "source held in park", parkInfo)

	write("Other", "archive/input", "new archive input")
	displacedArchive := write("Other", "archive/output.zip", "previous archive destination")
	pack := f.submit("admin", jobs.Request{Kind: "archive", Items: []jobs.Item{{
		FromSource: "Other", FromPath: "/archive/input", ToSource: "Other", ToPath: "/archive/output.zip",
		Options: jobs.Options{ArchiveFormat: "zip", Paths: []string{"/archive/input"}},
	}}})
	conflict = f.conflict("admin", pack.ID, "")
	f.resolve("admin", pack.ID, conflict.Token, "replace", http.StatusOK)
	var archiveTrashID string
	select {
	case archiveTrashID = <-archiveHeld:
	case <-time.After(5 * time.Second):
		t.Fatal("archive did not vault the displaced file before publication")
	}
	archivePath := filepath.Join(root, "Other", "files", "archive", "output.zip")
	assertCleanupAbsent(t, archivePath)

	aged := time.Now().AddDate(0, 0, -3).UnixNano()
	f.sql(`UPDATE finder_trash SET deleted_ns=? WHERE id IN (?,?,?,?,?,?)`,
		aged, demoControl, otherControl, restoreID, undoID, moveTrashID, archiveTrashID)
	setRetention("Demo", true)
	setRetention("Other", true)
	waitCleanupPurged(t, f, "Demo", demoControl)
	waitCleanupPurged(t, f, "Other", otherControl)

	demoVault, otherVault := filepath.Join(root, "Demo", "trash"), filepath.Join(root, "Other", "trash")
	assertCleanupVault(t, f, "Demo", restoreID, "pending restore original", restoreInfo)
	assertCleanupVault(t, f, "Demo", undoID, "pending undo original", undoInfo)
	assertCleanupVault(t, f, "Other", moveTrashID, "previous transfer destination", displacedMove)
	assertCleanupVault(t, f, "Other", archiveTrashID, "previous archive destination", displacedArchive)
	assertCleanupFile(t, parkPath, "source held in park", parkInfo)
	assertCleanupAbsent(t, archivePath)

	// A manual purge must share the same protection and must leave Undo available.
	manual := f.submit("admin", jobs.Request{Kind: "purge", Confirmed: true,
		Items: []jobs.Item{{Options: jobs.Options{TrashID: restoreID}}}})
	if blocked := f.done("admin", manual.ID, "failed"); blocked.Code == nil || *blocked.Code != http.StatusConflict {
		t.Fatalf("confirmed purge did not report protection: %+v", blocked)
	}
	assertCleanupVault(t, f, "Demo", restoreID, "pending restore original", restoreInfo)

	f.request("admin", "POST", uploadJobsRoute+"/"+pack.ID+"/pause", nil, http.StatusOK)
	close(pauseArchive)
	f.done("admin", pack.ID, "paused")
	if err := f.app.Close(); err != nil {
		t.Fatal(err)
	}
	stoppedDB, err := store.Open(t.Context(), f.config.Database)
	if err != nil {
		t.Fatal(err)
	}
	_, ageErr := stoppedDB.Writer.ExecContext(t.Context(), `UPDATE finder_trash SET deleted_ns=? WHERE id=?`,
		aged, restartControl)
	if err := errors.Join(ageErr, stoppedDB.Close()); err != nil {
		t.Fatal(err)
	}
	f.open()
	waitCleanupPurged(t, f, "Demo", restartControl)
	f.done("admin", move.ID, "completed")
	assertCleanupAbsent(t, parkPath)
	assertCleanupFile(t, filepath.Join(root, "Other", "files", "move", "target"), "source held in park", nil)
	for _, pending := range []struct {
		job      workspaceJob
		name     string
		content  string
		original fs.FileInfo
		trashID  string
	}{
		{restore, "/retargeted-restore", "pending restore original", restoreInfo, restoreID},
		{undo, "/retargeted-undo", "pending undo original", undoInfo, undoID},
	} {
		assertCleanupVault(t, f, "Demo", pending.trashID, pending.content, pending.original)
		body := fmt.Appendf(nil, `{"ordinal":0,"destination":%q}`, pending.name)
		f.request("admin", "POST", uploadJobsRoute+"/"+pending.job.ID+"/retarget", body, http.StatusOK)
		f.done("admin", pending.job.ID, "completed")
		assertCleanupFile(t, filepath.Join(root, "Demo", "files", pending.name[1:]), pending.content, pending.original)
		assertCleanupAbsent(t, filepath.Join(demoVault, pending.trashID))
	}
	assertCleanupVault(t, f, "Other", archiveTrashID, "previous archive destination", displacedArchive)
	assertCleanupAbsent(t, archivePath)
	setRetention("Other", false)
	write("Other", "empty-eligible", "manual empty control")
	emptyID := findID(trashFile("Other", "empty-eligible").ID)
	empty := f.submit("admin", jobs.Request{Kind: "empty", Source: "Other", Confirmed: true})
	f.done("admin", empty.ID, "failed")
	assertCleanupAbsent(t, filepath.Join(otherVault, emptyID))
	assertCleanupVault(t, f, "Other", archiveTrashID, "previous archive destination", displacedArchive)

	f.request("admin", "POST", uploadJobsRoute+"/"+pack.ID+"/resume", nil, http.StatusOK)
	f.done("admin", pack.ID, "completed")
	var undoRefs int
	if err := f.app.db.Reader.QueryRowContext(t.Context(),
		`SELECT count(*) FROM finder_trash_undo_refs WHERE job_id=? AND trash_id=?`, pack.ID, archiveTrashID).Scan(&undoRefs); err != nil || undoRefs != 1 {
		t.Fatalf("archive Undo did not reserve the displaced destination: %d, %v", undoRefs, err)
	}
	f.done("admin", f.undo("admin", pack.ID).ID, "completed")
	assertCleanupFile(t, archivePath, "previous archive destination", displacedArchive)
	assertCleanupAbsent(t, filepath.Join(otherVault, archiveTrashID))
	assertCleanupAbsent(t, filepath.Join(demoVault, demoControl))
	assertCleanupAbsent(t, filepath.Join(otherVault, otherControl))
	var pendingCleanup int
	if err := f.app.db.Reader.QueryRowContext(t.Context(), `SELECT count(*) FROM finder_trash_cleanup WHERE state<>'done'`).Scan(&pendingCleanup); err != nil || pendingCleanup != 0 {
		t.Fatalf("cleanup journal did not reconcile: %d, %v", pendingCleanup, err)
	}
}

// Park the real archive delegate between its existing stage/replace operations
// and publication. The HTTP job engine owns the decision, pause, and restart.
func pauseArchiveReplacement(ctx context.Context, a *App, task jobs.Task, held chan<- string,
	release <-chan struct{},
) (jobs.Result, error) {
	o := archiveJob{
		app: a, task: task, from: a.sources[task.Item.FromSource], to: a.sources[task.Item.ToSource],
		name: mutationStageName(task),
	}
	var err error
	o.receipt, err = loadMutationReceipt(ctx, a.db.Reader, task)
	if err != nil {
		return jobs.Result{}, err
	}
	o.data, err = readArchiveStage(ctx, a.db.Reader, task.JobID, task.Ordinal)
	if err != nil {
		return jobs.Result{}, err
	}
	o.stage, err = o.to.OpenWriteDir(source.StageArea, ".")
	if err != nil {
		return jobs.Result{}, err
	}
	defer o.stage.Close()
	if len(o.data.Members) == 0 {
		return jobs.Result{}, errors.New("archive conflict did not leave its stage")
	}
	result, err := o.choose(ctx)
	if err != nil || result.Conflict != nil || result.State != "" {
		return result, err
	}
	if err := o.preflight(ctx); err != nil {
		return jobs.Result{}, err
	}
	receipt, err := a.trashMutationTarget(ctx, task, o.to, o.receipt)
	if err != nil {
		return jobs.Result{}, err
	}
	held <- receipt.TrashID
	select {
	case <-release:
		return jobs.Result{}, task.Checkpoint(ctx, jobs.Progress{})
	case <-ctx.Done():
		return jobs.Result{}, jobs.ErrReconcile
	}
}

func waitCleanupPurged(t *testing.T, f *uploadFixture, src, id string) {
	t.Helper()
	deadline := time.Now().Add(2*retentionInterval + time.Second)
	for {
		var done bool
		err := f.app.db.Reader.QueryRowContext(t.Context(), `SELECT EXISTS (
SELECT 1 FROM finder_trash t JOIN finder_trash_cleanup c ON c.trash_id=t.id
WHERE t.id=? AND t.source_name=? AND t.state='purged' AND t.vault_path IS NULL
  AND c.mode='retention' AND c.state='done')`, id, src).Scan(&done)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no real retention removal for %s %s", src, id)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func assertCleanupVault(t *testing.T, f *uploadFixture, src, id, contents string, original fs.FileInfo) {
	t.Helper()
	var state, slot string
	if err := f.app.db.Reader.QueryRowContext(t.Context(), `SELECT state,vault_path FROM finder_trash WHERE id=? AND source_name=?`,
		id, src).Scan(&state, &slot); err != nil || state != "trashed" || slot != id {
		t.Fatalf("protected vault row %s = (%q, %q), %v", id, state, slot, err)
	}
	assertCleanupFile(t, filepath.Join(f.app.sources[src].TrashPath, id), contents, original)
}

func assertCleanupFile(t *testing.T, name, contents string, original fs.FileInfo) {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil || string(data) != contents {
		t.Fatalf("%s: got %q, want %q, %v", name, data, contents, err)
	}
	info, err := os.Stat(name)
	if err != nil || original != nil && !os.SameFile(original, info) {
		t.Fatalf("%s: original inode was replaced: %v", name, err)
	}
}

func assertCleanupAbsent(t *testing.T, name string) {
	t.Helper()
	if _, err := os.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s: expected absence, got %v", name, err)
	}
}

func TestP3bRetentionUsesExplicitSweepClock(t *testing.T) {
	f := newUploadFixture(t)
	item, _ := vaultP3bFile(t, f, "clock.txt", "retention boundary")
	f.sql(`INSERT INTO retention(source,enabled,days) VALUES ('Demo',1,1)`)
	var deletedNS int64
	if err := f.app.db.Reader.QueryRowContext(t.Context(), `SELECT deleted_ns FROM finder_trash WHERE id=?`, item).Scan(&deletedNS); err != nil {
		t.Fatal(err)
	}
	expires := time.Unix(0, deletedNS).Add(24 * time.Hour)
	if err := f.app.sweepRetention(t.Context(), expires.Add(-time.Nanosecond)); err != nil {
		t.Fatal(err)
	}
	assertCleanupVault(t, f, "Demo", item, "retention boundary", nil)
	if err := f.app.sweepRetention(t.Context(), expires); err != nil {
		t.Fatal(err)
	}
	waitCleanupPurged(t, f, "Demo", item)
	assertCleanupAbsent(t, filepath.Join(f.app.sources["Demo"].TrashPath, item))
}

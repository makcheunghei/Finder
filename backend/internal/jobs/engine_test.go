package jobs_test

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/store"
)

func testEngine(t *testing.T, db *store.DB, file string, run jobs.Delegate) *jobs.Engine {
	t.Helper()
	return jobs.New(jobs.Config{
		DB: db, Database: file, Now: time.Now, Log: log.New(io.Discard, "", 0), Run: run,
		Actor: func(_ context.Context, owner string) (policy.Principal, error) {
			return policy.Principal{UserID: owner}, nil
		},
	})
}

func queueJob(t *testing.T, db *store.DB, items ...jobs.Item) string {
	t.Helper()
	ctx := t.Context()
	id := jobs.NewID()
	err := store.Write(ctx, db.Writer, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO users(id,username,password_hash) VALUES ('1','fixture','fixture')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO finder_jobs(id,user_id,kind,state,source_name,path,count,created,updated)
			VALUES (?,'1','copy','queued','Demo','/note',?,1,1)`, id, len(items)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO finder_job_execution(job_id,request_hash) VALUES (?,zeroblob(32))`, id); err != nil {
			return err
		}
		for i, item := range items {
			if err := jobs.InsertItem(ctx, tx, id, int64(i), item, nil); err != nil {
				return err
			}
		}
		return jobs.SetState(ctx, tx, id, "queued", time.Now())
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func waitState(t *testing.T, db *store.DB, id, want string) {
	t.Helper()
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); time.Sleep(10 * time.Millisecond) {
		var state string
		err := db.Reader.QueryRowContext(t.Context(), `SELECT state FROM finder_jobs WHERE id=?`, id).Scan(&state)
		if err != nil {
			t.Fatal(err)
		}
		if state == want {
			return
		}
	}
	t.Fatalf("job did not reach %q", want)
}

func TestCancellationReconcilesInterruptedPublication(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "finder.sqlite")
	db, err := store.Open(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	item := jobs.Item{FromSource: "Demo", FromPath: "/one", ToSource: "Archive", ToPath: "/one"}
	nextItem := jobs.Item{FromSource: "Demo", FromPath: "/two", ToSource: "Archive", ToPath: "/two"}
	id := queueJob(t, db, item, nextItem)

	atCommit := make(chan struct{})
	engine := testEngine(t, db, file, func(ctx context.Context, task jobs.Task) (jobs.Result, error) {
		close(atCommit)
		<-ctx.Done()
		return jobs.Result{}, ctx.Err()
	})
	if err := engine.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	select {
	case <-atCommit:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not enter the delegate")
	}
	if err := store.Write(ctx, db.Writer, func(tx *sql.Tx) error {
		return jobs.SetState(ctx, tx, id, "cancelling", time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}

	var replay atomic.Int64
	restarted := testEngine(t, db, file, func(_ context.Context, task jobs.Task) (jobs.Result, error) {
		if !task.Recovering || !task.Canceling || task.Ordinal != 0 {
			return jobs.Result{}, errors.New("worker replayed the wrong item or lost the control state")
		}
		if replay.Add(1) == 1 {
			return jobs.Result{}, jobs.ErrReconcile
		}
		return jobs.Result{Published: true, Copied: 42, Undo: &jobs.UndoStep{Kind: "copy", Item: item}}, nil
	})
	if err := restarted.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	waitState(t, db, id, "cancelled")
	var completed, published, undone, cancelled int
	err = db.Reader.QueryRowContext(ctx, `SELECT completed,
		(SELECT count(*) FROM finder_job_work WHERE job_id=j.id AND published=1),
		(SELECT count(*) FROM finder_job_undo_steps WHERE job_id=j.id),
		(SELECT count(*) FROM finder_job_items WHERE job_id=j.id AND state='cancelled')
		FROM finder_jobs j WHERE id=?`, id).Scan(&completed, &published, &undone, &cancelled)
	if err != nil {
		t.Fatal(err)
	}
	if completed != 1 || published != 1 || undone != 1 || cancelled != 1 || replay.Load() != 2 {
		t.Fatalf("outcome after cancel: completed=%d published=%d undo=%d cancelled=%d replay=%d",
			completed, published, undone, cancelled, replay.Load())
	}
}

func TestApplyAllBindsFreshFingerprintWithinClass(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "finder.sqlite")
	db, err := store.Open(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	items := []jobs.Item{
		{FromSource: "Demo", FromPath: "/a", ToSource: "Archive", ToPath: "/a"},
		{FromSource: "Demo", FromPath: "/b", ToSource: "Archive", ToPath: "/b"},
		{FromSource: "Demo", FromPath: "/c", ToSource: "Other", ToPath: "/c"},
	}
	id := queueJob(t, db, items...)
	engine := testEngine(t, db, file, func(_ context.Context, task jobs.Task) (jobs.Result, error) {
		fingerprint := task.Item.ToPath + ":revision"
		if task.Decision == nil {
			return jobs.Result{Conflict: &jobs.Conflict{
				Source: task.Item.ToSource, Path: task.Item.ToPath, TargetKind: "file",
				Choices: []string{"replace", "skip"}, Fingerprint: fingerprint, Class: "file",
			}}, nil
		}
		if task.Decision.Fingerprint != fingerprint || task.Decision.Choice != "replace" {
			return jobs.Result{}, errors.New("apply-all reused the wrong collision")
		}
		return jobs.Result{Published: true}, nil
	})
	if err := engine.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	waitState(t, db, id, "failed")
	var token string
	err = db.Reader.QueryRowContext(ctx, `SELECT token FROM finder_job_work WHERE job_id=? AND ordinal=0`, id).Scan(&token)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Write(ctx, db.Writer, func(tx *sql.Tx) error {
		if err := jobs.ResolveConflict(ctx, tx, id, "copy", jobs.Action{Token: token, Choice: "replace", ApplyAll: true}); err != nil {
			return err
		}
		return jobs.SetState(ctx, tx, id, "queued", time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	engine.Wake()
	waitState(t, db, id, "failed")
	var completed, ordinal int
	err = db.Reader.QueryRowContext(ctx, `SELECT completed,json_extract(details,'$.conflict.ordinal') FROM finder_jobs WHERE id=?`, id).
		Scan(&completed, &ordinal)
	if err != nil || completed != 2 || ordinal != 2 {
		t.Fatalf("second destination scope inherited the decision: completed=%d conflict=%d err=%v", completed, ordinal, err)
	}
	if err := store.Write(ctx, db.Writer, func(tx *sql.Tx) error {
		return jobs.ResolveConflict(ctx, tx, id, "copy", jobs.Action{Token: token, Choice: "replace"})
	}); !errors.Is(err, jobs.ErrConflictToken) {
		t.Fatalf("original token remained usable: %v", err)
	}
}

func TestNestedApplyAllRequestsNewDecisionForChangedChild(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "finder.sqlite")
	db, err := store.Open(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := queueJob(t, db, jobs.Item{FromSource: "Demo", FromPath: "/tree", ToSource: "Archive", ToPath: "/tree"})
	collision := func(name, revision string) (jobs.Result, error) {
		return jobs.Result{Conflict: &jobs.Conflict{
			Source: "Archive", Path: name, TargetKind: "file", Choices: []string{"replace", "skip"},
			Fingerprint: name + ":" + revision, Class: "file/file",
		}}, nil
	}
	var calls atomic.Int64
	engine := testEngine(t, db, file, func(_ context.Context, task jobs.Task) (jobs.Result, error) {
		d := task.Decision
		switch calls.Add(1) {
		case 1:
			return collision("/tree/02.txt", "original")
		case 2:
			if d != nil && d.Source == "Archive" && d.Path == "/tree/02.txt" && d.Fingerprint == "/tree/02.txt:original" {
				return collision("/tree/03.txt", "observed")
			}
		case 3:
			if d != nil && d.Choice == "replace" && d.Source == "Archive" && d.Path == "/tree/03.txt" && d.Fingerprint == "/tree/03.txt:observed" {
				return collision("/tree/03.txt", "external replacement")
			}
		}
		return jobs.Result{}, errors.New("worker used the wrong nested replacement decision")
	})
	if err := engine.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	waitState(t, db, id, "failed")
	var token string
	if err := db.Reader.QueryRowContext(ctx, `SELECT token FROM finder_job_work WHERE job_id=?`, id).Scan(&token); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(ctx, db.Writer, func(tx *sql.Tx) error {
		if err := jobs.ResolveConflict(ctx, tx, id, "copy", jobs.Action{Token: token, Choice: "replace", ApplyAll: true}); err != nil {
			return err
		}
		return jobs.SetState(ctx, tx, id, "queued", time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	engine.Wake()
	waitState(t, db, id, "failed")
	var newToken, fingerprint string
	err = db.Reader.QueryRowContext(ctx, `SELECT token,json_extract(conflict,'$.fingerprint') FROM finder_job_work WHERE job_id=?`, id).
		Scan(&newToken, &fingerprint)
	if err != nil || newToken == token || fingerprint != "/tree/03.txt:external replacement" || calls.Load() != 3 {
		t.Fatalf("expected a fresh prompt after detecting an external replacement: token=%q fingerprint=%q calls=%d err=%v",
			newToken, fingerprint, calls.Load(), err)
	}
}

func TestPauseAfterPartialPublicationKeepsItemResumable(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "finder.sqlite")
	db, err := store.Open(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	item := jobs.Item{FromSource: "Demo", FromPath: "/tree", ToSource: "Archive", ToPath: "/tree"}
	id := queueJob(t, db, item)
	partial := make(chan struct{})
	paused := make(chan struct{})
	engine := testEngine(t, db, file, func(ctx context.Context, task jobs.Task) (jobs.Result, error) {
		result := jobs.Result{Published: true, Undo: &jobs.UndoStep{Kind: "copy", Item: item}, Copied: 42}
		if task.Recovering {
			result.Copied = 84
			result.State = "merged"
			return result, nil
		}
		close(partial)
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-paused:
			return result, task.Checkpoint(ctx, jobs.Progress{})
		}
	})
	if err := engine.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	select {
	case <-partial:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start the ordinal")
	}
	set := func(state string) {
		t.Helper()
		if err := store.Write(ctx, db.Writer, func(tx *sql.Tx) error {
			return jobs.SetState(ctx, tx, id, state, time.Now())
		}); err != nil {
			t.Fatal(err)
		}
	}
	set("pausing")
	close(paused)
	waitState(t, db, id, "paused")
	var state string
	var published bool
	err = db.Reader.QueryRowContext(ctx, `SELECT i.state,w.published FROM finder_job_items i
		JOIN finder_job_work w USING(job_id,ordinal) WHERE i.job_id=?`, id).Scan(&state, &published)
	if err != nil || state != "suspended" || !published {
		t.Fatalf("partially published ordinal after pause: state=%s published=%t err=%v", state, published, err)
	}
	set("queued")
	engine.Wake()
	waitState(t, db, id, "completed")
}

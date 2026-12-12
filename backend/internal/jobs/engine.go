package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/store"
	"golang.org/x/sys/unix"
)

const workers = 4

type Config struct {
	DB        *store.DB
	Database  string
	Now       func() time.Time
	Log       *log.Logger
	Run       Delegate
	Actor     func(context.Context, string) (policy.Principal, error)
	Authorize func(context.Context, string, string, string, policy.Action) error
	Cancel    func(context.Context, string, string) error
	Lock      func(context.Context, Task) (func(), error)
}

type Engine struct {
	cfg    Config
	wake   chan struct{}
	cancel context.CancelFunc
	lock   *os.File
	done   sync.WaitGroup
	paths  pathLocks
	inputs pathLocks
}

func New(cfg Config) *Engine {
	return &Engine{cfg: cfg, wake: make(chan struct{}, workers)}
}

func (e *Engine) Start(ctx context.Context) error {
	if e.lock != nil {
		return errors.New("jobs already started")
	}
	database, err := filepath.EvalSymlinks(e.cfg.Database)
	if err != nil {
		return err
	}
	fd, err := unix.Open(database+".jobs.lock", unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	lock := os.NewFile(uintptr(fd), database+".jobs.lock")
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lock.Close()
		return fmt.Errorf("acquire job worker lock: %w", err)
	}
	if err := store.Write(ctx, e.cfg.DB.Writer, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE finder_job_execution SET claimed=0,reconcile_at=0
			WHERE claimed<>0 OR reconcile_at<>0`); err != nil {
			return err
		}
		// Reconcile in-flight publication before exposing the interrupted
		// batch as paused. Fresh queued jobs remain runnable.
		_, err := tx.ExecContext(ctx, `UPDATE finder_jobs SET state='pausing',actions='["cancel"]',rate=0
			WHERE state='running' AND id IN (SELECT job_id FROM finder_job_execution)`)
		return err
	}); err != nil {
		_ = lock.Close()
		return err
	}
	e.lock = lock
	life, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	for range workers {
		e.done.Go(func() { e.worker(life) })
	}
	e.Wake()
	return nil
}

func (e *Engine) Close() error {
	if e.lock == nil {
		return nil
	}
	e.cancel()
	e.done.Wait()
	err := e.lock.Close()
	e.lock = nil
	return err
}

func (e *Engine) Wake() {
	for range workers {
		select {
		case e.wake <- struct{}{}:
		default:
			return
		}
	}
}

func (e *Engine) worker(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.wake:
		case <-tick.C:
		}
		for ctx.Err() == nil {
			work, err := e.claim(ctx)
			if err != nil {
				e.cfg.Log.Printf("claim job: %v", err)
				break
			}
			if work == nil {
				break
			}
			e.execute(ctx, work)
		}
	}
}

type claim struct {
	owner   string
	state   string
	jobKind string
	undoFor string
	item    bool
	task    Task
}

const runnable = `e.reconcile_at<=? AND (j.state IN ('queued','running','pausing','cancelling') OR
	(j.state = 'waitingJob' AND EXISTS (
		SELECT 1 FROM finder_jobs p WHERE p.id = e.undo_for
		AND p.state IN ('completed','failed','cancelled') AND NOT EXISTS (
			SELECT 1 FROM finder_job_work w WHERE w.job_id=p.id AND w.token IS NOT NULL))))`

func (e *Engine) claim(ctx context.Context) (*claim, error) {
	var available bool
	if err := e.cfg.DB.Reader.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM finder_jobs j JOIN finder_job_execution e ON e.job_id=j.id WHERE e.claimed=0 AND `+runnable+`)`, time.Now().UnixMilli()).Scan(&available); err != nil || !available {
		return nil, err
	}
	var entry *claim
	err := store.Write(ctx, e.cfg.DB.Writer, func(tx *sql.Tx) error {
		var c claim
		err := tx.QueryRowContext(ctx, `SELECT j.id,j.user_id,j.kind,j.state,e.auto_name,COALESCE(e.undo_for,'')
			FROM finder_jobs j JOIN finder_job_execution e ON e.job_id=j.id
			WHERE e.claimed=0 AND `+runnable+` ORDER BY j.created,j.id LIMIT 1`, time.Now().UnixMilli()).
			Scan(&c.task.JobID, &c.owner, &c.jobKind, &c.state, &c.task.AutoName, &c.undoFor)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if c.state == "waitingJob" {
			count, err := materializeUndo(ctx, tx, c.task.JobID, c.undoFor)
			if err != nil {
				return err
			}
			if count == 0 {
				_, err := tx.ExecContext(ctx, `UPDATE finder_jobs SET state='failed',reason='no committed items to undo',
					actions='["dismiss"]',updated=? WHERE id=?`, e.cfg.Now().Unix(), c.task.JobID)
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE finder_jobs SET count=? WHERE id=?`, count, c.task.JobID); err != nil {
				return err
			}
			c.state = "queued"
		}
		if err := c.next(ctx, tx); err != nil {
			return err
		}
		if c.item && c.state != "pausing" && c.state != "cancelling" {
			if err := SetState(ctx, tx, c.task.JobID, "running", e.cfg.Now()); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE finder_job_execution SET claimed=1 WHERE job_id=?`, c.task.JobID); err != nil {
			return err
		}
		entry = &c
		return nil
	})
	return entry, err
}

func (c *claim) next(ctx context.Context, tx *sql.Tx) error {
	c.task.Kind = c.jobKind
	c.task.Canceling = c.state == "cancelling"
	query := `SELECT i.ordinal,i.from_source,i.from_path,i.to_source,i.to_path,i.target,
		w.attempts,COALESCE(w.decision,''),COALESCE(w.undo_step,'')
		FROM finder_job_items i JOIN finder_job_work w USING(job_id,ordinal)
		WHERE i.job_id=?`
	switch {
	case c.task.Canceling:
		query += ` AND (i.state IN ('running','suspended','conflict') OR (i.state='queued' AND w.attempts>0))`
	case c.state == "pausing":
		query += ` AND i.state='running'`
	default:
		query += ` AND i.state IN ('running','suspended','queued')`
	}
	var raw, decision, undo string
	var attempts int
	item := &c.task.Item
	err := tx.QueryRowContext(ctx, query+` ORDER BY (i.state='running') DESC,i.ordinal LIMIT 1`, c.task.JobID).
		Scan(&c.task.Ordinal, &item.FromSource, &item.FromPath, &item.ToSource, &item.ToPath, &raw, &attempts, &decision, &undo)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(raw), &item.Options); err != nil {
		return err
	}
	if decision != "" {
		if err := json.Unmarshal([]byte(decision), &c.task.Decision); err != nil {
			return err
		}
	}
	if undo != "" {
		if err := json.Unmarshal([]byte(undo), &c.task.Undo); err != nil {
			return err
		}
		c.task.Kind = c.task.Undo.Kind
	}
	c.task.Recovering = attempts != 0
	if _, err := tx.ExecContext(ctx, `UPDATE finder_job_items SET state='running' WHERE job_id=? AND ordinal=?`, c.task.JobID, c.task.Ordinal); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE finder_job_work SET attempts=attempts+1 WHERE job_id=? AND ordinal=?`, c.task.JobID, c.task.Ordinal); err != nil {
		return err
	}
	c.item = true
	return nil
}

func materializeUndo(ctx context.Context, tx *sql.Tx, id, original string) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT u.step FROM finder_job_undo_steps u JOIN finder_jobs j ON j.id=u.job_id
		WHERE u.job_id=? ORDER BY CASE WHEN j.kind='trash' THEN u.ordinal ELSE -u.ordinal END`, original)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var steps []UndoStep
	for rows.Next() {
		var raw string
		var step UndoStep
		if err := rows.Scan(&raw); err != nil {
			return 0, err
		}
		if err := json.Unmarshal([]byte(raw), &step); err != nil {
			return 0, err
		}
		steps = append(steps, step)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for i, step := range steps {
		if err := InsertItem(ctx, tx, id, int64(i), step.Item, &step); err != nil {
			return 0, err
		}
	}
	return len(steps), nil
}

func InsertItem(ctx context.Context, tx *sql.Tx, id string, ordinal int64, item Item, undo *UndoStep) error {
	raw, err := json.Marshal(item.Options)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO finder_job_items(job_id,ordinal,state,from_source,from_path,to_source,to_path,target)
		VALUES (?,?,'queued',?,?,?,?,?)`, id, ordinal, item.FromSource, item.FromPath, item.ToSource, item.ToPath, string(raw)); err != nil {
		return err
	}
	var step any
	if undo != nil {
		body, err := json.Marshal(undo)
		if err != nil {
			return err
		}
		step = string(body)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO finder_job_work(job_id,ordinal,undo_step) VALUES (?,?,?)`, id, ordinal, step)
	return err
}

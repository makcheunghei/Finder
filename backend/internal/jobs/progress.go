package jobs

import (
	"context"
	"database/sql"
	"errors"
	"path"
	"sync"
	"time"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/store"
)

func (e *Engine) execute(ctx context.Context, c *claim) {
	var result Result
	var runErr error
	if c.item {
		if e.cfg.Lock != nil {
			var release func()
			release, runErr = e.cfg.Lock(ctx, c.task)
			if runErr == nil {
				defer release()
			}
		}
		if runErr == nil {
			var state string
			runErr = e.cfg.DB.Reader.QueryRowContext(ctx, `SELECT state FROM finder_jobs WHERE id=?`, c.task.JobID).Scan(&state)
			c.task.Canceling = state == "cancelling"
		}
		if runErr == nil {
			c.task.Actor, runErr = e.cfg.Actor(ctx, c.owner)
		}
		if runErr == nil {
			c.task.Checkpoint = e.checkpoint(c)
			c.task.Authorize = func(ctx context.Context, name, path string, action policy.Action) error {
				return e.cfg.Authorize(ctx, c.owner, name, path, action)
			}
			result, runErr = e.cfg.Run(ctx, c.task)
		}
	} else if c.state == "cancelling" && e.cfg.Cancel != nil {
		// Job-wide private cleanup runs only after every started item has
		// reconciled its delegate journal.
		runErr = e.cfg.Cancel(ctx, c.task.JobID, c.jobKind)
	}
	for ctx.Err() == nil {
		err := e.finish(ctx, c, result, runErr)
		if err == nil || ctx.Err() != nil {
			return
		}
		// Keep the claim and locks until we can persist the result. A
		// process restart will instead replay the delegate's journal.
		e.cfg.Log.Printf("persist outcome for job %s: %v", c.task.JobID, err)
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (e *Engine) checkpoint(c *claim) func(context.Context, Progress) error {
	var mu sync.Mutex
	var last time.Time
	var lastCopied int64
	return func(ctx context.Context, p Progress) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		var state string
		if err := e.cfg.DB.Reader.QueryRowContext(ctx, `SELECT state FROM finder_jobs WHERE id=?`, c.task.JobID).Scan(&state); err != nil {
			return err
		}
		switch state {
		case "pausing", "paused":
			return ErrPaused
		case "cancelling", "cancelled":
			return ErrCanceled
		}
		now := time.Now()
		if p == (Progress{}) || p.Copied < 0 || p.Total < 0 || (!last.IsZero() && now.Sub(last) < 100*time.Millisecond) {
			return nil
		}
		rate := float64(0)
		if !last.IsZero() && p.Copied >= lastCopied {
			rate = float64(p.Copied-lastCopied) / now.Sub(last).Seconds()
		}
		last, lastCopied = now, p.Copied
		return store.Write(ctx, e.cfg.DB.Writer, func(tx *sql.Tx) error {
			if err := tx.QueryRowContext(ctx, `SELECT state FROM finder_jobs WHERE id=?`, c.task.JobID).Scan(&state); err != nil {
				return err
			}
			if state == "pausing" || state == "paused" {
				return ErrPaused
			}
			if state == "cancelling" || state == "cancelled" {
				return ErrCanceled
			}
			if _, err := tx.ExecContext(ctx, `UPDATE finder_job_work SET copied=?, total=max(?,?), known=?
				WHERE job_id=? AND ordinal=?`, p.Copied, p.Total, p.Copied, p.Known, c.task.JobID, c.task.Ordinal); err != nil {
				return err
			}
			name := ""
			if p.Current != "" {
				name = path.Base(p.Current)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE finder_jobs SET current=?,rate=?,updated=? WHERE id=?`,
				name, rate, e.cfg.Now().Unix(), c.task.JobID); err != nil {
				return err
			}
			return recount(ctx, tx, c.task.JobID, c.jobKind, false)
		})
	}
}

func (e *Engine) finish(ctx context.Context, c *claim, result Result, runErr error) error {
	if errors.Is(runErr, ErrReconcile) {
		e.cfg.Log.Printf("reconcile job %s item %d: %v", c.task.JobID, c.task.Ordinal, runErr)
		_, err := e.cfg.DB.Writer.ExecContext(ctx, `UPDATE finder_job_execution SET claimed=0,reconcile_at=? WHERE job_id=?`,
			time.Now().Add(time.Second).UnixMilli(), c.task.JobID)
		return err
	}
	return store.Write(ctx, e.cfg.DB.Writer, func(tx *sql.Tx) error {
		id := c.task.JobID
		var status string
		err := tx.QueryRowContext(ctx, `SELECT state FROM finder_jobs WHERE id=?`, id).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if c.item {
			if err := e.finishItem(ctx, tx, c, result, runErr, status); err != nil {
				return err
			}
		}
		state, err := finishedState(ctx, tx, c, status, runErr)
		if err != nil {
			return err
		}
		if err := recount(ctx, tx, id, c.jobKind, state == "cancelled"); err != nil {
			return err
		}
		if err := refreshFailure(ctx, tx, id); err != nil {
			return err
		}
		if !c.item && c.state == "cancelling" && runErr != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE finder_jobs SET reason='job cleanup requires review' WHERE id=? AND reason=''`, id); err != nil {
				return err
			}
		}
		if err := SetState(ctx, tx, id, state, e.cfg.Now()); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE finder_job_execution SET claimed=0,reconcile_at=0 WHERE job_id=?`, id)
		return err
	})
}

func finishedState(ctx context.Context, tx *sql.Tx, c *claim, status string, runErr error) (string, error) {
	id := c.task.JobID
	var queued, unfinished, failed, conflict, retargetable int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE state='queued'),
		count(*) FILTER (WHERE state IN ('running','suspended','queued','conflict')),
		count(*) FILTER (WHERE state='failed'), count(*) FILTER (WHERE state='conflict'),
		count(*) FILTER (WHERE state='failed' AND retargetable=1 AND published=0)
		FROM finder_job_items JOIN finder_job_work USING(job_id,ordinal) WHERE job_id=?`, id).
		Scan(&queued, &unfinished, &failed, &conflict, &retargetable); err != nil {
		return "", err
	}
	switch {
	case status == "cancelling":
		if c.item || c.state != "cancelling" {
			return "cancelling", nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE finder_job_items SET state='cancelled' WHERE job_id=? AND state IN ('queued','suspended','conflict')`, id); err != nil {
			return "", err
		}
		if err := clearConflicts(ctx, tx, id); err != nil {
			return "", err
		}
		if runErr != nil {
			return "failed", nil
		}
		return "cancelled", nil
	case conflict > 0 || retargetable > 0:
		return "failed", nil
	case unfinished == 0 && failed > 0:
		return "failed", nil
	case unfinished == 0:
		return "completed", nil
	case status == "pausing" || errors.Is(runErr, ErrPaused):
		return "paused", nil
	case errors.Is(runErr, ErrWaitingInput):
		return "waiting", nil
	case queued > 0:
		return "running", nil
	default:
		return "failed", nil
	}
}

func recount(ctx context.Context, tx *sql.Tx, id, kind string, cancelled bool) error {
	if mergeKind(kind) {
		if err := syncMergeItems(ctx, tx, id, cancelled); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `WITH parts AS (
			SELECT work_ordinal,sum(copied) AS copied,sum(total) AS total,min(known) AS known
			FROM finder_job_merge_items WHERE job_id=?1 GROUP BY work_ordinal
		), bytes AS (
			SELECT sum(COALESCE(p.copied,w.copied)) AS copied,sum(COALESCE(p.total,w.total)) AS total,
				max(COALESCE(p.known,w.known)) AS known
			FROM finder_job_work w LEFT JOIN parts p ON p.work_ordinal=w.ordinal WHERE w.job_id=?1
		), counts AS (
			SELECT count(*) AS count,
				count(*) FILTER (WHERE state IN ('completed','merged','skipped')) AS completed,
				count(*) FILTER (WHERE state='skipped') AS skipped FROM finder_job_items WHERE job_id=?1
		)
		UPDATE finder_jobs SET count=(SELECT count FROM counts),completed=(SELECT completed FROM counts),
			copied=COALESCE((SELECT copied FROM bytes),0),
			total=CASE WHEN kind='upload' THEN COALESCE((SELECT sum(size) FROM finder_job_inputs WHERE job_id=?1),0)
				ELSE COALESCE((SELECT total FROM bytes),0) END,
			known=kind='upload' OR COALESCE((SELECT known FROM bytes),0),
			details=json_set(details,'$.skipped',(SELECT skipped FROM counts))
		WHERE id=?1`, id)
	return err
}

package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
)

var ErrConflictToken = errors.New("job conflict is stale or choice is unavailable")

// ResolveConflict consumes the current token and records exactly the revision
// the delegate showed in the collision prompt. Apply-all carries a choice, and
// only a fresh collision from the same class can supply its own fingerprint.
func ResolveConflict(ctx context.Context, tx *sql.Tx, id, kind string, input Action) error {
	var raw, fromSource, toSource, undoRaw string
	var ordinal int64
	err := tx.QueryRowContext(ctx, `SELECT i.ordinal,i.from_source,i.to_source,w.conflict,COALESCE(w.undo_step,'')
		FROM finder_job_items i JOIN finder_job_work w USING(job_id,ordinal)
		WHERE i.job_id=? AND i.state='conflict' AND w.token=?`,
		id, input.Token).Scan(&ordinal, &fromSource, &toSource, &raw, &undoRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConflictToken
	}
	if err != nil {
		return err
	}
	var conflict Conflict
	if err := json.Unmarshal([]byte(raw), &conflict); err != nil {
		return err
	}
	if !slices.Contains(conflict.Choices, input.Choice) {
		return ErrConflictToken
	}
	if input.ApplyAll {
		if undoRaw != "" {
			var step UndoStep
			if err := json.Unmarshal([]byte(undoRaw), &step); err != nil {
				return err
			}
			kind = step.Kind
		}
		task := Task{Kind: kind, Item: Item{FromSource: fromSource, ToSource: toSource}}
		if _, err := tx.ExecContext(ctx, `INSERT INTO finder_job_apply_all(job_id,class,choice) VALUES (?,?,?)
			ON CONFLICT(job_id,class) DO UPDATE SET choice=excluded.choice`, id, Class(task, conflict), input.Choice); err != nil {
			return err
		}
	}
	return resolveItem(ctx, tx, id, ordinal, conflict, input.Choice)
}

// Restart resets only explicitly retryable, unpublished work. The delegate
// still sees any previous attempt so it can reconcile its durable journal.
func Restart(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	result, err := tx.ExecContext(ctx, `UPDATE finder_job_items AS i SET state='queued'
		WHERE job_id=? AND state='failed' AND EXISTS (SELECT 1 FROM finder_job_work w
			WHERE w.job_id=i.job_id AND w.ordinal=i.ordinal AND w.retryable=1 AND w.published=0)`, id)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE finder_job_work SET failure=NULL,retryable=0,retargetable=0,decision=NULL
		WHERE job_id=? AND retryable=1 AND published=0 AND EXISTS (SELECT 1 FROM finder_job_items i
			WHERE i.job_id=finder_job_work.job_id AND i.ordinal=finder_job_work.ordinal AND i.state='queued')`, id); err != nil {
		return false, err
	}
	return true, refreshFailure(ctx, tx, id)
}

func Retarget(ctx context.Context, tx *sql.Tx, id string, ordinal int64, destination string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE finder_job_items SET to_path=?,state='queued'
		WHERE job_id=? AND ordinal=?`, destination, id, ordinal); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE finder_job_work SET failure=NULL,retryable=0,retargetable=0,
		decision=NULL,conflict=NULL,token=NULL WHERE job_id=? AND ordinal=?`, id, ordinal); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE finder_jobs SET details=json_remove(details,'$.conflict') WHERE id=?`, id); err != nil {
		return err
	}
	return refreshFailure(ctx, tx, id)
}

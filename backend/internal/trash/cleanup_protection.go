package trash

import (
	"context"
	"database/sql"
)

// A failed item can still have a live choice, retry or retarget action.
// Journal evidence below also protects interrupted work independently of
// these user-visible job states.
const liveJobs = `
SELECT j.id, j.user_id, j.kind FROM finder_jobs j JOIN finder_job_execution e ON e.job_id=j.id
WHERE (j.state IN ('queued','running','waiting','waitingJob','pausing','paused','cancelling')
   OR (j.state='failed' AND j.dismissed=0 AND EXISTS (
       SELECT 1 FROM finder_job_items i JOIN finder_job_work w USING(job_id,ordinal)
        WHERE i.job_id=j.id AND (i.state IN ('queued','running','suspended','conflict')
              OR (i.state='failed' AND w.published=0 AND (w.retryable=1 OR w.retargetable=1))))))`

func cleanupProtected(ctx context.Context, tx *sql.Tx, target CleanupTarget) (bool, error) {
	var protected bool
	err := tx.QueryRowContext(ctx, `
WITH live AS (`+liveJobs+`)
SELECT
  EXISTS (SELECT 1 FROM finder_trash_ops
           WHERE state IN ('pending','returning') AND (trash_id=?1 OR replaced_id=?1))
  OR EXISTS (
       SELECT 1 FROM live j JOIN finder_job_items i ON i.job_id=j.id
       JOIN finder_job_work w USING(job_id,ordinal)
        WHERE j.kind='restore' AND j.user_id=?2
          AND (i.state IN ('queued','running','suspended','conflict')
            OR (i.state='failed' AND w.published=0 AND (w.retryable=1 OR w.retargetable=1)))
          AND (i.target->>'$.trashId'=?1 OR w.undo_step->>'$.data.ReplacedID'=?1
            OR w.undo_step->>'$.data.trashId'=?1))
  OR EXISTS (
       SELECT 1 FROM finder_trash_undo_refs r
       JOIN finder_job_execution e ON e.undo_for=r.job_id
       JOIN live j ON j.id=e.job_id
        WHERE r.trash_id=?1 AND j.user_id=?2)
  OR EXISTS (
       SELECT 1 FROM finder_trash_ops op JOIN live j ON j.id=op.job_id AND j.user_id=op.owner_id
        WHERE op.trash_id=?1 AND op.owner_id=?2 AND op.kind='put' AND op.state='done')
  OR EXISTS (
       SELECT 1 FROM finder_trash_ops op
       JOIN finder_jobs j ON j.id=op.job_id AND j.user_id=op.owner_id
       JOIN finder_job_items i ON i.job_id=j.id AND i.to_source=op.source_name
        WHERE op.trash_id=?1 AND op.owner_id=?2 AND op.kind='put' AND op.state='done'
          AND j.kind IN ('archive','extract','create','mkdir','upload')
          AND i.mutation_receipt->>'$.path'=op.original_path
          AND json_type(i.mutation_receipt,'$.replace')='object'
          AND (i.mutation_receipt->>'$.trashId' IS NULL OR i.mutation_receipt->>'$.trashId'=?1)
          AND i.mutation_receipt->>'$.replaceAborted' IS NOT 1
          AND i.mutation_receipt->>'$.published' IS NULL)
  OR EXISTS (
       SELECT 1 FROM finder_transfer_journal p JOIN finder_jobs j ON j.id=p.job_id
        WHERE j.user_id=?2 AND CAST(p.plan AS TEXT)->>'$.TrashID'=?1
          AND CAST(p.plan AS TEXT)->>'$.Phase' IN ('ready','published','verified','restoring','merging'))`,
		target.ID, target.OwnerID).Scan(&protected)
	return protected, err
}

// ValidateCleanupUndo runs inside the job-submission writer transaction.
// Either Undo reserves its references first or it sees the cleanup receipt.
func ValidateCleanupUndo(ctx context.Context, tx *sql.Tx, owner, originalJobID string) error {
	var blocked bool
	err := tx.QueryRowContext(ctx, `
SELECT EXISTS (
 SELECT 1 FROM finder_trash_undo_refs r JOIN finder_trash_cleanup c ON c.trash_id=r.trash_id
  WHERE r.job_id=? AND c.owner_id=? AND c.state<>'done')`, originalJobID, owner).Scan(&blocked)
	if err == nil && blocked {
		return ErrCleanupProtected
	}
	return err
}

func invalidatePurgedUndo(ctx context.Context, tx *sql.Tx, id string) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT job_id FROM finder_trash_undo_refs WHERE trash_id=?`, id)
	if err != nil {
		return err
	}
	var jobs []string
	for rows.Next() {
		var job string
		if err := rows.Scan(&job); err != nil {
			rows.Close()
			return err
		}
		jobs = append(jobs, job)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM finder_job_undo_steps AS u
WHERE EXISTS (SELECT 1 FROM finder_trash_undo_refs r
 WHERE r.trash_id=? AND r.job_id=u.job_id AND r.ordinal=u.ordinal)`, id); err != nil {
		return err
	}
	for _, job := range jobs {
		if _, err := tx.ExecContext(ctx, `UPDATE finder_jobs AS j SET
 actions=(SELECT json_group_array(value) FROM json_each(j.actions) WHERE value<>'undo'),
 details=json_set(details,'$.undoable',json('false'))
WHERE id=? AND NOT EXISTS (SELECT 1 FROM finder_job_undo_steps WHERE job_id=j.id)`, job); err != nil {
			return err
		}
	}
	return nil
}

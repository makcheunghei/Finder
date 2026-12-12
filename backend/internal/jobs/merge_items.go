package jobs

import (
	"context"
	"database/sql"
)

// syncMergeItems materializes the journal's recursive work list for workspace
// readers. Its public ordinals are assigned once, even when later merges expand
// more descendants. There is no worker row for these presentation items.
func syncMergeItems(ctx context.Context, tx *sql.Tx, id string, cancelling bool) error {
	// Reusing max(item_ordinal) for all new parts is safe because the writer
	// transaction serializes this projection with every journal update.
	if _, err := tx.ExecContext(ctx, `WITH next AS (
			SELECT COALESCE(max(ordinal)+1,0) AS base FROM finder_job_items WHERE job_id=?
		), new_parts AS (
			SELECT p.* FROM finder_job_merge_parts p
			LEFT JOIN finder_job_merge_items m
				ON m.job_id=p.job_id AND m.work_ordinal=p.ordinal AND m.branch=p.branch
			WHERE p.job_id=? AND m.branch IS NULL
		)
		INSERT INTO finder_job_merge_items(job_id,work_ordinal,branch,item_ordinal,copied,total,known)
		SELECT p.job_id,p.ordinal,p.branch,
			next.base+row_number() OVER (ORDER BY p.ordinal,p.sort_key)-1,p.copied,p.total,p.known
		FROM new_parts p CROSS JOIN next`, id, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE finder_job_merge_items AS m
		SET copied=p.copied,total=p.total,known=p.known FROM finder_job_merge_parts p
		WHERE m.job_id=? AND p.job_id=m.job_id AND p.ordinal=m.work_ordinal AND p.branch=m.branch
			AND (m.copied<>p.copied OR m.total<>p.total OR m.known<>p.known)`, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO finder_job_items(job_id,ordinal,state,from_source,from_path,to_source,to_path,target)
		SELECT p.job_id,m.item_ordinal,
			CASE WHEN p.state IN ('queued','running','conflict') AND (root.state='cancelled' OR ?) THEN 'cancelled'
				WHEN p.state='running' AND root.state='suspended' THEN 'paused'
				ELSE p.state END,
			root.from_source,p.from_path,root.to_source,p.to_path,'{}'
		FROM finder_job_merge_parts p
		JOIN finder_job_merge_items m ON m.job_id=p.job_id AND m.work_ordinal=p.ordinal AND m.branch=p.branch
		JOIN finder_job_items root ON root.job_id=p.job_id AND root.ordinal=p.ordinal
		WHERE p.job_id=?
		ON CONFLICT(job_id,ordinal) DO UPDATE SET state=excluded.state,
			from_path=excluded.from_path,to_path=excluded.to_path
		WHERE finder_job_items.state<>excluded.state OR finder_job_items.from_path<>excluded.from_path
			OR finder_job_items.to_path<>excluded.to_path`, cancelling, id)
	return err
}

func mergeKind(kind string) bool {
	return kind == "copy" || kind == "move" || kind == "rename"
}

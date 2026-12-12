CREATE TABLE finder_purge_targets (
    job_id TEXT NOT NULL REFERENCES finder_jobs(id) ON DELETE CASCADE,
    trash_id TEXT NOT NULL,
    generation TEXT NOT NULL,
    deleted_ns INTEGER NOT NULL,
    PRIMARY KEY (job_id, trash_id)
) STRICT, WITHOUT ROWID;

-- Cleanup may need to reconcile a private namespace after a job or an account
-- disappears. The receipt therefore has no cascading foreign keys.
CREATE TABLE finder_trash_cleanup (
    trash_id TEXT PRIMARY KEY,
    op_key TEXT NOT NULL UNIQUE,
    job_id TEXT NOT NULL,
    owner_id TEXT NOT NULL,
    source_name TEXT NOT NULL,
    original_path TEXT NOT NULL,
    generation TEXT NOT NULL,
    deleted_ns INTEGER NOT NULL,
    mode TEXT NOT NULL CHECK (mode IN ('manual', 'retention')),
    state TEXT NOT NULL CHECK (state IN ('prepared', 'removing', 'done', 'review')),
    vault_object TEXT NOT NULL CHECK (json_type(vault_object) = 'object'),
    nodes TEXT NOT NULL CHECK (json_type(nodes) = 'array'),
    reason TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE INDEX finder_trash_cleanup_pending ON finder_trash_cleanup(mode, state, trash_id)
    WHERE state IN ('prepared', 'removing');
CREATE INDEX finder_trash_retention_due ON finder_trash(source_name, deleted_ns, id)
    WHERE state = 'trashed';
CREATE INDEX finder_trash_ops_cleanup ON finder_trash_ops(trash_id, owner_id, job_id)
    WHERE kind = 'put' AND state = 'done';

-- A single transfer Undo step can own multiple displaced editions, one
-- per branch. Trash, restore-replace, uploads and archives carry their IDs
-- in the Undo receipt.
CREATE VIEW finder_trash_undo_refs AS
    SELECT job_id, ordinal, step->>'$.item.trashId' AS trash_id
      FROM finder_job_undo_steps WHERE step->>'$.item.trashId' <> ''
    UNION
    SELECT job_id, ordinal, coalesce(step->>'$.data.ReplacedID', step->>'$.data.trashId')
      FROM finder_job_undo_steps
     WHERE coalesce(step->>'$.data.ReplacedID', step->>'$.data.trashId') <> ''
    UNION
    SELECT u.job_id, u.ordinal, CAST(p.plan AS TEXT)->>'$.TrashID'
      FROM finder_job_undo_steps u
      JOIN finder_transfer_journal p
        ON p.job_id = u.job_id AND p.ordinal = u.ordinal
     WHERE CAST(p.plan AS TEXT)->>'$.TrashID' <> '';

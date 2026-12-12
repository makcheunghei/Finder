ALTER TABLE finder_jobs ADD COLUMN dismissed INTEGER NOT NULL DEFAULT 0 CHECK (dismissed IN (0, 1));

-- Only jobs with an execution record can be claimed by the worker. Imported
-- and read-only workspace fixtures therefore remain visible without running.
CREATE TABLE finder_job_execution (
    job_id TEXT PRIMARY KEY REFERENCES finder_jobs(id) ON DELETE CASCADE,
    request_hash BLOB NOT NULL CHECK (length(request_hash) = 32),
    auto_name INTEGER NOT NULL DEFAULT 0 CHECK (auto_name IN (0, 1)),
    undo_for TEXT UNIQUE REFERENCES finder_jobs(id),
    claimed INTEGER NOT NULL DEFAULT 0 CHECK (claimed IN (0, 1)),
    reconcile_at INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE finder_job_work (
    job_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    copied INTEGER NOT NULL DEFAULT 0 CHECK (copied >= 0),
    total INTEGER NOT NULL DEFAULT 0 CHECK (total >= 0),
    known INTEGER NOT NULL DEFAULT 0 CHECK (known IN (0, 1)),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    decision TEXT CHECK (decision IS NULL OR json_type(decision) = 'object'),
    conflict TEXT CHECK (conflict IS NULL OR json_type(conflict) = 'object'),
    token TEXT UNIQUE,
    retryable INTEGER NOT NULL DEFAULT 0 CHECK (retryable IN (0, 1)),
    retargetable INTEGER NOT NULL DEFAULT 0 CHECK (retargetable IN (0, 1)),
    published INTEGER NOT NULL DEFAULT 0 CHECK (published IN (0, 1)),
    failure TEXT CHECK (failure IS NULL OR json_type(failure) = 'object'),
    undo_step TEXT CHECK (undo_step IS NULL OR json_type(undo_step) = 'object'),
    PRIMARY KEY (job_id, ordinal),
    FOREIGN KEY (job_id, ordinal) REFERENCES finder_job_items(job_id, ordinal) ON DELETE CASCADE,
    CHECK ((conflict IS NULL) = (token IS NULL))
) STRICT, WITHOUT ROWID;

CREATE TABLE finder_job_apply_all (
    job_id TEXT NOT NULL REFERENCES finder_job_execution(job_id) ON DELETE CASCADE,
    class TEXT NOT NULL,
    choice TEXT NOT NULL,
    PRIMARY KEY (job_id, class)
) STRICT, WITHOUT ROWID;

CREATE TABLE finder_job_undo_steps (
    job_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    step TEXT NOT NULL CHECK (json_type(step) = 'object'),
    PRIMARY KEY (job_id, ordinal),
    FOREIGN KEY (job_id, ordinal) REFERENCES finder_job_items(job_id, ordinal) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;
CREATE INDEX finder_jobs_worker_queue ON finder_jobs(state, created, id);

-- Map each recursive transfer child to a public item ordinal. The worker
-- continues to claim only the original item rows with finder_job_work records.
CREATE TABLE finder_job_merge_items (
    job_id TEXT NOT NULL,
    work_ordinal INTEGER NOT NULL,
    branch TEXT NOT NULL,
    item_ordinal INTEGER NOT NULL,
    copied INTEGER NOT NULL CHECK (copied >= 0),
    total INTEGER NOT NULL CHECK (total >= 0),
    known INTEGER NOT NULL CHECK (known IN (0, 1)),
    PRIMARY KEY (job_id, work_ordinal, branch),
    UNIQUE (job_id, item_ordinal),
    FOREIGN KEY (job_id, work_ordinal) REFERENCES finder_job_work(job_id, ordinal) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

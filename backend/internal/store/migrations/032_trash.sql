-- The workspace table continues to own the Trash rows exposed by pagination.
-- This journal records each requested rename before touching either namespace.
CREATE TABLE finder_trash_ops (
    op_key TEXT PRIMARY KEY,
    job_id TEXT NOT NULL,
    owner_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('put', 'restore')),
    source_name TEXT NOT NULL,
    original_path TEXT NOT NULL,
    requested_path TEXT NOT NULL,
    visible_path TEXT NOT NULL,
    trash_id TEXT NOT NULL,
    replaced_id TEXT NOT NULL DEFAULT '',
    object TEXT NOT NULL CHECK (json_type(object) = 'object'),
    parent_object TEXT NOT NULL CHECK (json_type(parent_object) = 'object'),
    vault_object TEXT NOT NULL CHECK (json_type(vault_object) = 'object'),
    moved_object TEXT CHECK (moved_object IS NULL OR json_type(moved_object) = 'object'),
    state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'done', 'returning', 'returned', 'recovered')),
    recovery_path TEXT NOT NULL DEFAULT '',
    prepared_at INTEGER NOT NULL
) STRICT;

CREATE UNIQUE INDEX finder_trash_ops_pending_item ON finder_trash_ops(trash_id) WHERE state IN ('pending', 'returning');

-- Freeze the authorized pathname before a queued trash job can be paused.
-- Absent paths are recorded as JSON null and cannot become new targets.
CREATE TABLE finder_trash_pins (
    job_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    pin TEXT NOT NULL CHECK (json_valid(pin)),
    PRIMARY KEY (job_id, ordinal),
    FOREIGN KEY (job_id, ordinal) REFERENCES finder_job_items(job_id, ordinal) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- A pending move protects the existing public URL even if the name gets reused
-- between the filesystem rename and SQLite finalization.
ALTER TABLE finder_disabled_shares ADD COLUMN trash_pending INTEGER NOT NULL DEFAULT 0
    CHECK (trash_pending IN (0, 1));

CREATE TABLE finder_trash_share_guards (
    op_key TEXT NOT NULL REFERENCES finder_trash_ops(op_key) ON DELETE CASCADE,
    hash TEXT NOT NULL,
    PRIMARY KEY (op_key, hash)
) STRICT, WITHOUT ROWID;
CREATE INDEX finder_trash_share_guards_hash ON finder_trash_share_guards(hash);

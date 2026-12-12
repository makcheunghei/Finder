-- Paths in workspace state are canonical and relative to the source root.
-- Only the HTTP adapter projects them into the caller's current scope.
CREATE TABLE finder_jobs (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    request_id TEXT,
    kind TEXT NOT NULL,
    state TEXT NOT NULL,
    source_name TEXT NOT NULL,
    path TEXT NOT NULL CHECK (substr(path, 1, 1) = '/'),
    destination TEXT NOT NULL DEFAULT '' CHECK (destination = '' OR substr(destination, 1, 1) = '/'),
    name TEXT NOT NULL DEFAULT '',
    icon TEXT NOT NULL DEFAULT '',
    verb TEXT NOT NULL DEFAULT '',
    actions TEXT NOT NULL DEFAULT '[]' CHECK (json_type(actions) = 'array'),
    count INTEGER NOT NULL DEFAULT 0 CHECK (count >= 0),
    completed INTEGER NOT NULL DEFAULT 0 CHECK (completed >= 0),
    total INTEGER NOT NULL DEFAULT 0 CHECK (total >= 0),
    copied INTEGER NOT NULL DEFAULT 0 CHECK (copied >= 0),
    known INTEGER NOT NULL DEFAULT 0 CHECK (known IN (0, 1)),
    current TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    restart INTEGER NOT NULL DEFAULT 0 CHECK (restart IN (0, 1)),
    rate REAL NOT NULL DEFAULT 0 CHECK (rate >= 0),
    created INTEGER NOT NULL,
    updated INTEGER NOT NULL,
    details TEXT NOT NULL DEFAULT '{}' CHECK (json_type(details) = 'object'),
    UNIQUE (user_id, request_id)
) STRICT;
CREATE INDEX finder_jobs_owner_recent ON finder_jobs(user_id, updated DESC, id DESC);

-- An item can be source-only (trash), destination-only (upload or mkdir),
-- or specify both endpoints. Workers can add their private progress state
-- separately from the data exposed by GET.
CREATE TABLE finder_job_items (
    job_id TEXT NOT NULL REFERENCES finder_jobs(id) ON DELETE CASCADE,
    ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
    state TEXT NOT NULL,
    from_source TEXT NOT NULL DEFAULT '',
    from_path TEXT NOT NULL DEFAULT '',
    to_source TEXT NOT NULL DEFAULT '',
    to_path TEXT NOT NULL DEFAULT '',
    target TEXT NOT NULL DEFAULT '{}' CHECK (json_type(target) = 'object'),
    PRIMARY KEY (job_id, ordinal),
    CHECK (from_source <> '' OR to_source <> ''),
    CHECK ((from_source = '' AND from_path = '') OR (from_source <> '' AND substr(from_path, 1, 1) = '/')),
    CHECK ((to_source = '' AND to_path = '') OR (to_source <> '' AND substr(to_path, 1, 1) = '/'))
) STRICT, WITHOUT ROWID;

CREATE TABLE finder_job_inputs (
    job_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    size INTEGER NOT NULL CHECK (size >= 0),
    offset INTEGER NOT NULL DEFAULT 0 CHECK (offset BETWEEN 0 AND size),
    ready INTEGER NOT NULL DEFAULT 0 CHECK (ready IN (0, 1) AND (ready = 0 OR offset = size)),
    PRIMARY KEY (job_id, ordinal),
    FOREIGN KEY (job_id, ordinal) REFERENCES finder_job_items(job_id, ordinal) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE TABLE finder_job_input_chunks (
    job_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    offset INTEGER NOT NULL CHECK (offset >= 0),
    size INTEGER NOT NULL CHECK (size BETWEEN 1 AND 4194304),
    sha256 TEXT NOT NULL CHECK (length(sha256) = 64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    PRIMARY KEY (job_id, ordinal, offset),
    FOREIGN KEY (job_id, ordinal) REFERENCES finder_job_inputs(job_id, ordinal) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE TABLE finder_trash (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    source_name TEXT NOT NULL,
    original_path TEXT NOT NULL CHECK (substr(original_path, 1, 1) = '/'),
    deleted_ns INTEGER NOT NULL,
    size INTEGER NOT NULL CHECK (size >= 0),
    is_dir INTEGER NOT NULL CHECK (is_dir IN (0, 1)),
    state TEXT NOT NULL DEFAULT 'trashed' CHECK (state IN ('trashed', 'restoring', 'restored', 'purged')),
    vault_path TEXT,
    inode TEXT,
    generation TEXT,
    job_id TEXT REFERENCES finder_jobs(id) ON DELETE SET NULL
) STRICT;
CREATE INDEX finder_trash_owner_recent ON finder_trash(user_id, deleted_ns DESC, id DESC) WHERE state = 'trashed';
CREATE INDEX finder_trash_owner_source ON finder_trash(user_id, source_name, deleted_ns DESC, id DESC) WHERE state = 'trashed';

-- A source and inode identify the lookup slot. Generation distinguishes reused
-- inodes, and remains independent of the device number assigned at mount time.
CREATE TABLE finder_library (
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    source_name TEXT NOT NULL,
    inode TEXT NOT NULL CHECK (inode <> '' AND inode NOT GLOB '*[^0-9]*'),
    generation TEXT NOT NULL CHECK (generation <> ''),
    path TEXT NOT NULL CHECK (substr(path, 1, 1) = '/'),
    opened INTEGER NOT NULL DEFAULT 0,
    favorite INTEGER NOT NULL DEFAULT 0 CHECK (favorite IN (0, 1)),
    tags TEXT NOT NULL DEFAULT '[]' CHECK (json_type(tags) = 'array'),
    alias TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (user_id, source_name, inode, generation)
) STRICT, WITHOUT ROWID;
CREATE INDEX finder_library_owner_recent ON finder_library(user_id, opened DESC, source_name, path);

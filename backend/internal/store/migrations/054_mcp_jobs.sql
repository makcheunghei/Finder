ALTER TABLE finder_job_execution ADD COLUMN mcp_grant_id TEXT NOT NULL DEFAULT '';
ALTER TABLE finder_job_execution ADD COLUMN mcp_job_scopes TEXT NOT NULL DEFAULT '[]'
    CHECK (json_type(mcp_job_scopes) = 'array');

ALTER TABLE finder_trash_cleanup ADD COLUMN grant_bound INTEGER NOT NULL DEFAULT 0
    CHECK (grant_bound IN (0,1));

CREATE TABLE finder_mcp_job_requests (
    owner_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    grant_id TEXT NOT NULL,
    request_id TEXT NOT NULL,
    request_hash BLOB NOT NULL CHECK (length(request_hash) = 32),
    job_id TEXT NOT NULL REFERENCES finder_jobs(id) ON DELETE CASCADE,
    result BLOB NOT NULL CHECK (length(result) > 28),
    PRIMARY KEY (owner_id, grant_id, request_id)
) STRICT, WITHOUT ROWID;

CREATE TABLE finder_mcp_purge_confirmations (
    id TEXT PRIMARY KEY,
    owner_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    grant_id TEXT NOT NULL,
    expires_at INTEGER NOT NULL,
    targets TEXT NOT NULL CHECK (json_type(targets) = 'array'),
    approved INTEGER NOT NULL DEFAULT 0 CHECK (approved IN (0,1)),
    consumed INTEGER NOT NULL DEFAULT 0 CHECK (consumed IN (0,1))
) STRICT, WITHOUT ROWID;
CREATE INDEX finder_mcp_purge_expiration ON finder_mcp_purge_confirmations(expires_at);

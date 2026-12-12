CREATE TABLE finder_mcp_requests (
    owner TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    grant_id TEXT NOT NULL REFERENCES mcp_grants(id) ON DELETE CASCADE,
    request_id TEXT NOT NULL,
    tool TEXT NOT NULL,
    digest BLOB NOT NULL CHECK (length(digest) = 32),
    projection BLOB NOT NULL CHECK (length(projection) = 32),
    created_at INTEGER NOT NULL,
    completed_at INTEGER,
    result BLOB CHECK (result IS NULL OR length(result) > 28),
    CHECK ((completed_at IS NULL) = (result IS NULL)),
    PRIMARY KEY (owner, grant_id, request_id)
) STRICT, WITHOUT ROWID;

CREATE TABLE finder_mcp_audit (
    id INTEGER PRIMARY KEY,
    owner TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    grant_id TEXT NOT NULL,
    request_id TEXT NOT NULL,
    tool TEXT NOT NULL,
    job_id TEXT,
    created_at INTEGER NOT NULL,
    outcome TEXT NOT NULL
) STRICT;
CREATE INDEX finder_mcp_audit_owner ON finder_mcp_audit(owner, created_at);

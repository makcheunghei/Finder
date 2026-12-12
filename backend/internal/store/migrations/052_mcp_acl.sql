CREATE TABLE finder_mcp_acl_requests (
    grant_id TEXT NOT NULL REFERENCES mcp_grants(id) ON DELETE CASCADE,
    request_id TEXT NOT NULL,
    request_hash TEXT NOT NULL,
    PRIMARY KEY (grant_id, request_id)
) STRICT;

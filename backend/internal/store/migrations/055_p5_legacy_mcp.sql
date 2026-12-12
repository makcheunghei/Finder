-- Build17 reserved request IDs per owner. Keep the reservation without
-- importing an encrypted response whose authorization binding has changed.
CREATE TABLE finder_mcp_legacy_requests (
    owner TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    request_id TEXT NOT NULL,
    PRIMARY KEY (owner, request_id)
) STRICT, WITHOUT ROWID;

-- A previously used Build17 code may still revoke its grant when replayed
-- with the original client, redirect, audience and PKCE verifier.
CREATE TABLE mcp_legacy_oauth_code_replays (
    digest TEXT PRIMARY KEY,
    grant_id TEXT NOT NULL REFERENCES mcp_grants(id) ON DELETE CASCADE,
    client_id TEXT NOT NULL REFERENCES mcp_oauth_clients(id) ON DELETE CASCADE,
    redirect_uri TEXT NOT NULL,
    audience TEXT NOT NULL,
    challenge TEXT NOT NULL,
    expires_at INTEGER NOT NULL
) STRICT, WITHOUT ROWID;

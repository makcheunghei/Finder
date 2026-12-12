CREATE TABLE mcp_oauth_clients (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    redirects TEXT NOT NULL CHECK (json_type(redirects) = 'array'),
    can_refresh INTEGER NOT NULL CHECK (can_refresh IN (0, 1)),
    created_at INTEGER NOT NULL,
    approved_at INTEGER
) STRICT;

CREATE TABLE mcp_grants (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    client_id TEXT REFERENCES mcp_oauth_clients(id),
    name TEXT NOT NULL,
    audience TEXT NOT NULL,
    scopes TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    revoked_at INTEGER
) STRICT;
CREATE INDEX mcp_grants_owner ON mcp_grants(user_id, created_at DESC);
CREATE INDEX mcp_grants_client ON mcp_grants(client_id, expires_at);

CREATE TABLE mcp_credentials (
    digest TEXT PRIMARY KEY,
    grant_id TEXT NOT NULL REFERENCES mcp_grants(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('pat', 'access', 'refresh')),
    expires_at INTEGER NOT NULL,
    rotated_at INTEGER,
    CHECK (rotated_at IS NULL OR kind = 'refresh')
) STRICT;
CREATE INDEX mcp_credentials_grant ON mcp_credentials(grant_id);
CREATE INDEX mcp_credentials_expiry ON mcp_credentials(expires_at);

CREATE TABLE mcp_oauth_consents (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    session_digest TEXT NOT NULL,
    client_id TEXT NOT NULL REFERENCES mcp_oauth_clients(id) ON DELETE CASCADE,
    redirect_uri TEXT NOT NULL,
    audience TEXT NOT NULL,
    scopes TEXT NOT NULL,
    challenge TEXT NOT NULL,
    state TEXT NOT NULL,
    expires_at INTEGER NOT NULL
) STRICT;
CREATE INDEX mcp_oauth_consents_expiry ON mcp_oauth_consents(expires_at);

CREATE TABLE mcp_oauth_codes (
    digest TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    client_id TEXT NOT NULL REFERENCES mcp_oauth_clients(id) ON DELETE CASCADE,
    redirect_uri TEXT NOT NULL,
    audience TEXT NOT NULL,
    scopes TEXT NOT NULL,
    challenge TEXT NOT NULL,
    expires_at INTEGER NOT NULL
) STRICT;
CREATE INDEX mcp_oauth_codes_expiry ON mcp_oauth_codes(expires_at);

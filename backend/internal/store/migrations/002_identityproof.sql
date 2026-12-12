CREATE TABLE finder_credentials (
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    scope TEXT NOT NULL,
    credential_id TEXT NOT NULL,
    record BLOB NOT NULL,
    PRIMARY KEY (scope, credential_id)
) STRICT;
CREATE INDEX idx_finder_credentials_user ON finder_credentials(user_id, scope);

CREATE TABLE finder_identity_challenges (
    id TEXT PRIMARY KEY NOT NULL,
    purpose TEXT NOT NULL,
    origin TEXT NOT NULL,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    binding TEXT NOT NULL,
    payload BLOB NOT NULL,
    expires_at INTEGER NOT NULL
) STRICT;
CREATE INDEX idx_finder_identity_challenges_expiry ON finder_identity_challenges(expires_at);
CREATE INDEX idx_finder_identity_challenges_user ON finder_identity_challenges(user_id);

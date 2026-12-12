CREATE TABLE shares (
    hash TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    source TEXT NOT NULL,
    path TEXT NOT NULL,
    expire INTEGER NOT NULL DEFAULT 0 CHECK (expire >= 0),
    downloads INTEGER NOT NULL DEFAULT 0 CHECK (downloads >= 0),
    password_hash TEXT,
    user_downloads TEXT,
    share_settings TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(share_settings) AND json_type(share_settings) = 'object'),
    version INTEGER NOT NULL DEFAULT 1 CHECK (version >= 0)
) STRICT;

CREATE INDEX idx_shares_user_id ON shares(user_id);

CREATE TABLE finder_disabled_shares (
    hash TEXT PRIMARY KEY
) STRICT;

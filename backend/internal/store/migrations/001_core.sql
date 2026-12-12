CREATE TABLE settings (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
) STRICT;

CREATE TABLE users (
    id TEXT PRIMARY KEY CHECK (
        length(id) BETWEEN 1 AND 20 AND id NOT GLOB '*[^0-9]*'
        AND (id = '0' OR substr(id, 1, 1) != '0')
        AND (length(id) < 20 OR id <= '18446744073709551615')
    ),
    username TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    admin INTEGER NOT NULL DEFAULT 0 CHECK (admin IN (0, 1)),
    show_hidden INTEGER NOT NULL DEFAULT 0 CHECK (show_hidden IN (0, 1)),
    change_required INTEGER NOT NULL DEFAULT 0 CHECK (change_required IN (0, 1)),
    require_totp INTEGER NOT NULL DEFAULT 0 CHECK (require_totp IN (0, 1)),
    auth_version INTEGER NOT NULL DEFAULT 1,
    user_data TEXT NOT NULL DEFAULT '{}' CHECK (json_type(user_data) = 'object')
) STRICT;

CREATE TABLE sessions (
    digest TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    audience TEXT NOT NULL CHECK (audience IN ('', 'finder-web', 'finder-native')),
    expires_at INTEGER NOT NULL
) STRICT;
CREATE INDEX sessions_expiry ON sessions(expires_at);
CREATE INDEX sessions_owner ON sessions(user_id);

CREATE TABLE groups (
    id INTEGER PRIMARY KEY,
    name TEXT NOT NULL UNIQUE
) STRICT;

CREATE TABLE group_members (
    group_id INTEGER NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    PRIMARY KEY (group_id, user_id)
) STRICT;
CREATE INDEX group_members_user ON group_members(user_id);

CREATE TABLE path_acls (
    id INTEGER PRIMARY KEY,
    source TEXT NOT NULL,
    path TEXT NOT NULL CHECK (substr(path, 1, 1) = '/'),
    user_id TEXT REFERENCES users(id) ON DELETE CASCADE,
    group_id INTEGER REFERENCES groups(id) ON DELETE CASCADE,
    rights INTEGER NOT NULL CHECK (rights BETWEEN 0 AND 31),
    is_scope INTEGER NOT NULL DEFAULT 0 CHECK (is_scope IN (0, 1)),
    CHECK ((user_id IS NULL) != (group_id IS NULL)),
    CHECK (is_scope = 0 OR user_id IS NOT NULL)
) STRICT;
CREATE UNIQUE INDEX path_acl_user ON path_acls(user_id, source, path, is_scope) WHERE user_id IS NOT NULL;
CREATE UNIQUE INDEX path_acl_group ON path_acls(group_id, source, path) WHERE group_id IS NOT NULL;
CREATE UNIQUE INDEX path_acl_scope ON path_acls(user_id, source) WHERE is_scope = 1;

CREATE TABLE retention (
    source TEXT PRIMARY KEY,
    enabled INTEGER NOT NULL CHECK (enabled IN (0, 1)),
    days INTEGER NOT NULL CHECK (days BETWEEN 1 AND 3650)
) STRICT;

CREATE TABLE avatars (
    user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    png BLOB NOT NULL
) STRICT;

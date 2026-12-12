ALTER TABLE path_acls ADD COLUMN deny INTEGER NOT NULL DEFAULT 0 CHECK (deny IN (0, 1) AND (is_scope = 0 OR deny = 0));

CREATE TABLE path_acl_policies (
    source TEXT NOT NULL,
    path TEXT NOT NULL CHECK (substr(path, 1, 1) = '/'),
    deny_all INTEGER NOT NULL DEFAULT 0 CHECK (deny_all IN (0, 1)),
    PRIMARY KEY (source, path)
) STRICT;

CREATE TABLE source_acl_settings (
    source TEXT PRIMARY KEY,
    deny_by_default INTEGER NOT NULL DEFAULT 0 CHECK (deny_by_default IN (0, 1))
) STRICT;

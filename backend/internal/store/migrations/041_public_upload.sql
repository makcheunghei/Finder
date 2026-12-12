-- Partial state, publication intent and the terminal result use the same row.
-- Receipts map each acknowledged byte offset to its length and SHA-256.
CREATE TABLE finder_public_uploads (
    id TEXT PRIMARY KEY,
    share_hash TEXT NOT NULL REFERENCES shares(hash) ON DELETE CASCADE,
    session_digest TEXT NOT NULL,
    binding TEXT NOT NULL,
    destination TEXT NOT NULL,
    roots TEXT NOT NULL CHECK (json_type(roots) = 'object'),
    total INTEGER NOT NULL CHECK (total >= 0),
    received INTEGER NOT NULL DEFAULT 0 CHECK (received BETWEEN 0 AND total),
    state TEXT NOT NULL DEFAULT 'receiving' CHECK (state IN ('receiving','publishing','complete')),
    stage_revision TEXT NOT NULL DEFAULT '{}' CHECK (json_type(stage_revision) = 'object'),
    receipts TEXT NOT NULL DEFAULT '{}' CHECK (json_type(receipts) = 'object'),
    final_revision TEXT CHECK (final_revision IS NULL OR json_type(final_revision) = 'object'),
    UNIQUE (share_hash, session_digest),
    CHECK (state = 'receiving' OR received = total),
    CHECK ((state = 'complete') = (final_revision IS NOT NULL))
) STRICT;

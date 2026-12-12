-- Legacy hashed_tokens distinguished sessions from other tokens, but did not
-- store their audience. Imported session rows read audience from the signed JWT.
ALTER TABLE sessions ADD COLUMN legacy INTEGER NOT NULL DEFAULT 0
    CHECK (legacy IN (0, 1) AND (legacy = 0 OR audience = ''));

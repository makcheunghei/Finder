package state

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
)

var (
	ErrFinderMCPOAuthInvalid = errors.New("invalid Finder OAuth client, request, or grant")
	ErrFinderMCPOAuthLimit   = errors.New("Finder OAuth storage limit reached")
)

const (
	finderOAuthUnusedClientLifetime = 24 * time.Hour
	finderOAuthClientLifetime       = 30 * 24 * time.Hour
	finderOAuthConsentLifetime      = 5 * time.Minute
	finderOAuthCodeLifetime         = 2 * time.Minute
	finderOAuthClientLimit          = 1024
	finderOAuthRegistrationRate     = 24
	finderOAuthPendingLimit         = 24
)

type FinderMCPOAuthClient struct {
	ID, Name     string
	RedirectURIs []string
	Refresh      bool
	CreatedAt    time.Time
}

type FinderMCPOAuthRequest struct {
	ID, ClientID, RedirectURI, Resource, Challenge, State string
	UserID                                                uint64
	Scopes                                                []string
}

func InitFinderMCPOAuthStore(ctx context.Context) error {
	if sqlDb == nil {
		return errors.New("Finder state unavailable")
	}
	_, err := sqlDb.DB().ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS finder_mcp_oauth_clients (
	id TEXT PRIMARY KEY NOT NULL, name TEXT NOT NULL, redirect_uris TEXT NOT NULL,
	refresh INTEGER NOT NULL, created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL,
	registration_peer TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS finder_mcp_oauth_consents (
	id TEXT PRIMARY KEY NOT NULL,
	user_id TEXT NOT NULL REFERENCES users(user_id) ON DELETE CASCADE,
	client_id TEXT NOT NULL REFERENCES finder_mcp_oauth_clients(id) ON DELETE CASCADE,
	session_hash TEXT NOT NULL, redirect_uri TEXT NOT NULL, resource TEXT NOT NULL,
	challenge TEXT NOT NULL, client_state TEXT NOT NULL, scopes TEXT NOT NULL, expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS finder_mcp_oauth_consents_user ON finder_mcp_oauth_consents(user_id);
CREATE INDEX IF NOT EXISTS finder_mcp_oauth_consents_expiry ON finder_mcp_oauth_consents(expires_at);
CREATE INDEX IF NOT EXISTS finder_mcp_oauth_consents_client ON finder_mcp_oauth_consents(client_id);
CREATE TABLE IF NOT EXISTS finder_mcp_oauth_codes (
	code_hash TEXT PRIMARY KEY NOT NULL,
	user_id TEXT NOT NULL REFERENCES users(user_id) ON DELETE CASCADE,
	client_id TEXT NOT NULL REFERENCES finder_mcp_oauth_clients(id) ON DELETE CASCADE,
	redirect_uri TEXT NOT NULL, resource TEXT NOT NULL, challenge TEXT NOT NULL,
	scopes TEXT NOT NULL, expires_at INTEGER NOT NULL, redeemed_grant_id TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS finder_mcp_oauth_codes_user ON finder_mcp_oauth_codes(user_id);
CREATE INDEX IF NOT EXISTS finder_mcp_oauth_codes_expiry ON finder_mcp_oauth_codes(expires_at);
CREATE TABLE IF NOT EXISTS finder_mcp_oauth_grants (
	id TEXT PRIMARY KEY NOT NULL,
	user_id TEXT NOT NULL REFERENCES users(user_id) ON DELETE CASCADE,
	client_id TEXT NOT NULL REFERENCES finder_mcp_oauth_clients(id) ON DELETE CASCADE,
	resource TEXT NOT NULL, scopes TEXT NOT NULL, created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL,
	access_hash TEXT NOT NULL UNIQUE, access_expires_at INTEGER NOT NULL, generation INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS finder_mcp_oauth_grants_user ON finder_mcp_oauth_grants(user_id);
CREATE INDEX IF NOT EXISTS finder_mcp_oauth_grants_client ON finder_mcp_oauth_grants(client_id);
CREATE INDEX IF NOT EXISTS finder_mcp_oauth_grants_expiry ON finder_mcp_oauth_grants(expires_at);
CREATE TABLE IF NOT EXISTS finder_mcp_oauth_refreshes (
	refresh_hash TEXT PRIMARY KEY NOT NULL,
	grant_id TEXT NOT NULL REFERENCES finder_mcp_oauth_grants(id) ON DELETE CASCADE,
	used INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS finder_mcp_oauth_refreshes_grant ON finder_mcp_oauth_refreshes(grant_id);`)
	if err != nil {
		return err
	}
	tx, err := sqlDb.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = pruneFinderMCPOAuth(ctx, tx, time.Now()); err != nil {
		return err
	}
	return tx.Commit()
}

func pruneFinderMCPOAuth(ctx context.Context, tx *sql.Tx, now time.Time) error {
	for _, statement := range []string{
		`DELETE FROM finder_mcp_oauth_grants WHERE expires_at<=?`,
		`DELETE FROM finder_mcp_oauth_consents WHERE expires_at<=?`,
		`DELETE FROM finder_mcp_oauth_codes WHERE expires_at<=?`,
	} {
		if _, err := tx.ExecContext(ctx, statement, now.Unix()); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM finder_mcp_oauth_clients AS c WHERE expires_at<=?
		AND NOT EXISTS (SELECT 1 FROM finder_mcp_oauth_grants g WHERE g.client_id=c.id)
		AND NOT EXISTS (SELECT 1 FROM finder_mcp_oauth_consents p WHERE p.client_id=c.id)`, now.Unix())
	return err
}

// The initial write obtains SQLite's writer lock before checking limits.
func RegisterFinderMCPOAuthClient(ctx context.Context, client FinderMCPOAuthClient, peer string) (FinderMCPOAuthClient, error) {
	now := time.Now()
	client.ID = finderOAuthRandom("fmoc_", 24)
	client.CreatedAt = now
	redirectURIs, err := json.Marshal(client.RedirectURIs)
	if err != nil {
		return FinderMCPOAuthClient{}, err
	}
	tx, err := sqlDb.DB().BeginTx(ctx, nil)
	if err != nil {
		return FinderMCPOAuthClient{}, err
	}
	defer tx.Rollback()
	if err = pruneFinderMCPOAuth(ctx, tx, now); err != nil {
		return FinderMCPOAuthClient{}, err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO finder_mcp_oauth_clients
		(id,name,redirect_uris,refresh,created_at,expires_at,registration_peer)
		SELECT ?,?,?,?,?,?,? WHERE
		(SELECT count(*) FROM finder_mcp_oauth_clients) < ? AND
		(SELECT count(*) FROM finder_mcp_oauth_clients WHERE registration_peer=? AND created_at>?) < ?`,
		client.ID, client.Name, string(redirectURIs), client.Refresh, now.Unix(), now.Add(finderOAuthUnusedClientLifetime).Unix(), peer,
		finderOAuthClientLimit, peer, now.Add(-time.Hour).Unix(), finderOAuthRegistrationRate)
	if err = finderOAuthRequireChange(result, err, ErrFinderMCPOAuthLimit); err != nil {
		return FinderMCPOAuthClient{}, err
	}
	return client, tx.Commit()
}

func LoadFinderMCPOAuthClient(ctx context.Context, id string) (FinderMCPOAuthClient, error) {
	if !finderOAuthOpaque(id, "fmoc_", 24) {
		return FinderMCPOAuthClient{}, ErrFinderMCPOAuthInvalid
	}
	var client FinderMCPOAuthClient
	var redirectURIs string
	var createdAt int64
	now := time.Now().Unix()
	err := sqlDb.DB().QueryRowContext(ctx, `SELECT id,name,redirect_uris,refresh,created_at
		FROM finder_mcp_oauth_clients AS c WHERE id=? AND (expires_at>? OR EXISTS
		(SELECT 1 FROM finder_mcp_oauth_grants g WHERE g.client_id=c.id AND g.expires_at>?))`,
		id, now, now).
		Scan(&client.ID, &client.Name, &redirectURIs, &client.Refresh, &createdAt)
	if err != nil {
		return FinderMCPOAuthClient{}, finderOAuthMissing(err)
	}
	client.CreatedAt = time.Unix(createdAt, 0).UTC()
	err = json.Unmarshal([]byte(redirectURIs), &client.RedirectURIs)
	return client, err
}

// Only a signed-in session can allocate pending consent state.
func BeginFinderMCPOAuthConsent(ctx context.Context, req FinderMCPOAuthRequest, session string) (string, error) {
	now := time.Now()
	id := finderOAuthRandom("fmoq_", 24)
	owner := strconv.FormatUint(req.UserID, 10)
	tx, err := sqlDb.DB().BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM finder_mcp_oauth_consents WHERE expires_at<=?`, now.Unix()); err != nil {
		return "", err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO finder_mcp_oauth_consents
		(id,user_id,client_id,session_hash,redirect_uri,resource,challenge,client_state,scopes,expires_at)
		SELECT ?,?,?,?,?,?,?,?,?,? WHERE
		(SELECT count(*) FROM finder_mcp_oauth_consents WHERE user_id=?) < ?`,
		id, owner, req.ClientID, finderOAuthHash(session), req.RedirectURI, req.Resource, req.Challenge, req.State,
		strings.Join(req.Scopes, " "), now.Add(finderOAuthConsentLifetime).Unix(), owner, finderOAuthPendingLimit)
	if err = finderOAuthRequireChange(result, err, ErrFinderMCPOAuthLimit); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

func FinishFinderMCPOAuthConsent(ctx context.Context, id string, userID uint64, session, resource string, approve bool) (FinderMCPOAuthRequest, string, error) {
	var req FinderMCPOAuthRequest
	if !finderOAuthOpaque(id, "fmoq_", 24) {
		return req, "", ErrFinderMCPOAuthInvalid
	}
	now := time.Now()
	owner := strconv.FormatUint(userID, 10)
	tx, err := sqlDb.DB().BeginTx(ctx, nil)
	if err != nil {
		return req, "", err
	}
	defer tx.Rollback()
	var scopes string
	err = tx.QueryRowContext(ctx, `DELETE FROM finder_mcp_oauth_consents
		WHERE id=? AND user_id=? AND session_hash=? AND resource=? AND expires_at>?
		RETURNING client_id, redirect_uri, resource, challenge, client_state, scopes`,
		id, owner, finderOAuthHash(session), resource, now.Unix()).
		Scan(&req.ClientID, &req.RedirectURI, &req.Resource, &req.Challenge, &req.State, &scopes)
	if err != nil {
		return req, "", finderOAuthMissing(err)
	}
	req.ID, req.UserID, req.Scopes = id, userID, strings.Fields(scopes)
	if !approve {
		return req, "", tx.Commit()
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM finder_mcp_oauth_codes WHERE expires_at<=?`, now.Unix()); err != nil {
		return req, "", err
	}
	code := finderOAuthRandom("fmoz_", 32)
	result, err := tx.ExecContext(ctx, `INSERT INTO finder_mcp_oauth_codes
		(code_hash,user_id,client_id,redirect_uri,resource,challenge,scopes,expires_at)
		SELECT ?,?,?,?,?,?,?,? WHERE (SELECT count(*) FROM finder_mcp_oauth_codes WHERE user_id=?) < ?`,
		finderOAuthHash(code), owner, req.ClientID, req.RedirectURI, req.Resource, req.Challenge, scopes,
		now.Add(finderOAuthCodeLifetime).Unix(), owner, finderOAuthPendingLimit)
	if err = finderOAuthRequireChange(result, err, ErrFinderMCPOAuthLimit); err != nil {
		return req, "", err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE finder_mcp_oauth_clients SET expires_at=? WHERE id=?`,
		now.Add(finderOAuthClientLifetime).Unix(), req.ClientID); err != nil {
		return req, "", err
	}
	return req, code, tx.Commit()
}

func finderOAuthRandom(prefix string, size int) string {
	value := make([]byte, size)
	rand.Read(value)
	return prefix + base64.RawURLEncoding.EncodeToString(value)
}

func finderOAuthOpaque(value, prefix string, size int) bool {
	tail, ok := strings.CutPrefix(value, prefix)
	if !ok || len(tail) != base64.RawURLEncoding.EncodedLen(size) || strings.ContainsAny(tail, "\r\n") {
		return false
	}
	_, err := base64.RawURLEncoding.Strict().DecodeString(tail)
	return err == nil
}

func finderOAuthHash(value string) string {
	hash := sha256.Sum256([]byte(value))
	return hex.EncodeToString(hash[:])
}

func finderOAuthMissing(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrFinderMCPOAuthInvalid
	}
	return err
}

func finderOAuthRequireChange(result sql.Result, err, noChange error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return noChange
	}
	return err
}

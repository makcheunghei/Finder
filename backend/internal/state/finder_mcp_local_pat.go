package state

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	FinderMCPLocalPATPrefix = "fmpat_"
	finderMCPLocalPATBytes  = 32
)

var ErrFinderMCPLocalNotFound = errors.New("Finder MCP credential not found, expired or revoked")

// FinderMCPLocalGrant contains public metadata and the stable authorization
// identity. The token itself is returned only from IssueFinderMCPLocalPAT.
type FinderMCPLocalGrant struct {
	ID, Kind, ClientID, Name, ResourceURL string
	UserID                                uint64
	Scopes                                []string
	CreatedAt, ExpiresAt                  time.Time
}

func InitFinderMCPLocalPATStore(ctx context.Context) error {
	if sqlDb == nil {
		return errors.New("Finder state unavailable")
	}
	_, err := sqlDb.DB().ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS finder_mcp_local_pat (
	id TEXT PRIMARY KEY NOT NULL,
	owner TEXT NOT NULL REFERENCES users(user_id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	resource_url TEXT NOT NULL,
	scopes TEXT NOT NULL,
	token_hash BLOB NOT NULL UNIQUE CHECK(length(token_hash) = 32),
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL CHECK(expires_at > created_at)
);
CREATE INDEX IF NOT EXISTS finder_mcp_local_pat_owner
	ON finder_mcp_local_pat(owner, created_at DESC, id);`)
	return err
}

// IssueFinderMCPLocalPAT atomically persists the credential digest and its audit event.
func IssueFinderMCPLocalPAT(ctx context.Context, owner uint64, name, resourceURL string, scopes []string, lifetime time.Duration) (FinderMCPLocalGrant, string, error) {
	var empty FinderMCPLocalGrant
	id, err := uuid.NewRandom()
	if err != nil {
		return empty, "", err
	}
	var secret [finderMCPLocalPATBytes]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return empty, "", err
	}
	token := FinderMCPLocalPATPrefix + base64.RawURLEncoding.EncodeToString(secret[:])
	digest := sha256.Sum256([]byte(token))
	now := time.Now().UTC().Truncate(time.Second)
	grant := FinderMCPLocalGrant{
		ID: id.String(), Kind: "pat", ClientID: id.String(), UserID: owner,
		Name: name, ResourceURL: resourceURL, Scopes: scopes, CreatedAt: now, ExpiresAt: now.Add(lifetime),
	}
	ownerID := strconv.FormatUint(owner, 10)
	tx, err := sqlDb.DB().BeginTx(ctx, nil)
	if err != nil {
		return empty, "", err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO finder_mcp_local_pat
		(id, owner, name, resource_url, scopes, token_hash, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, grant.ID, ownerID, name, resourceURL,
		strings.Join(scopes, " "), digest[:], now.Unix(), grant.ExpiresAt.Unix())
	if err != nil {
		return empty, "", err
	}
	if _, err := tx.ExecContext(ctx, mcpAuditInsert, ownerID, grant.ID, "pat_issue", "", "", "created", "", now.Unix()); err != nil {
		return empty, "", err
	}
	if err := tx.Commit(); err != nil {
		return empty, "", err
	}
	return grant, token, nil
}

const finderMCPLocalPATSelect = `SELECT id, owner, name, resource_url, scopes, created_at, expires_at FROM finder_mcp_local_pat`

func readFinderMCPLocalPAT(row interface{ Scan(...any) error }) (FinderMCPLocalGrant, error) {
	var grant FinderMCPLocalGrant
	var owner, scopes string
	var created, expires int64
	if err := row.Scan(&grant.ID, &owner, &grant.Name, &grant.ResourceURL, &scopes, &created, &expires); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrFinderMCPLocalNotFound
		}
		return grant, err
	}
	var err error
	grant.UserID, err = strconv.ParseUint(owner, 10, 64)
	grant.Kind, grant.ClientID = "pat", grant.ID
	grant.Scopes = strings.Fields(scopes)
	grant.CreatedAt, grant.ExpiresAt = time.Unix(created, 0).UTC(), time.Unix(expires, 0).UTC()
	return grant, err
}

// LookupFinderMCPLocalPAT resolves a presented PAT. The caller must compare
// ResourceURL and recheck the current Finder account and ACL before acting.
func LookupFinderMCPLocalPAT(ctx context.Context, token string) (FinderMCPLocalGrant, error) {
	secret, ok := strings.CutPrefix(token, FinderMCPLocalPATPrefix)
	if !ok || len(secret) != base64.RawURLEncoding.EncodedLen(finderMCPLocalPATBytes) {
		return FinderMCPLocalGrant{}, ErrFinderMCPLocalNotFound
	}
	digest := sha256.Sum256([]byte(token))
	return readFinderMCPLocalPAT(sqlDb.DB().QueryRowContext(ctx, finderMCPLocalPATSelect+
		` WHERE token_hash=? AND expires_at>?`, digest[:], time.Now().Unix()))
}

// GetFinderMCPLocalPAT rechecks the original PAT grant for background work
// without retaining the bearer. The reference remains scoped to its owner.
func GetFinderMCPLocalPAT(ctx context.Context, owner uint64, id string) (FinderMCPLocalGrant, error) {
	return readFinderMCPLocalPAT(sqlDb.DB().QueryRowContext(ctx, finderMCPLocalPATSelect+
		` WHERE owner=? AND id=? AND expires_at>?`, strconv.FormatUint(owner, 10), id, time.Now().Unix()))
}

func ListFinderMCPLocalPATs(ctx context.Context, owner uint64) ([]FinderMCPLocalGrant, error) {
	rows, err := sqlDb.DB().QueryContext(ctx, finderMCPLocalPATSelect+
		` WHERE owner=? ORDER BY created_at DESC, id`, strconv.FormatUint(owner, 10))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	grants := []FinderMCPLocalGrant{}
	for rows.Next() {
		grant, err := readFinderMCPLocalPAT(rows)
		if err != nil {
			return nil, err
		}
		grants = append(grants, grant)
	}
	return grants, rows.Err()
}

func RevokeFinderMCPLocalPAT(ctx context.Context, owner uint64, id string) (bool, error) {
	tx, err := sqlDb.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	ownerID := strconv.FormatUint(owner, 10)
	result, err := tx.ExecContext(ctx, `DELETE FROM finder_mcp_local_pat WHERE owner=? AND id=?`, ownerID, id)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, mcpAuditInsert, ownerID, id, "pat_revoke", "", "", "revoked", "", time.Now().Unix()); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

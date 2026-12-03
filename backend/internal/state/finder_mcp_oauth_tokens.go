package state

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	FinderMCPOAuthAccessPrefix  = "fmoa_"
	FinderMCPOAuthRefreshPrefix = "fmor_"
	finderOAuthGrantPrefix      = "fmog_"
	finderOAuthAccessLifetime   = 15 * time.Minute
	finderOAuthGrantLifetime    = 14 * 24 * time.Hour
	finderOAuthGrantLimit       = 100
	finderOAuthRefreshLimit     = 4096
)

var ErrFinderMCPOAuthScope = errors.New("invalid Finder OAuth scope")

type FinderMCPOAuthGrant struct {
	ID, ClientID, ClientName, Resource    string
	UserID                                uint64
	Scopes                                []string
	CreatedAt, ExpiresAt, AccessExpiresAt time.Time
}

type FinderMCPOAuthTokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	UserID       uint64 `json:"-"`
	GrantID      string `json:"-"`
}

func ExchangeFinderMCPOAuthCode(ctx context.Context, client FinderMCPOAuthClient, code, redirect, resource, challenge string) (FinderMCPOAuthTokens, error) {
	var tokens FinderMCPOAuthTokens
	if !finderOAuthOpaque(code, "fmoz_", 32) {
		return tokens, ErrFinderMCPOAuthInvalid
	}
	tx, err := sqlDb.DB().BeginTx(ctx, nil)
	if err != nil {
		return tokens, err
	}
	defer tx.Rollback()

	now := time.Now()
	id := finderOAuthRandom(finderOAuthGrantPrefix, 24)
	hash := finderOAuthHash(code)
	var owner uint64
	var scopes string
	err = tx.QueryRowContext(ctx, `UPDATE finder_mcp_oauth_codes SET redeemed_grant_id=?
		WHERE code_hash=? AND resource=? AND client_id=? AND redirect_uri=? AND challenge=?
		AND expires_at>? AND redeemed_grant_id=''
		RETURNING user_id, scopes`, id, hash, resource, client.ID, redirect, challenge, now.Unix()).
		Scan(&owner, &scopes)
	if errors.Is(err, sql.ErrNoRows) {
		// A replay with the original verifier and bindings may indicate a
		// leaked code; revoke only the grant issued with that exact code.
		_, err = finderOAuthRevokeInTx(ctx, tx, `id IN
			(SELECT redeemed_grant_id FROM finder_mcp_oauth_codes WHERE code_hash=? AND resource=?
			AND client_id=? AND redirect_uri=? AND challenge=? AND expires_at>?)`,
			hash, resource, client.ID, redirect, challenge, now.Unix())
		if err != nil {
			return tokens, err
		}
		if err = tx.Commit(); err != nil {
			return tokens, err
		}
		return tokens, ErrFinderMCPOAuthInvalid
	}
	if err != nil {
		return tokens, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM finder_mcp_oauth_grants WHERE expires_at<=?`, now.Unix()); err != nil {
		return tokens, err
	}
	ownerID := strconv.FormatUint(owner, 10)
	accessExpiry := now.Add(finderOAuthAccessLifetime)
	grantExpiry := accessExpiry
	var generation uint64
	if client.Refresh {
		grantExpiry = now.Add(finderOAuthGrantLifetime)
		generation = 1
	}
	tokens = finderOAuthIssueTokens(id, owner, client.Refresh, scopes, now, accessExpiry)
	result, err := tx.ExecContext(ctx, `INSERT INTO finder_mcp_oauth_grants
		(id,user_id,client_id,resource,scopes,created_at,expires_at,access_hash,access_expires_at,generation)
		SELECT ?,?,?,?,?,?,?,?,?,? WHERE (SELECT count(*) FROM finder_mcp_oauth_grants WHERE user_id=?) < ?`,
		id, ownerID, client.ID, resource, scopes, now.Unix(), grantExpiry.Unix(),
		finderOAuthHash(tokens.AccessToken), accessExpiry.Unix(), generation, ownerID, finderOAuthGrantLimit)
	if err = finderOAuthRequireChange(result, err, ErrFinderMCPOAuthLimit); err != nil {
		return FinderMCPOAuthTokens{}, err
	}
	if client.Refresh {
		if err = finderOAuthStoreRefresh(ctx, tx, tokens); err != nil {
			return FinderMCPOAuthTokens{}, err
		}
	}
	return tokens, tx.Commit()
}

func RotateFinderMCPOAuthRefresh(ctx context.Context, clientID, token, resource string, requestedScopes []string) (FinderMCPOAuthTokens, error) {
	var tokens FinderMCPOAuthTokens
	if !finderOAuthOpaque(token, FinderMCPOAuthRefreshPrefix, 32) {
		return tokens, ErrFinderMCPOAuthInvalid
	}
	tx, err := sqlDb.DB().BeginTx(ctx, nil)
	if err != nil {
		return tokens, err
	}
	defer tx.Rollback()

	now := time.Now()
	var id, scopes string
	var generation, owner uint64
	var grantExpiry int64
	var used bool
	hash := finderOAuthHash(token)
	// Obtain the writer lock before reading the generation. A concurrent
	// rotation or revocation must complete before this request can evaluate it.
	err = tx.QueryRowContext(ctx, `UPDATE finder_mcp_oauth_refreshes SET used=used
		WHERE refresh_hash=? AND grant_id IN (SELECT id FROM finder_mcp_oauth_grants
			WHERE client_id=? AND resource=? AND expires_at>?)
		RETURNING grant_id, used`, hash, clientID, resource, now.Unix()).Scan(&id, &used)
	if err != nil {
		return tokens, finderOAuthMissing(err)
	}
	if used {
		if _, err = finderOAuthRevokeInTx(ctx, tx, `id=?`, id); err != nil {
			return tokens, err
		}
		if err = tx.Commit(); err != nil {
			return tokens, err
		}
		return tokens, ErrFinderMCPOAuthInvalid
	}
	err = tx.QueryRowContext(ctx, `SELECT user_id, generation, expires_at, scopes FROM finder_mcp_oauth_grants WHERE id=?`, id).
		Scan(&owner, &generation, &grantExpiry, &scopes)
	if err != nil {
		return tokens, err
	}
	if generation >= finderOAuthRefreshLimit {
		return tokens, ErrFinderMCPOAuthLimit
	}
	if len(requestedScopes) != 0 {
		allowed := strings.Fields(scopes)
		for _, scope := range requestedScopes {
			if !slices.Contains(allowed, scope) {
				return tokens, ErrFinderMCPOAuthScope
			}
		}
		scopes = strings.Join(requestedScopes, " ")
	}
	accessExpiry := time.Unix(min(now.Add(finderOAuthAccessLifetime).Unix(), grantExpiry), 0)
	tokens = finderOAuthIssueTokens(id, owner, true, scopes, now, accessExpiry)
	if _, err = tx.ExecContext(ctx, `UPDATE finder_mcp_oauth_refreshes SET used=1 WHERE refresh_hash=?`, hash); err != nil {
		return FinderMCPOAuthTokens{}, err
	}
	if err = finderOAuthStoreRefresh(ctx, tx, tokens); err != nil {
		return FinderMCPOAuthTokens{}, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE finder_mcp_oauth_grants SET generation=?, scopes=?,
		access_hash=?, access_expires_at=? WHERE id=?`,
		generation+1, scopes, finderOAuthHash(tokens.AccessToken), accessExpiry.Unix(), id)
	if err != nil {
		return FinderMCPOAuthTokens{}, err
	}
	return tokens, tx.Commit()
}

func finderOAuthIssueTokens(id string, owner uint64, refresh bool, scopes string, now, accessExpiry time.Time) FinderMCPOAuthTokens {
	tokens := FinderMCPOAuthTokens{
		AccessToken: finderOAuthRandom(FinderMCPOAuthAccessPrefix, 32), TokenType: "Bearer",
		ExpiresIn: accessExpiry.Unix() - now.Unix(), Scope: scopes, UserID: owner, GrantID: id,
	}
	if refresh {
		tokens.RefreshToken = finderOAuthRandom(FinderMCPOAuthRefreshPrefix, 32)
	}
	return tokens
}

func finderOAuthStoreRefresh(ctx context.Context, tx *sql.Tx, tokens FinderMCPOAuthTokens) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO finder_mcp_oauth_refreshes (refresh_hash,grant_id) VALUES (?,?)`,
		finderOAuthHash(tokens.RefreshToken), tokens.GrantID)
	return err
}

const finderOAuthGrantSelect = `SELECT g.id, g.user_id, g.client_id, c.name, g.resource, g.scopes,
	g.created_at, g.expires_at, g.access_expires_at FROM finder_mcp_oauth_grants g
	JOIN finder_mcp_oauth_clients c ON c.id=g.client_id`

type finderOAuthGrantRow interface {
	Scan(...any) error
}

func finderOAuthScanGrant(row finderOAuthGrantRow) (FinderMCPOAuthGrant, error) {
	var grant FinderMCPOAuthGrant
	var scopes string
	var createdAt, expiresAt, accessExpiresAt int64
	err := row.Scan(&grant.ID, &grant.UserID, &grant.ClientID, &grant.ClientName, &grant.Resource,
		&scopes, &createdAt, &expiresAt, &accessExpiresAt)
	if err != nil {
		return FinderMCPOAuthGrant{}, finderOAuthMissing(err)
	}
	grant.Scopes = strings.Fields(scopes)
	grant.CreatedAt = time.Unix(createdAt, 0).UTC()
	grant.ExpiresAt = time.Unix(expiresAt, 0).UTC()
	grant.AccessExpiresAt = time.Unix(accessExpiresAt, 0).UTC()
	return grant, nil
}

func LookupFinderMCPOAuthAccess(ctx context.Context, token, resource string) (FinderMCPOAuthGrant, error) {
	if !finderOAuthOpaque(token, FinderMCPOAuthAccessPrefix, 32) {
		return FinderMCPOAuthGrant{}, ErrFinderMCPOAuthInvalid
	}
	now := time.Now().Unix()
	return finderOAuthScanGrant(sqlDb.DB().QueryRowContext(ctx, finderOAuthGrantSelect+
		` WHERE g.access_hash=? AND g.resource=? AND g.access_expires_at>? AND g.expires_at>?`,
		finderOAuthHash(token), resource, now, now))
}

// LookupFinderMCPOAuthGrant is for work already accepted with a verified access
// token. The grant's stable ID survives access token rotation until expiry or revocation.
func LookupFinderMCPOAuthGrant(ctx context.Context, id, resource string) (FinderMCPOAuthGrant, error) {
	if !finderOAuthOpaque(id, finderOAuthGrantPrefix, 24) {
		return FinderMCPOAuthGrant{}, ErrFinderMCPOAuthInvalid
	}
	return finderOAuthScanGrant(sqlDb.DB().QueryRowContext(ctx, finderOAuthGrantSelect+
		` WHERE g.id=? AND g.resource=? AND g.expires_at>?`, id, resource, time.Now().Unix()))
}

func ListFinderMCPOAuthGrants(ctx context.Context, userID uint64) ([]FinderMCPOAuthGrant, error) {
	rows, err := sqlDb.DB().QueryContext(ctx, finderOAuthGrantSelect+
		` WHERE g.user_id=? AND g.expires_at>? ORDER BY g.created_at DESC, g.id`,
		strconv.FormatUint(userID, 10), time.Now().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	grants := make([]FinderMCPOAuthGrant, 0)
	for rows.Next() {
		grant, err := finderOAuthScanGrant(rows)
		if err != nil {
			return nil, err
		}
		grants = append(grants, grant)
	}
	return grants, rows.Err()
}

func RevokeFinderMCPOAuthGrant(ctx context.Context, userID uint64, id string) (bool, error) {
	if !finderOAuthOpaque(id, finderOAuthGrantPrefix, 24) {
		return false, nil
	}
	return finderOAuthRevoke(ctx, `id=? AND user_id=?`, id, strconv.FormatUint(userID, 10))
}

func RevokeFinderMCPOAuthToken(ctx context.Context, clientID, token, resource string) error {
	if finderOAuthOpaque(token, FinderMCPOAuthRefreshPrefix, 32) {
		_, err := finderOAuthRevoke(ctx, `client_id=? AND resource=? AND id IN
			(SELECT grant_id FROM finder_mcp_oauth_refreshes WHERE refresh_hash=?)`, clientID, resource, finderOAuthHash(token))
		return err
	}
	if finderOAuthOpaque(token, FinderMCPOAuthAccessPrefix, 32) {
		_, err := finderOAuthRevoke(ctx, `access_hash=? AND client_id=? AND resource=?`, finderOAuthHash(token), clientID, resource)
		return err
	}
	return nil
}

func finderOAuthRevoke(ctx context.Context, where string, args ...any) (bool, error) {
	tx, err := sqlDb.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	revoked, err := finderOAuthRevokeInTx(ctx, tx, where, args...)
	if err != nil || !revoked {
		return false, err
	}
	return true, tx.Commit()
}

// Callers supply a fixed SQL predicate identifying at most one grant.
func finderOAuthRevokeInTx(ctx context.Context, tx *sql.Tx, where string, args ...any) (bool, error) {
	var owner, clientID, id string
	err := tx.QueryRowContext(ctx, `DELETE FROM finder_mcp_oauth_grants WHERE `+where+`
		RETURNING user_id, client_id, id`, args...).Scan(&owner, &clientID, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, mcpAuditInsert, owner, clientID, "oauth_revoke", id, "", "revoked", "", time.Now().Unix())
	return err == nil, err
}

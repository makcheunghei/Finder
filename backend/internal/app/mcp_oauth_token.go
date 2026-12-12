package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"finder.local/backend/internal/store"
)

type mcpOAuthTokens struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token,omitempty"`
	Scope        string `json:"scope"`
}

func mcpPKCEChallenge(verifier string) (string, bool) {
	if len(verifier) < 43 || len(verifier) > 128 || strings.ContainsFunc(verifier, func(ch rune) bool {
		return !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.ContainsRune("-._~", ch))
	}) {
		return "", false
	}
	hash := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(hash[:]), true
}

func (a *App) mcpOAuthToken(w http.ResponseWriter, r *http.Request) {
	if !a.mcpOAuthStart(w, r, "token") {
		return
	}
	form, err := mcpOAuthForm(w, r)
	if err != nil {
		a.mcpOAuthFailure(w, err)
		return
	}
	if len(r.Header.Values("Authorization")) != 0 || form.Has("client_secret") || !mcpClientIDValid(form.Get("client_id")) {
		a.mcpOAuthFailure(w, mcpInvalidClient)
		return
	}
	if form.Get("resource") != a.cfg.MCP.ResourceURL {
		a.mcpOAuthFailure(w, mcpInvalidTarget)
		return
	}
	var tokens mcpOAuthTokens
	switch form.Get("grant_type") {
	case "authorization_code":
		tokens, err = a.mcpExchangeCode(r.Context(), form)
	case "refresh_token":
		tokens, err = a.mcpRotateRefresh(r.Context(), form)
	default:
		err = mcpUnsupportedType
	}
	if err != nil {
		a.mcpOAuthFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tokens)
}

func (a *App) mcpExchangeCode(ctx context.Context, form url.Values) (mcpOAuthTokens, error) {
	var tokens mcpOAuthTokens
	code := form.Get("code")
	challenge, ok := mcpPKCEChallenge(form.Get("code_verifier"))
	legacyCode := mcpOpaqueValid(code, "fmoz_")
	redirect := form.Get("redirect_uri")
	if !ok || !legacyCode && !mcpOpaqueValid(code, "fmcode_") || redirect == "" {
		return tokens, mcpInvalidGrant
	}
	clientID := form.Get("client_id")
	audience := a.cfg.MCP.ResourceURL
	key := digest([]byte(code))
	var missingLegacyCode bool
	err := store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		now := a.clock()
		var userID, scope, clientName string
		var canRefresh, admin bool
		var codeExpires int64
		err := tx.QueryRowContext(ctx, `SELECT k.user_id,k.scopes,c.name,c.can_refresh,u.admin,k.expires_at
FROM mcp_oauth_codes k JOIN mcp_oauth_clients c ON c.id=k.client_id JOIN users u ON u.id=k.user_id
WHERE k.digest=? AND k.client_id=? AND k.redirect_uri=? AND k.audience=? AND k.challenge=? AND k.expires_at>? AND u.change_required=0`,
			key, clientID, redirect, audience, challenge, now.Unix()).
			Scan(&userID, &scope, &clientName, &canRefresh, &admin, &codeExpires)
		if errors.Is(err, sql.ErrNoRows) {
			if !legacyCode {
				return mcpInvalidGrant
			}
			missingLegacyCode = true
			// Commit revocation before reporting invalid_grant to the client.
			_, err := tx.ExecContext(ctx, `UPDATE mcp_grants SET revoked_at=?
WHERE revoked_at IS NULL AND expires_at>? AND client_id=? AND audience=? AND id IN (
  SELECT grant_id FROM mcp_legacy_oauth_code_replays
  WHERE digest=? AND client_id=? AND redirect_uri=? AND audience=? AND challenge=? AND expires_at>?
)`, now.Unix(), now.Unix(), clientID, audience, key, clientID, redirect, audience, challenge, now.Unix())
			return err
		}
		if err != nil {
			return err
		}
		scopes, valid := mcpScopeSet(scope)
		if !valid || scopes["finder:admin"] && !admin {
			return mcpInvalidGrant
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM mcp_oauth_codes WHERE digest=?", key); err != nil {
			return err
		}
		grantID := mcpOpaque("fmg_")
		expires := now.Add(mcpAccessLife).Unix()
		if canRefresh {
			expires = now.Add(mcpRefreshLife).Unix()
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO mcp_grants(id,user_id,client_id,name,audience,scopes,created_at,expires_at)
VALUES(?,?,?,?,?,?,?,?)`, grantID, userID, clientID, clientName, a.cfg.MCP.ResourceURL, scope, now.Unix(), expires)
		if err != nil {
			return err
		}
		if legacyCode {
			if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_legacy_oauth_code_replays
(digest,grant_id,client_id,redirect_uri,audience,challenge,expires_at) VALUES(?,?,?,?,?,?,?)`,
				key, grantID, clientID, redirect, audience, challenge, codeExpires); err != nil {
				return err
			}
		}
		tokens, err = mcpIssueOAuthTokens(ctx, tx, grantID, scope, now, expires, canRefresh)
		return err
	})
	if err == nil && missingLegacyCode {
		err = mcpInvalidGrant
	}
	return tokens, err
}

func mcpIssueOAuthTokens(ctx context.Context, tx *sql.Tx, grantID, scope string, now time.Time, expires int64, refresh bool) (mcpOAuthTokens, error) {
	accessExpires := min(now.Add(mcpAccessLife).Unix(), expires)
	tokens := mcpOAuthTokens{
		AccessToken: mcpOpaque("fmac_"), TokenType: "Bearer", ExpiresIn: accessExpires - now.Unix(), Scope: scope,
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_credentials(digest,grant_id,kind,expires_at) VALUES(?,?,'access',?)`,
		digest([]byte(tokens.AccessToken)), grantID, accessExpires); err != nil {
		return mcpOAuthTokens{}, err
	}
	if refresh {
		tokens.RefreshToken = mcpOpaque("fmref_")
		if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_credentials(digest,grant_id,kind,expires_at) VALUES(?,?,'refresh',?)`,
			digest([]byte(tokens.RefreshToken)), grantID, expires); err != nil {
			return mcpOAuthTokens{}, err
		}
	}
	return tokens, nil
}

func (a *App) mcpRotateRefresh(ctx context.Context, form url.Values) (mcpOAuthTokens, error) {
	var tokens mcpOAuthTokens
	raw := form.Get("refresh_token")
	if !mcpRefreshTokenValid(raw) {
		return tokens, mcpInvalidGrant
	}
	var reused bool
	key := digest([]byte(raw))
	err := store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		now := a.clock()
		var grantID, scope string
		var expires int64
		var rotated sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT g.id,g.scopes,g.expires_at,c.rotated_at
FROM mcp_credentials c JOIN mcp_grants g ON g.id=c.grant_id JOIN users u ON u.id=g.user_id
WHERE c.digest=? AND c.kind='refresh' AND c.expires_at>? AND g.client_id=? AND g.audience=?
  AND g.expires_at>? AND g.revoked_at IS NULL AND u.change_required=0`,
			key, now.Unix(), form.Get("client_id"), a.cfg.MCP.ResourceURL, now.Unix()).
			Scan(&grantID, &scope, &expires, &rotated)
		if errors.Is(err, sql.ErrNoRows) {
			return mcpInvalidGrant
		}
		if err != nil {
			return err
		}
		if rotated.Valid {
			// Record reuse before returning invalid_grant. Returning the OAuth error
			// from this closure would roll back the revocation.
			reused = true
			_, err := tx.ExecContext(ctx, "UPDATE mcp_grants SET revoked_at=? WHERE id=?", now.Unix(), grantID)
			return err
		}
		if form.Has("scope") {
			scope, err = mcpNarrowScope(scope, form.Get("scope"))
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE mcp_grants SET scopes=? WHERE id=?", scope, grantID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE mcp_credentials SET rotated_at=? WHERE digest=?", now.Unix(), key); err != nil {
			return err
		}
		// Build17 grants used one current access digest. Native P4 access
		// tokens remain independent short-lived credentials.
		if _, err := tx.ExecContext(ctx, `DELETE FROM mcp_credentials
WHERE kind='access' AND (expires_at<=? OR (? AND grant_id=?))`,
			now.Unix(), mcpOpaqueBytes(grantID, "fmog_", 24), grantID); err != nil {
			return err
		}
		tokens, err = mcpIssueOAuthTokens(ctx, tx, grantID, scope, now, expires, true)
		return err
	})
	if err == nil && reused {
		err = mcpInvalidGrant
	}
	return tokens, err
}

func mcpNarrowScope(previous, requested string) (string, error) {
	current, _ := mcpScopeSet(previous)
	narrowed, valid := mcpScopeSet(requested)
	if !valid {
		return "", mcpInvalidScope
	}
	for scope := range narrowed {
		if !current[scope] {
			return "", mcpInvalidScope
		}
	}
	return strings.Join(mcpOrderedScopes(narrowed), " "), nil
}

func (a *App) mcpOAuthRevoke(w http.ResponseWriter, r *http.Request) {
	if !a.mcpOAuthStart(w, r, "revoke") {
		return
	}
	form, err := mcpOAuthForm(w, r)
	if err != nil {
		a.mcpOAuthFailure(w, err)
		return
	}
	clientID, raw := form.Get("client_id"), form.Get("token")
	if clientID == "" || raw == "" || form.Has("client_secret") || len(r.Header.Values("Authorization")) != 0 {
		a.mcpOAuthFailure(w, mcpInvalidRequest)
		return
	}
	if form.Has("resource") && form.Get("resource") != a.cfg.MCP.ResourceURL {
		a.mcpOAuthFailure(w, mcpInvalidTarget)
		return
	}
	kind := "access"
	if mcpRefreshTokenValid(raw) {
		kind = "refresh"
	} else if !mcpAccessTokenValid(raw) {
		w.WriteHeader(http.StatusOK)
		return
	}
	if !mcpClientIDValid(clientID) {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, err = a.db.Writer.ExecContext(r.Context(), `UPDATE mcp_grants SET revoked_at=?
WHERE client_id=? AND audience=? AND revoked_at IS NULL AND id IN (
  SELECT grant_id FROM mcp_credentials WHERE digest=? AND kind=?)`,
		a.clock().Unix(), clientID, a.cfg.MCP.ResourceURL, digest([]byte(raw)), kind)
	if err != nil {
		a.mcpOAuthFailure(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

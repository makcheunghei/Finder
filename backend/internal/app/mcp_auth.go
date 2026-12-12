package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"strings"

	"finder.local/backend/internal/policy"
)

type mcpGrant struct {
	ID     string
	Actor  policy.Principal
	Scopes map[string]bool
}

var mcpScopeOrder = []string{
	"finder:read", "finder:create", "finder:modify", "finder:delete", "finder:download",
	"finder:share", "finder:revoke", "finder:purge", "finder:admin",
}

func mcpScopeSet(value string) (map[string]bool, bool) {
	scopes := make(map[string]bool)
	for _, scope := range strings.Fields(value) {
		if !slices.Contains(mcpScopeOrder, scope) {
			return nil, false
		}
		scopes[scope] = true
	}
	return scopes, len(scopes) != 0
}

func mcpOrderedScopes(scopes map[string]bool) []string {
	ordered := make([]string, 0, len(scopes))
	for _, scope := range mcpScopeOrder {
		if scopes[scope] {
			ordered = append(ordered, scope)
		}
	}
	return ordered
}

func mcpOpaque(prefix string) string {
	var value [32]byte
	rand.Read(value[:])
	return prefix + base64.RawURLEncoding.EncodeToString(value[:])
}

func (a *App) mcpBearer(ctx context.Context, raw string) (mcpGrant, error) {
	if !a.cfg.MCP.Enabled {
		return mcpGrant{}, errUnauthorized
	}
	kind := "access"
	switch {
	case mcpOpaqueValid(raw, "fmpat_"):
		kind = "pat"
	case !mcpAccessTokenValid(raw):
		return mcpGrant{}, errUnauthorized
	}
	return a.mcpFindGrant(ctx, a.db.Reader, `JOIN mcp_credentials c ON c.grant_id=g.id`,
		`c.digest=? AND c.kind=? AND c.expires_at>?`, digest([]byte(raw)), kind, a.clock().Unix())
}

func mcpOpaqueValid(value, prefix string) bool {
	return mcpOpaqueBytes(value, prefix, 32)
}

func mcpOpaqueBytes(value, prefix string, size int) bool {
	encoded, ok := strings.CutPrefix(value, prefix)
	if !ok || len(encoded) != base64.RawURLEncoding.EncodedLen(size) {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	return err == nil && len(decoded) == size
}

func mcpAccessTokenValid(raw string) bool {
	return mcpOpaqueValid(raw, "fmac_") || mcpOpaqueValid(raw, "fmoa_")
}

func mcpRefreshTokenValid(raw string) bool {
	return mcpOpaqueValid(raw, "fmref_") || mcpOpaqueValid(raw, "fmor_")
}

func mcpClientIDValid(raw string) bool {
	return mcpOpaqueValid(raw, "fmcl_") || mcpOpaqueBytes(raw, "fmoc_", 24)
}

func (a *App) mcpCurrent(ctx context.Context, grantID string) (mcpGrant, error) {
	return a.mcpFindGrant(ctx, a.db.Reader, "", "g.id=?", grantID)
}

func (a *App) mcpCurrentTx(ctx context.Context, tx *sql.Tx, grantID string) (mcpGrant, error) {
	return a.mcpFindGrant(ctx, tx, "", "g.id=?", grantID)
}

type mcpQueryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (a *App) mcpFindGrant(ctx context.Context, db mcpQueryRower, join, where string, args ...any) (mcpGrant, error) {
	if !a.cfg.MCP.Enabled {
		return mcpGrant{}, errUnauthorized
	}
	var grant mcpGrant
	var scopes string
	err := db.QueryRowContext(ctx, `SELECT g.id,u.id,u.username,u.admin,g.scopes
FROM mcp_grants g JOIN users u ON u.id=g.user_id `+join+`
WHERE g.audience=? AND g.expires_at>? AND g.revoked_at IS NULL AND u.change_required=0 AND `+where,
		append([]any{a.cfg.MCP.ResourceURL, a.clock().Unix()}, args...)...).
		Scan(&grant.ID, &grant.Actor.UserID, &grant.Actor.Username, &grant.Actor.Admin, &scopes)
	if errors.Is(err, sql.ErrNoRows) {
		return mcpGrant{}, errUnauthorized
	}
	if err != nil {
		return mcpGrant{}, err
	}
	var valid bool
	grant.Scopes, valid = mcpScopeSet(scopes)
	if !valid {
		return mcpGrant{}, errors.New("invalid stored MCP grant scopes")
	}
	if !grant.Actor.Admin {
		delete(grant.Scopes, "finder:admin")
	}
	return grant, nil
}

func (a *App) mountMCPAuth(root, base *http.ServeMux) {
	if !a.cfg.MCP.Enabled {
		return
	}
	root.HandleFunc("GET "+mcpProtectedResource, a.mcpResourceMetadata)
	root.HandleFunc("GET "+mcpAuthMetadata, a.mcpIssuerMetadata)
	root.HandleFunc("POST "+mcpRegisterPath, a.mcpOAuthRegister)
	root.HandleFunc("GET "+mcpAuthorizePath, a.mcpOAuthAuthorize)
	root.HandleFunc("POST "+mcpAuthorizePath, a.mcpOAuthConsent)
	root.HandleFunc("POST "+mcpTokenPath, a.mcpOAuthToken)
	root.HandleFunc("POST "+mcpRevokePath, a.mcpOAuthRevoke)
	base.HandleFunc("GET /api/finder/mcp/tokens", a.mcpAccountList("pat", "tokens"))
	base.HandleFunc("POST /api/finder/mcp/tokens", a.mcpAccountIssue)
	base.HandleFunc("DELETE /api/finder/mcp/tokens/{id}", a.mcpAccountRevoke("pat"))
	base.HandleFunc("GET /api/finder/mcp/oauth-grants", a.mcpAccountList("oauth", "grants"))
	base.HandleFunc("DELETE /api/finder/mcp/oauth-grants/{id}", a.mcpAccountRevoke("oauth"))
}

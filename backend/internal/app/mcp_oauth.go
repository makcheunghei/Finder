package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"finder.local/backend/internal/store"
)

const (
	mcpAuthorizePath = "/mcp/oauth/authorize"
	mcpRegisterPath  = "/mcp/oauth/register"
	mcpTokenPath     = "/mcp/oauth/token"
	mcpRevokePath    = "/mcp/oauth/revoke"

	mcpUnapprovedClientLife = 24 * time.Hour
	mcpApprovedClientLife   = 30 * 24 * time.Hour
	mcpConsentLife          = 5 * time.Minute
	mcpCodeLife             = 2 * time.Minute
	mcpAccessLife           = 15 * time.Minute
	mcpRefreshLife          = 14 * 24 * time.Hour
)

type mcpOAuthError string

func (e mcpOAuthError) Error() string { return string(e) }

const (
	mcpInvalidRequest  mcpOAuthError = "invalid_request"
	mcpInvalidClient   mcpOAuthError = "invalid_client"
	mcpInvalidGrant    mcpOAuthError = "invalid_grant"
	mcpInvalidScope    mcpOAuthError = "invalid_scope"
	mcpInvalidTarget   mcpOAuthError = "invalid_target"
	mcpAccessDenied    mcpOAuthError = "access_denied"
	mcpUnsupportedType mcpOAuthError = "unsupported_grant_type"
)

func mcpPrivate(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func (a *App) mcpOAuthFailure(w http.ResponseWriter, err error) {
	var problem mcpOAuthError
	status := http.StatusBadRequest
	switch {
	case errors.As(err, &problem):
		if problem == mcpAccessDenied {
			status = http.StatusForbidden
		}
	case errors.Is(err, errUnauthorized):
		status, problem = http.StatusForbidden, mcpAccessDenied
	default:
		a.log.Printf("MCP OAuth storage: %v", err)
		status, problem = http.StatusServiceUnavailable, "temporarily_unavailable"
	}
	writeJSON(w, status, map[string]string{"error": string(problem)})
}

func (a *App) mcpResourceMetadata(w http.ResponseWriter, r *http.Request) {
	mcpPrivate(w)
	writeJSON(w, http.StatusOK, map[string]any{
		"resource": a.cfg.MCP.ResourceURL, "authorization_servers": []string{a.mcpIssuer()},
		// MCP clients use these values as the scopes to request on initial connection.
		"scopes_supported": []string{"finder:read"}, "bearer_methods_supported": []string{"header"}, "resource_name": a.cfg.Title,
	})
}

func (a *App) mcpIssuerMetadata(w http.ResponseWriter, r *http.Request) {
	mcpPrivate(w)
	issuer := a.mcpIssuer()
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer": issuer, "authorization_endpoint": issuer + mcpAuthorizePath, "token_endpoint": issuer + mcpTokenPath,
		"registration_endpoint": issuer + mcpRegisterPath, "revocation_endpoint": issuer + mcpRevokePath,
		"authorization_response_iss_parameter_supported": true, "response_types_supported": []string{"code"},
		"response_modes_supported": []string{"query"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported": []string{"none"}, "revocation_endpoint_auth_methods_supported": []string{"none"},
		"code_challenge_methods_supported": []string{"S256"}, "scopes_supported": mcpScopeOrder,
	})
}

func (a *App) mcpOAuthStart(w http.ResponseWriter, r *http.Request, action string) bool {
	mcpPrivate(w)
	if !a.limiter.allow("mcp-oauth:"+action+":"+a.clientIP(r), 100, time.Minute, a.clock()) {
		fail(w, http.StatusTooManyRequests, "too many OAuth requests")
		return false
	}
	return true
}

func mcpMediaType(r *http.Request, expected string) bool {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && media == expected
}

func mcpOAuthForm(w http.ResponseWriter, r *http.Request) (url.Values, error) {
	if !mcpMediaType(r, "application/x-www-form-urlencoded") || r.URL.RawQuery != "" {
		return nil, mcpInvalidRequest
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil || !mcpSingleValues(r.PostForm) {
		return nil, mcpInvalidRequest
	}
	return r.PostForm, nil
}

func mcpSingleValues(form url.Values) bool {
	for _, values := range form {
		if len(values) != 1 {
			return false
		}
	}
	return true
}

type mcpOAuthClient struct {
	ID          string   `json:"client_id"`
	Issued      int64    `json:"client_id_issued_at"`
	Name        string   `json:"client_name"`
	Redirects   []string `json:"redirect_uris"`
	GrantTypes  []string `json:"grant_types"`
	Responses   []string `json:"response_types"`
	TokenMethod string   `json:"token_endpoint_auth_method"`
}

func (a *App) mcpOAuthRegister(w http.ResponseWriter, r *http.Request) {
	if !a.mcpOAuthStart(w, r, "register") {
		return
	}
	var input *mcpOAuthClient
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.UseNumber()
	if !mcpMediaType(r, "application/json") || decoder.Decode(&input) != nil || input == nil || decoder.Decode(new(any)) != io.EOF {
		a.mcpOAuthFailure(w, mcpInvalidRequest)
		return
	}
	input.Name = strings.TrimSpace(input.Name)
	if input.Name == "" {
		input.Name = "OAuth client"
	}
	if input.TokenMethod == "" {
		input.TokenMethod = "none"
	}
	if input.GrantTypes == nil {
		input.GrantTypes = []string{"authorization_code"}
	}
	if input.Responses == nil {
		input.Responses = []string{"code"}
	}
	canRefresh := slices.Contains(input.GrantTypes, "refresh_token")
	if !mcpValidDisplayName(input.Name) || input.TokenMethod != "none" ||
		!slices.Equal(input.Responses, []string{"code"}) || !slices.Contains(input.GrantTypes, "authorization_code") ||
		(len(input.GrantTypes) != 1 && (len(input.GrantTypes) != 2 || !canRefresh)) {
		a.mcpOAuthFailure(w, mcpOAuthError("invalid_client_metadata"))
		return
	}
	if len(input.Redirects) == 0 || len(input.Redirects) > 5 {
		a.mcpOAuthFailure(w, mcpOAuthError("invalid_redirect_uri"))
		return
	}
	for _, redirect := range input.Redirects {
		if !mcpValidRedirect(redirect) {
			a.mcpOAuthFailure(w, mcpOAuthError("invalid_redirect_uri"))
			return
		}
	}
	redirects, err := json.Marshal(input.Redirects)
	if err != nil {
		a.mcpOAuthFailure(w, err)
		return
	}
	input.ID, input.Issued = mcpOpaque("fmcl_"), a.clock().Unix()
	ctx := r.Context()
	err = store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM mcp_oauth_clients
WHERE ((approved_at IS NULL AND created_at<=?) OR approved_at<=?)
  AND NOT EXISTS (SELECT 1 FROM mcp_grants WHERE client_id=mcp_oauth_clients.id)`,
			a.clock().Add(-mcpUnapprovedClientLife).Unix(), a.clock().Add(-mcpApprovedClientLife).Unix())
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO mcp_oauth_clients(id,name,redirects,can_refresh,created_at) VALUES(?,?,?,?,?)",
			input.ID, input.Name, string(redirects), canRefresh, input.Issued)
		return err
	})
	if err != nil {
		a.mcpOAuthFailure(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, input)
}

func mcpValidRedirect(raw string) bool {
	if len(raw) == 0 || len(raw) > 2048 || strings.ContainsAny(raw, "#\\ \t\r\n") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || !validOrigin(u) || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if _, err := url.ParseQuery(u.RawQuery); err != nil {
		return false
	}
	port := u.Port()
	if port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return false
		}
	}
	return u.Scheme == "https" || port != "" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")
}

func (a *App) mcpLoadClient(ctx context.Context, db mcpQueryRower, id string) (mcpOAuthClient, error) {
	var client mcpOAuthClient
	var redirects string
	now := a.clock()
	err := db.QueryRowContext(ctx, `SELECT id,name,redirects FROM mcp_oauth_clients c WHERE id=? AND (
  (approved_at IS NULL AND created_at>?) OR approved_at>? OR EXISTS (
    SELECT 1 FROM mcp_grants g WHERE g.client_id=c.id AND g.audience=? AND g.revoked_at IS NULL AND g.expires_at>?
  ))`, id, now.Add(-mcpUnapprovedClientLife).Unix(), now.Add(-mcpApprovedClientLife).Unix(), a.cfg.MCP.ResourceURL, now.Unix()).
		Scan(&client.ID, &client.Name, &redirects)
	if errors.Is(err, sql.ErrNoRows) {
		return client, mcpInvalidClient
	}
	if err != nil {
		return client, err
	}
	return client, json.Unmarshal([]byte(redirects), &client.Redirects)
}

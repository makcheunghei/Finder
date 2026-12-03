package web

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/gtsteffaniak/filebrowser/backend/internal/auth"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	findererrors "github.com/gtsteffaniak/filebrowser/backend/internal/errors"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

const mcpMaxTokenBytes = 8192

var (
	mcpBearerPattern = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
	mcpIntrospector  = &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
)

type mcpAccountGrant struct {
	Subject     string                           `json:"subject"`
	ClientID    string                           `json:"client_id"`
	UserID      uint64                           `json:"finder_user_id"`
	Permissions map[MCPScope]map[string][]string `json:"permissions"`
}

type mcpAudience []string

func (a *mcpAudience) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		var value string
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
		*a = []string{value}
		return nil
	}
	return json.Unmarshal(data, (*[]string)(a))
}

type mcpTokenInfo struct {
	Active    bool        `json:"active"`
	Expires   int64       `json:"exp"`
	NotBefore int64       `json:"nbf"`
	Issuer    string      `json:"iss"`
	Audience  mcpAudience `json:"aud"`
	Subject   string      `json:"sub"`
	ClientID  string      `json:"client_id"`
	Scope     string      `json:"scope"`
	TokenType string      `json:"token_type"`
	TokenUse  string      `json:"token_use"`
	Type      string      `json:"typ"`
}

type mcpGrantReference struct {
	Token  string `json:"token,omitempty"`
	Owner  uint64 `json:"owner"`
	Policy string `json:"policy"`
	Kind   string `json:"kind,omitempty"`
	ID     string `json:"id,omitempty"`
}

func mcpReadPrivateFile(name string, limit int64) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("invalid Finder MCP configuration file")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, errors.New("invalid Finder MCP configuration file")
	}
	return b, nil
}

func mcpLoadGrants(name string) ([]mcpAccountGrant, error) {
	data, err := mcpReadPrivateFile(name, 1024*1024)
	if err != nil {
		return nil, err
	}
	if !jsontext.Value(data).IsValid() {
		return nil, errors.New("invalid Finder MCP grants JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var grants []mcpAccountGrant
	if err := decoder.Decode(&grants); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF || grants == nil {
		return nil, errors.New("Finder MCP grants must be a JSON array")
	}
	type identity struct{ subject, client string }
	seen := make(map[identity]bool, len(grants))
	for _, grant := range grants {
		id := identity{grant.Subject, grant.ClientID}
		if id.subject == "" || id.client == "" || grant.UserID == 0 || seen[id] || len(grant.Permissions) == 0 {
			return nil, errors.New("invalid or duplicate Finder MCP grant")
		}
		seen[id] = true
		for scope, sources := range grant.Permissions {
			if !slices.Contains(mcpScopes, scope) || len(sources) == 0 {
				return nil, errors.New("invalid Finder MCP scope")
			}
			for source, prefixes := range sources {
				if source == "" || len(prefixes) == 0 {
					return nil, errors.New("invalid Finder MCP source grant")
				}
				for _, prefix := range prefixes {
					if !mcpValidPath(prefix) {
						return nil, errors.New("invalid Finder MCP path prefix")
					}
				}
				slices.Sort(prefixes)
				sources[source] = slices.Compact(prefixes)
			}
		}
	}
	return grants, nil
}

func mcpKey(purpose string) []byte {
	if settings.Config.Auth.Key == "" {
		return nil
	}
	mac := hmac.New(sha256.New, []byte(settings.Config.Auth.Key))
	mac.Write([]byte("finder-mcp/" + purpose))
	return mac.Sum(nil)
}

func mcpCipher(purpose string) (cipher.AEAD, error) {
	block, err := aes.NewCipher(mcpKey(purpose))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func mcpAuthUnavailable() *MCPError {
	return &MCPError{Code: "AUTH_UNAVAILABLE", Message: "Finder authorization is temporarily unavailable.", Retryable: true, NextAction: "retry"}
}

func mcpInspectToken(ctx context.Context, config settings.MCP, token string) (mcpTokenInfo, *MCPError) {
	var info mcpTokenInfo
	secret, err := mcpReadPrivateFile(config.IntrospectionSecretFile, 8192)
	if err != nil || strings.TrimSpace(string(secret)) == "" {
		return info, mcpAuthUnavailable()
	}
	form := url.Values{"token": {token}, "token_type_hint": {"access_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, config.IntrospectionURL, strings.NewReader(form.Encode()))
	if err != nil {
		return info, mcpAuthUnavailable()
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	// OAuth client_secret_basic applies form encoding before HTTP Basic encoding.
	req.SetBasicAuth(url.QueryEscape(config.IntrospectionClientID), url.QueryEscape(strings.TrimSpace(string(secret))))
	resp, err := mcpIntrospector.Do(req)
	if err != nil {
		return info, mcpAuthUnavailable()
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || resp.StatusCode != http.StatusOK || len(data) > 65536 || mcpDecodeJSON(data, &info) != nil {
		return info, mcpAuthUnavailable()
	}
	now := time.Now().Unix()
	if !info.Active || info.Expires <= now || info.NotBefore > now || info.Issuer != config.Issuer ||
		!slices.Contains(info.Audience, config.ResourceURL) || info.Subject == "" || info.ClientID == "" ||
		(info.TokenType != "" && !strings.EqualFold(info.TokenType, "Bearer")) ||
		mcpIsRefreshType(info.TokenUse) || mcpIsRefreshType(info.Type) {
		return info, mcpPermissionDenied()
	}
	return info, nil
}

func mcpAuthenticate(ctx context.Context, token string) (*MCPPrincipal, *MCPError) {
	config := settings.Config.MCP
	if !config.Enabled || config.Validate() != nil ||
		token == "" || len(token) > mcpMaxTokenBytes || !mcpBearerPattern.MatchString(token) {
		return nil, mcpPermissionDenied()
	}
	if config.LocalAuthEnabled() {
		principal, failure := mcpAuthenticateLocal(ctx, config, token)
		if failure != nil {
			return nil, failure
		}
		return principal.withGrantReference(config, "")
	}
	return mcpAuthenticateExternal(ctx, config, token)
}

func mcpIsRefreshType(value string) bool {
	switch strings.ToLower(value) {
	case "refresh", "refresh_token", "refreshtoken":
		return true
	default:
		return false
	}
}

func mcpAuthenticateExternal(ctx context.Context, config settings.MCP, token string) (*MCPPrincipal, *MCPError) {
	if mcpFinderCredential(token) {
		return nil, mcpPermissionDenied()
	}
	info, failure := mcpInspectToken(ctx, config, token)
	if failure != nil {
		return nil, failure
	}
	grants, err := mcpLoadGrants(config.GrantsFile)
	if err != nil {
		return nil, mcpAuthUnavailable()
	}
	for _, grant := range grants {
		if grant.Subject != info.Subject || grant.ClientID != info.ClientID {
			continue
		}
		user, err := state.FinderMCPUser(grant.UserID)
		if err != nil || user.RequirePasswordChange {
			return nil, mcpPermissionDenied()
		}
		p := &MCPPrincipal{
			User: user, subject: info.Subject, clientID: info.ClientID, issuer: info.Issuer,
			expires: time.Unix(info.Expires, 0), key: mcpKey("cursor"),
			scopes: make(map[MCPScope]bool), paths: make(map[MCPScope]map[string][]string),
		}
		for _, part := range strings.Fields(info.Scope) {
			scope := MCPScope(part)
			if paths := grant.Permissions[scope]; len(paths) != 0 {
				p.scopes[scope], p.paths[scope] = true, paths
			}
		}
		return p.withGrantReference(config, token)
	}
	return nil, mcpPermissionDenied()
}

// Finder credentials must never be forwarded to an external OAuth server.
func mcpFinderCredential(token string) bool {
	if strings.HasPrefix(token, state.FinderMCPLocalPATPrefix) || strings.HasPrefix(token, state.FinderMCPOAuthAccessPrefix) ||
		strings.HasPrefix(token, state.FinderMCPOAuthRefreshPrefix) {
		return true
	}
	if _, _, found := state.HashedTokenOwner(token); found {
		return true
	}
	if strings.Count(token, ".") == 2 {
		var claims jwt.RegisteredClaims
		_, _, err := jwt.NewParser().ParseUnverified(token, &claims)
		return err == nil && claims.Issuer == auth.FB_ISSUER
	}
	return false
}

const (
	mcpLocalPAT   = "pat"
	mcpLocalOAuth = "oauth"
)

func mcpAuthenticateLocal(ctx context.Context, config settings.MCP, token string) (*MCPPrincipal, *MCPError) {
	switch {
	case strings.HasPrefix(token, state.FinderMCPLocalPATPrefix):
		grant, err := state.LookupFinderMCPLocalPAT(ctx, token)
		return mcpLocalPATPrincipal(config, grant, err)
	case strings.HasPrefix(token, state.FinderMCPOAuthAccessPrefix):
		grant, err := state.LookupFinderMCPOAuthAccess(ctx, token, config.ResourceURL)
		if err == nil && !time.Now().Before(grant.AccessExpiresAt) {
			return nil, mcpPermissionDenied()
		}
		return mcpLocalOAuthPrincipal(config, grant, err)
	default:
		return nil, mcpPermissionDenied()
	}
}

func mcpLocalPATPrincipal(config settings.MCP, grant state.FinderMCPLocalGrant, err error) (*MCPPrincipal, *MCPError) {
	if err != nil {
		return nil, mcpLocalLookupFailure(err, state.ErrFinderMCPLocalNotFound)
	}
	if grant.Kind != mcpLocalPAT || grant.ResourceURL != config.ResourceURL {
		return nil, mcpPermissionDenied()
	}
	return mcpNewLocalPrincipal(config, grant.UserID, mcpLocalPAT, grant.ID, grant.ClientID, grant.Scopes, grant.ExpiresAt)
}

func mcpLocalOAuthPrincipal(config settings.MCP, grant state.FinderMCPOAuthGrant, err error) (*MCPPrincipal, *MCPError) {
	if err != nil {
		return nil, mcpLocalLookupFailure(err, state.ErrFinderMCPOAuthInvalid)
	}
	if grant.Resource != config.ResourceURL {
		return nil, mcpPermissionDenied()
	}
	return mcpNewLocalPrincipal(config, grant.UserID, mcpLocalOAuth, grant.ID, grant.ClientID, grant.Scopes, grant.ExpiresAt)
}

func mcpLocalLookupFailure(err, notFound error) *MCPError {
	if errors.Is(err, notFound) {
		return mcpPermissionDenied()
	}
	return mcpAuthUnavailable()
}

func mcpNewLocalPrincipal(config settings.MCP, owner uint64, kind, grantID, clientID string, scopes []string, expiry time.Time) (*MCPPrincipal, *MCPError) {
	if settings.Config.Auth.Methods.NoAuth || owner == 0 || grantID == "" || clientID == "" || !time.Now().Before(expiry) {
		return nil, mcpPermissionDenied()
	}
	user, err := state.FinderMCPUser(owner)
	if err != nil {
		return nil, mcpLocalLookupFailure(err, findererrors.ErrNotExist)
	}
	if user.RequirePasswordChange || user.Username == "" || user.Username == users.AnonymousUserName {
		return nil, mcpPermissionDenied()
	}
	p := &MCPPrincipal{
		User: user, clientID: clientID, issuer: config.AuthorizationIssuer(), localKind: kind, localGrantID: grantID,
		expires: expiry, key: mcpKey("cursor"), scopes: make(map[MCPScope]bool), paths: make(map[MCPScope]map[string][]string),
	}
	// Root prefixes here are relative to the account's current source roots. All
	// operations still consult the account's source permissions and Finder ACLs.
	sources := make(map[string][]string, len(user.BackendScopes))
	for _, bound := range user.BackendScopes {
		if source := settings.Config.Server.SourceMap[bound.Path]; source != nil && !source.Config.Disabled {
			sources[source.Name] = []string{"/"}
		}
	}
	for _, name := range scopes {
		scope := MCPScope(name)
		if slices.Contains(mcpScopes, scope) {
			p.scopes[scope], p.paths[scope] = true, sources
		}
	}
	if len(p.scopes) == 0 {
		return nil, mcpPermissionDenied()
	}
	return p, nil
}

func (p *MCPPrincipal) withGrantReference(config settings.MCP, legacyToken string) (*MCPPrincipal, *MCPError) {
	aead, err := mcpCipher("grant-reference")
	if err != nil {
		return nil, mcpAuthUnavailable()
	}
	grant := mcpGrantReference{Owner: p.User.ID, Policy: p.JobGrantBinding(), Kind: p.localKind, ID: p.localGrantID, Token: legacyToken}
	payload, err := json.Marshal(grant)
	if err != nil {
		return nil, mcpAuthUnavailable()
	}
	p.ref = base64.RawURLEncoding.EncodeToString(aead.Seal(nil, nil, payload, []byte(config.ResourceURL)))
	return p, nil
}

// JobGrantBinding identifies the original grant across token rotations.
func (p *MCPPrincipal) JobGrantBinding() string {
	if p.localGrantID != "" {
		return p.mcpGrantBinding()
	}
	return p.mcpGrantPolicy()
}

func (p *MCPPrincipal) mcpGrantPolicy() string {
	if p.localGrantID != "" {
		return mcpGrantDigest(p.mcpGrantBinding(), p.scopes)
	}
	return mcpGrantDigest(p.issuer, p.subject, p.clientID, p.User.ID, p.paths, p.scopes)
}

func (p *MCPPrincipal) mcpGrantBinding() string {
	if p.localGrantID != "" {
		return mcpGrantDigest(p.issuer, p.localKind, p.localGrantID, p.clientID, p.User.ID)
	}
	return mcpGrantDigest(p.issuer, p.subject, p.clientID, p.User.ID)
}

func mcpGrantDigest(fields ...any) string {
	payload, _ := json.Marshal(fields)
	sum := sha256.Sum256(payload)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (p *MCPPrincipal) PublicOrigin() string {
	u, err := url.Parse(settings.Config.MCP.ResourceURL)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func (p *MCPPrincipal) Reauthorize(ctx context.Context) (*MCPPrincipal, *MCPError) {
	return ReauthorizeMCPGrant(ctx, p.User.ID, p.ref)
}

// ReauthorizeMCPGrant verifies the original grant at use time after a disconnect
// or restart. References are encrypted, server-internal credentials.
func ReauthorizeMCPGrant(ctx context.Context, owner uint64, ref string) (*MCPPrincipal, *MCPError) {
	grant, failure := mcpDecodeGrantRef(owner, ref)
	if failure != nil {
		return nil, failure
	}
	config := settings.Config.MCP
	var fresh *MCPPrincipal
	switch grant.Kind {
	case mcpLocalPAT:
		pat, err := state.GetFinderMCPLocalPAT(ctx, owner, grant.ID)
		fresh, failure = mcpLocalPATPrincipal(config, pat, err)
	case mcpLocalOAuth:
		oauth, err := state.LookupFinderMCPOAuthGrant(ctx, grant.ID, config.ResourceURL)
		fresh, failure = mcpLocalOAuthPrincipal(config, oauth, err)
	default:
		fresh, failure = mcpAuthenticate(ctx, grant.Token)
	}
	if failure != nil {
		return nil, failure
	}
	if fresh.User.ID != owner || fresh.JobGrantBinding() != grant.Policy {
		return nil, mcpPermissionDenied()
	}
	fresh.ref = ref
	return fresh, nil
}

// MCPGrantRefKey validates the encrypted reference without using the network.
// The key can be compared even after the access token in the reference expires.
func MCPGrantRefKey(owner uint64, ref string) (string, error) {
	grant, failure := mcpDecodeGrantRef(owner, ref)
	if failure != nil {
		return "", failure
	}
	return grant.Policy, nil
}

func mcpDecodeGrantRef(owner uint64, ref string) (mcpGrantReference, *MCPError) {
	var grant mcpGrantReference
	config := settings.Config.MCP
	if !config.Enabled || config.Validate() != nil || ref == "" || len(ref) > 16384 {
		return grant, mcpPermissionDenied()
	}
	payload, err := base64.RawURLEncoding.Strict().DecodeString(ref)
	if err != nil {
		return grant, mcpPermissionDenied()
	}
	aead, err := mcpCipher("grant-reference")
	if err != nil {
		return grant, mcpAuthUnavailable()
	}
	payload, err = aead.Open(nil, nil, payload, []byte(config.ResourceURL))
	if err != nil || json.Unmarshal(payload, &grant) != nil || grant.Owner != owner || grant.Policy == "" {
		return mcpGrantReference{}, mcpPermissionDenied()
	}
	if config.LocalAuthEnabled() {
		if grant.Token != "" || grant.ID == "" || grant.Kind != mcpLocalPAT && grant.Kind != mcpLocalOAuth {
			return mcpGrantReference{}, mcpPermissionDenied()
		}
	} else if grant.Token == "" || grant.Kind != "" || grant.ID != "" {
		return mcpGrantReference{}, mcpPermissionDenied()
	}
	return grant, nil
}

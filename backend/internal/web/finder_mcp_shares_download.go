package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

const (
	finderDownloadDefaultTTL = int64(5 * 60)
	finderDownloadMaxTTL     = int64(15 * 60)
	finderDownloadRoute      = "/mcp/download"
)

type finderMCPDownloadArgs struct {
	Source    string `json:"source"`
	Path      string `json:"path"`
	ExpiresIn *int64 `json:"expires_in"`
}

type finderMCPDownloadClaim struct {
	Owner      uint64 `json:"owner"`
	Grant      string `json:"grant"`
	Source     string `json:"source"`
	Path       string `json:"path"`
	Generation string `json:"generation"`
	Expires    int64  `json:"expires"`
}

func init() {
	RegisterMCPTool(MCPTool{
		Name: "get_download_url", Description: "Issue a short-lived URL for one version of a single file.",
		Scopes: []MCPScope{MCPScopeRead, MCPScopeDownload},
		InputSchema: finderShareSchema(map[string]any{
			"source": finderShareString(), "path": finderShareString(), "request_id": finderShareString(),
			"expires_in": map[string]any{"type": "integer", "minimum": 1, "maximum": finderDownloadMaxTTL},
		}, "source", "path", "request_id"),
		OutputSchema: finderShareSchema(map[string]any{"url": finderShareString(), "expires_at": finderShareString()}, "url", "expires_at"),
		Authorize:    authorizeFinderDownload, ReplayAuthorize: authorizeFinderDownloadReplay, Handler: issueFinderDownload,
	})
	RegisterMCPPublicRoutes(func(router *http.ServeMux) {
		router.HandleFunc("GET "+finderDownloadRoute, redeemFinderDownload)
	})
}

func authorizeFinderDownload(_ context.Context, p *MCPPrincipal, raw json.RawMessage) *MCPError {
	var args finderMCPDownloadArgs
	if json.Unmarshal(raw, &args) != nil {
		return mcpInvalidArguments()
	}
	if args.Path == "/" {
		return finderShareInvalid("Select a single file inside the source.")
	}
	if args.ExpiresIn != nil && (*args.ExpiresIn < 1 || *args.ExpiresIn > finderDownloadMaxTTL) {
		return finderShareInvalid("The download must expire within 15 minutes.")
	}
	return requireFinderDownloadPath(p, args.Source, args.Path)
}

func requireFinderDownloadPath(p *MCPPrincipal, source, name string) *MCPError {
	if failure := p.RequirePath(MCPScopeRead, source, name); failure != nil {
		return failure
	}
	return p.RequirePath(MCPScopeDownload, source, name)
}

func sealFinderDownload(claim finderMCPDownloadClaim) (string, error) {
	aead, err := mcpCipher("file-download")
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claim)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(aead.Seal(nil, nil, payload, []byte(settings.Config.MCP.ResourceURL))), nil
}

func openFinderDownload(token string) (finderMCPDownloadClaim, bool) {
	var claim finderMCPDownloadClaim
	if token == "" || len(token) > 32768 {
		return claim, false
	}
	bytes, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil {
		return claim, false
	}
	aead, err := mcpCipher("file-download")
	if err != nil {
		return claim, false
	}
	payload, err := aead.Open(nil, nil, bytes, []byte(settings.Config.MCP.ResourceURL))
	if err != nil || json.Unmarshal(payload, &claim) != nil {
		return finderMCPDownloadClaim{}, false
	}
	return claim, claim.Owner != 0 && claim.Grant != "" && claim.Source != "" && claim.Generation != "" &&
		claim.Path != "/" && mcpValidPath(claim.Path)
}

func issueFinderDownload(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	if failure := authorizeFinderDownload(ctx, p, raw); failure != nil {
		return MCPToolResult{}, failure
	}
	var args finderMCPDownloadArgs
	if json.Unmarshal(raw, &args) != nil {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	file, failure := finderMCPOpenFile(p, MCPScopeDownload, args.Source, args.Path)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	defer file.Close()
	includeHash := false
	generation, _, err := finderMCPFileVersion(ctx, file, &includeHash)
	if err != nil {
		return MCPToolResult{}, finderMCPFileError(err)
	}
	ttl := finderDownloadDefaultTTL
	if args.ExpiresIn != nil {
		ttl = *args.ExpiresIn
	}
	expires := time.Now().Add(time.Duration(ttl) * time.Second)
	if !p.expires.IsZero() && p.expires.Before(expires) {
		expires = p.expires
	}
	claim := finderMCPDownloadClaim{Owner: p.User.ID, Grant: p.GrantRef(), Source: args.Source, Path: args.Path, Generation: generation, Expires: expires.Unix()}
	if claim.Grant == "" || claim.Expires <= time.Now().Unix() {
		return MCPToolResult{}, mcpPermissionDenied()
	}
	token, err := sealFinderDownload(claim)
	if err != nil {
		return MCPToolResult{}, mcpInternalError()
	}
	origin := p.PublicOrigin()
	if origin == "" {
		return MCPToolResult{}, mcpInternalError()
	}
	link := origin + finderDownloadRoute + "?token=" + token
	return MCPToolResult{StructuredContent: map[string]any{
		"url": link, "expires_at": expires.UTC().Truncate(time.Second).Format(time.RFC3339),
	}}, nil
}

func authorizeFinderDownloadReplay(ctx context.Context, p *MCPPrincipal, raw json.RawMessage, result MCPToolResult) *MCPError {
	if result.IsError {
		return authorizeFinderDownload(ctx, p, raw)
	}
	link, _ := result.StructuredContent["url"].(string)
	parsed, err := url.Parse(link)
	if err != nil {
		return mcpInternalError()
	}
	claim, ok := openFinderDownload(parsed.Query().Get("token"))
	if !ok || claim.Owner != p.User.ID {
		return mcpPermissionDenied()
	}
	original, failure := ReauthorizeMCPGrant(ctx, claim.Owner, claim.Grant)
	if failure != nil {
		return failure
	}
	return requireFinderDownloadPath(original, claim.Source, claim.Path)
}

func redeemFinderDownload(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	claim, ok := openFinderDownload(r.URL.Query().Get("token"))
	if !ok || claim.Expires <= time.Now().Unix() {
		http.NotFound(w, r)
		return
	}
	principal, failure := ReauthorizeMCPGrant(r.Context(), claim.Owner, claim.Grant)
	if failure != nil || requireFinderDownloadPath(principal, claim.Source, claim.Path) != nil {
		http.NotFound(w, r)
		return
	}
	file, failure := finderMCPOpenFile(principal, MCPScopeDownload, claim.Source, claim.Path)
	if failure != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	reader := &finderDownloadReader{ctx: r.Context(), file: file, version: claim.Generation, expires: claim.Expires}
	if reader.check() != nil {
		http.NotFound(w, r)
		return
	}
	name := path.Base(claim.Path)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	http.ServeContent(w, r, name, info.ModTime(), reader)
}

// ServeContent supports ranges without materializing a full file. Every read is
// checked before and after, and its bytes are withheld when a write intervenes.
type finderDownloadReader struct {
	ctx     context.Context
	file    *os.File
	version string
	expires int64
}

var errFinderDownloadUnavailable = errors.New("download unavailable")

func (r *finderDownloadReader) check() error {
	if r.ctx.Err() != nil || time.Now().Unix() >= r.expires {
		return errFinderDownloadUnavailable
	}
	includeHash := false
	generation, _, err := finderMCPFileVersion(r.ctx, r.file, &includeHash)
	if err != nil || generation != r.version {
		return errFinderDownloadUnavailable
	}
	return nil
}

func (r *finderDownloadReader) Read(buf []byte) (int, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	n, err := r.file.Read(buf)
	if checkErr := r.check(); checkErr != nil {
		return 0, checkErr
	}
	return n, err
}

func (r *finderDownloadReader) Seek(offset int64, whence int) (int64, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	return r.file.Seek(offset, whence)
}

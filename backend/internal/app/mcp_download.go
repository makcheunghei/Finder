package app

import (
	"context"
	"net/http"
	"net/url"
	"path"
	"time"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/preview"
)

const (
	mcpFileDownload = "mcp-file-download"
	mcpDownloadTool = "get_download_url"
)

type mcpDownloadClaims struct {
	mcpFileReference
	Expires int64
}

func (a *App) mountMCPDownload(root *http.ServeMux) {
	root.HandleFunc("/mcp/download", a.mcpServeDownload)
}

func (a *App) mcpGetDownloadURL(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	if err := mcpFileNeed(grant, mcpFileReadScope, mcpFileDownloadScope); err != nil {
		return nil, err
	}
	name, clientPath, err := mcpFilePathArgs(args)
	if err != nil {
		return nil, err
	}
	seconds, err := mcpFileNumber(args, "expires_in", 300, 1, 900)
	if err != nil {
		return nil, err
	}
	origin, err := a.mcpFileOrigin()
	if err != nil {
		return nil, err
	}
	target, err := a.mcpOpenFile(ctx, grant, name, clientPath, policy.View|policy.Download)
	if err != nil {
		return nil, err
	}
	defer target.File.Close()
	if !target.Metadata.Identity.Known() {
		return nil, mcpErr("UNSUPPORTED", "The source cannot identify the file generation")
	}
	if err := a.mcpConfirmFileRead(ctx, grant, name, target, policy.View|policy.Download,
		mcpFileReadScope, mcpFileDownloadScope); err != nil {
		return nil, err
	}
	if err := a.mcpCheckReservedSource(ctx, a.db.Reader, grant, args); err != nil {
		return nil, err
	}
	version := a.mcpFileVersion(name, target.Path, target.Metadata)
	expires := a.clock().Add(time.Duration(seconds) * time.Second)
	token, err := a.sealPreview(mcpFileDownload, mcpDownloadClaims{
		mcpFileReference: mcpFileReference{grant.ID, name, target.Path, version},
		Expires:          expires.Unix(),
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"url": origin + "/mcp/download?token=" + url.QueryEscape(token), "expires_at": expires.UTC().Format(time.RFC3339),
	}, nil
}

func (a *App) mcpReauthorizeDownload(ctx context.Context, grant mcpGrant, args map[string]any) error {
	if err := mcpFileNeed(grant, mcpFileReadScope, mcpFileDownloadScope); err != nil {
		return err
	}
	name, clientPath, err := mcpFilePathArgs(args)
	if err != nil {
		return err
	}
	id, _ := args["request_id"].(string)
	var requestDigest, sealed []byte
	err = a.db.Reader.QueryRowContext(ctx, `SELECT digest,result FROM finder_mcp_requests
WHERE owner=? AND grant_id=? AND request_id=? AND tool=?`, grant.Actor.UserID, grant.ID, id, mcpDownloadTool).
		Scan(&requestDigest, &sealed)
	if err != nil {
		return err
	}
	if len(sealed) == 0 {
		return nil // The transport refuses to replay an unfinished reservation.
	}
	record, err := a.mcpOpenRequestResult(grant.Actor.UserID, grant.ID, id, mcpDownloadTool, requestDigest, sealed)
	if err != nil {
		return err
	}
	link, _ := record["url"].(string)
	parsed, err := url.Parse(link)
	var claims mcpDownloadClaims
	if err != nil || !a.openPreview(mcpFileDownload, parsed.Query().Get("token"), &claims) ||
		claims.Grant != grant.ID || claims.Source != name {
		return mcpErr("UNAVAILABLE", "Finder could not verify the prior download result")
	}
	target, err := a.mcpOpenFile(ctx, grant, name, clientPath, policy.View|policy.Download)
	if err != nil {
		return err
	}
	defer target.File.Close()
	if target.Path != claims.Path || !target.Metadata.Identity.Known() ||
		a.mcpFileVersion(name, target.Path, target.Metadata) != claims.Version {
		return mcpErr("CONFLICT", "The file version changed")
	}
	// Replay retains the original expiration. Redemption enforces that deadline.
	return a.mcpConfirmFileRead(ctx, grant, name, target, policy.View|policy.Download, mcpFileReadScope, mcpFileDownloadScope)
}

func (a *App) mcpServeDownload(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		fail(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ctx, done, ok := a.mcp.begin(r.Context())
	if !ok {
		fail(w, http.StatusServiceUnavailable, "download unavailable")
		return
	}
	defer done()
	var claims mcpDownloadClaims
	if !a.openPreview(mcpFileDownload, r.URL.Query().Get("token"), &claims) || claims.Expires <= a.clock().Unix() {
		fail(w, http.StatusNotFound, "download not found")
		return
	}
	grant, err := a.mcpCurrent(ctx, claims.Grant)
	if err != nil || mcpFileNeed(grant, mcpFileReadScope, mcpFileDownloadScope) != nil {
		fail(w, http.StatusNotFound, "download not found")
		return
	}
	target, err := a.mcpOpenReferencedFile(ctx, grant, claims.mcpFileReference, policy.View|policy.Download)
	if err != nil {
		fail(w, http.StatusNotFound, "download not found")
		return
	}
	defer target.File.Close()
	if a.mcpConfirmFileRead(ctx, grant, claims.Source, target, policy.View|policy.Download,
		mcpFileReadScope, mcpFileDownloadScope) != nil {
		fail(w, http.StatusNotFound, "download not found")
		return
	}
	name := path.Base(target.Path)
	preview.Serve(w, r, name, "application/octet-stream", preview.ETag(claims.Version, "mcp-download"),
		target.Metadata.Modified, target.File, target.Metadata.Size, true)
}

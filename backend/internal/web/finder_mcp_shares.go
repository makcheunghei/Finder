package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/internal/database/share"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/sharedefaults"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

const (
	finderShareUploadDefaultTTL = int64(24 * 60 * 60)
	finderShareUploadMaxTTL     = 7 * finderShareUploadDefaultTTL
	finderShareMaxUnixExpiry    = int64(253402300799) // Last RFC 3339 second in year 9999.
)

type finderMCPShareOptions struct {
	ExpiresIn     *int64  `json:"expires_in"`
	Password      *string `json:"password"`
	MaxDownloads  *int    `json:"max_downloads"`
	AllowUpload   *bool   `json:"allow_upload"`
	UploadOnly    *bool   `json:"upload_only"`
	MaxUploadSize *int64  `json:"max_upload_size"`
}

type finderMCPShareArgs struct {
	finderMCPShareOptions
	Source  string `json:"source"`
	Path    string `json:"path"`
	ShareID string `json:"share_id"`
}

type finderMCPShareQuery struct {
	Source string `json:"source"`
	Path   string `json:"path"`
	Limit  int    `json:"limit"`
	Cursor string `json:"cursor"`
}

func finderShareSchema(properties map[string]any, required ...string) map[string]any {
	return map[string]any{
		"type": "object", "properties": properties, "required": append([]string{}, required...), "additionalProperties": false,
	}
}

func finderShareString() map[string]any { return map[string]any{"type": "string"} }
func finderShareBool() map[string]any   { return map[string]any{"type": "boolean"} }
func finderShareNonnegative() map[string]any {
	return map[string]any{"type": "integer", "minimum": 0}
}

func finderShareInput(create bool) map[string]any {
	fields := map[string]any{
		"request_id": finderShareString(), "expires_in": finderShareNonnegative(),
		"password": finderShareString(), "max_downloads": finderShareNonnegative(),
		"allow_upload": finderShareBool(), "upload_only": finderShareBool(), "max_upload_size": finderShareNonnegative(),
	}
	if create {
		fields["source"], fields["path"] = finderShareString(), finderShareString()
		return finderShareSchema(fields, "request_id", "source", "path")
	}
	fields["share_id"] = finderShareString()
	return finderShareSchema(fields, "request_id", "share_id")
}

func finderShareOutput(create bool) map[string]any {
	fields := map[string]any{
		"share_id": finderShareString(), "source": finderShareString(), "path": finderShareString(),
		"expires_at":    map[string]any{"type": []string{"string", "null"}},
		"status":        map[string]any{"type": "string", "enum": []string{"active", "expired", "revoked"}},
		"max_downloads": finderShareNonnegative(), "allow_upload": finderShareBool(),
		"upload_only": finderShareBool(), "max_upload_size": finderShareNonnegative(),
	}
	required := []string{"share_id", "source", "path", "expires_at", "status", "max_downloads", "allow_upload", "upload_only", "max_upload_size"}
	if create {
		fields["url"] = finderShareString()
		required = append(required, "url")
	}
	return finderShareSchema(fields, required...)
}

func init() {
	shareScope := []MCPScope{MCPScopeShare}
	RegisterMCPTool(MCPTool{
		Name: "create_share", Description: "Create a Finder share for a file or directory.",
		Scopes: shareScope, InputSchema: finderShareInput(true), OutputSchema: finderShareOutput(true),
		Authorize: authorizeFinderShareCreate, ReplayAuthorize: authorizeFinderShareCreateReplay, Handler: createFinderShare,
	})
	RegisterMCPTool(MCPTool{
		Name: "list_shares", Description: "List shares you can manage, without public link credentials.",
		Scopes: shareScope, LocalAnyScopes: []MCPScope{MCPScopeRevoke, MCPScopeShare},
		Annotations: MCPToolAnnotations{ReadOnlyHint: true},
		InputSchema: finderShareSchema(map[string]any{
			"source": finderShareString(), "path": finderShareString(), "cursor": finderShareString(),
			"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 200},
		}),
		OutputSchema: finderShareSchema(map[string]any{
			"items": map[string]any{"type": "array", "items": finderShareOutput(false)}, "truncated": finderShareBool(),
			"next_cursor": map[string]any{"type": []string{"string", "null"}},
		}, "items", "truncated", "next_cursor"),
		Handler: listFinderShares,
	})
	RegisterMCPTool(MCPTool{
		Name: "update_share", Description: "Update the settings supplied for an existing Finder share.",
		Scopes: shareScope, Annotations: MCPToolAnnotations{DestructiveHint: true},
		InputSchema: finderShareInput(false), OutputSchema: finderShareOutput(false),
		Authorize: authorizeFinderShareUpdate, Handler: updateFinderShare,
	})
	RegisterMCPTool(MCPTool{
		Name: "revoke_share", Description: "Revoke the specified Finder share.",
		Scopes: shareScope, LocalScopes: []MCPScope{MCPScopeRevoke},
		Annotations:  MCPToolAnnotations{DestructiveHint: true, IdempotentHint: true},
		InputSchema:  finderShareSchema(map[string]any{"share_id": finderShareString(), "request_id": finderShareString()}, "share_id", "request_id"),
		OutputSchema: finderShareSchema(map[string]any{"share_id": finderShareString(), "revoked": finderShareBool()}, "share_id", "revoked"),
		Authorize:    authorizeFinderShareRevoke, Handler: revokeFinderShare,
	})
}

func finderShareNotFound() *MCPError {
	return &MCPError{Code: "NOT_FOUND", Message: "Finder share or target was not found.", NextAction: "check_path"}
}

func finderShareInvalid(message string) *MCPError {
	return &MCPError{Code: "INVALID_ARGUMENT", Message: message, NextAction: "correct_arguments"}
}

func finderShareID(hash string) string {
	mac := hmac.New(sha256.New, mcpKey("share-id"))
	mac.Write([]byte(hash))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func finderSharePath(p *MCPPrincipal, operation MCPScope, link share.Share) (source, name string, failure *MCPError) {
	if !link.UserCanEdit(p.User) {
		return "", "", finderShareNotFound()
	}
	source = link.GetSourceName()
	scope, err := p.User.GetScopeForSourceName(source)
	if err != nil {
		return "", "", mcpPermissionDenied()
	}
	scope, stored := path.Clean("/"+scope), path.Clean("/"+link.Path)
	if !mcpWithin(scope, stored) || stored == scope {
		return "", "", mcpPermissionDenied()
	}
	name = "/" + strings.TrimPrefix(strings.TrimPrefix(stored, scope), "/")
	return source, name, p.RequirePath(operation, source, name)
}

func lookupFinderShare(p *MCPPrincipal, operation MCPScope, id string) (state.ManagedShare, string, string, *MCPError) {
	var empty state.ManagedShare
	if err := p.RequireScopes(operation); err != nil {
		return empty, "", "", err
	}
	if len(id) != base64.RawURLEncoding.EncodedLen(sha256.Size) {
		return empty, "", "", finderShareNotFound()
	}
	links, err := state.ManageableShares(p.User.ID, p.User.Permissions.Admin)
	if err != nil {
		return empty, "", "", mcpInternalError()
	}
	for _, entry := range links {
		if hmac.Equal([]byte(id), []byte(finderShareID(entry.Hash))) {
			source, name, failure := finderSharePath(p, operation, entry.Share)
			return entry, source, name, failure
		}
	}
	return empty, "", "", finderShareNotFound()
}

func finderShareTarget(p *MCPPrincipal, source, name string) (stored string, info os.FileInfo, failure *MCPError) {
	if name == "/" {
		return "", nil, finderShareInvalid("Select a file or directory inside the source.")
	}
	idx, real, failure := p.mcpAuthorizedPath(MCPScopeShare, source, name)
	if failure != nil {
		return "", nil, failure
	}
	scope, err := p.User.GetScopeForSourceName(source)
	if err != nil {
		return "", nil, mcpPermissionDenied()
	}
	root, err := idx.GetRealPathForMutation(scope, scope)
	if err != nil {
		return "", nil, mcpPermissionDenied()
	}
	relative, err := filepath.Rel(root, real)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", nil, mcpPermissionDenied()
	}
	info, err = os.Stat(real)
	if err != nil || (!info.IsDir() && !info.Mode().IsRegular()) {
		return "", nil, finderShareNotFound()
	}
	if info.IsDir() {
		if failure := p.RequireSubtree(MCPScopeShare, source, name); failure != nil {
			return "", nil, failure
		}
	}
	return utils.JoinScopedIndexPath(scope, filepath.ToSlash(relative)), info, nil
}

func finderShareCanUpload(link share.Share) bool {
	return link.ShareType == "upload" || link.AllowCreate
}

func applyFinderShareOptions(link *share.Share, args finderMCPShareOptions, isDir, create bool, now int64) *MCPError {
	hadUpload := !create && finderShareCanUpload(*link)
	allow, only := finderShareCanUpload(*link), link.ShareType == "upload"
	if create {
		allow, only = false, false
	}
	if args.AllowUpload != nil {
		allow = *args.AllowUpload
		if allow && !hadUpload && args.UploadOnly == nil {
			only = true
		}
	}
	if args.UploadOnly != nil {
		only = *args.UploadOnly
	}
	if only && !allow || allow && !isDir {
		return finderShareInvalid("Upload options require an upload-enabled directory share.")
	}
	if args.MaxUploadSize != nil {
		link.MaxUploadSize = *args.MaxUploadSize
	}
	if link.MaxUploadSize < 0 || link.MaxUploadSize > 0 && !allow {
		return finderShareInvalid("A positive single-file limit requires uploads to be enabled.")
	}
	if args.MaxDownloads != nil {
		if *args.MaxDownloads < 0 {
			return finderShareInvalid("The download limit cannot be negative.")
		}
		link.DownloadsLimit = *args.MaxDownloads
	}
	if args.ExpiresIn != nil {
		ttl := *args.ExpiresIn
		if ttl < 0 || ttl > finderShareMaxUnixExpiry-now {
			return finderShareInvalid("The requested expiration is outside the supported range.")
		}
		link.Expire = 0
		if ttl > 0 {
			link.Expire = now + ttl
		}
	} else if allow && !hadUpload && link.Expire == 0 {
		link.Expire = now + finderShareUploadDefaultTTL
	}
	if allow && (link.Expire <= now || link.Expire-now > finderShareUploadMaxTTL) {
		return finderShareInvalid("An upload share must expire within seven days.")
	}
	if args.Password != nil && len(*args.Password) > 72 {
		return finderShareInvalid("The share password must be at most 72 bytes.")
	}
	if create || args.AllowUpload != nil || args.UploadOnly != nil {
		link.AllowCreate = allow
		if only {
			link.ShareType = "upload"
		} else if create || link.ShareType == "upload" {
			if link.ShareType == "upload" && !create {
				link.DisableDownload, link.DisableFileViewer = false, false
			}
			link.ShareType = "normal"
		}
	}
	if only {
		link.MCPManaged = true
		link.DisableDownload, link.DisableFileViewer = true, true
		link.AllowReplacements, link.AllowModify, link.AllowDelete, link.EnableOnlyOffice = false, false, false, false
	}
	return nil
}

func finderShareResult(link state.ManagedShare, source, name string) map[string]any {
	status := "active"
	var expiry any
	if link.Expire > 0 {
		expiry = time.Unix(link.Expire, 0).UTC().Format(time.RFC3339)
		if shareUploadExpired(link.Share) {
			status = "expired"
		}
	}
	if link.Revoked {
		status = "revoked"
	}
	return map[string]any{
		"share_id": finderShareID(link.Hash), "source": source, "path": name,
		"expires_at": expiry, "status": status, "max_downloads": link.DownloadsLimit,
		"allow_upload": finderShareCanUpload(link.Share), "upload_only": link.ShareType == "upload", "max_upload_size": link.MaxUploadSize,
	}
}

func finderShareOwner(p *MCPPrincipal, link share.Share) (*users.User, *MCPError) {
	if link.UserID == p.User.ID {
		return p.User, nil
	}
	owner, err := state.UserForShareOwner(link)
	if err != nil {
		return nil, mcpPermissionDenied()
	}
	return &owner, nil
}

func prepareFinderShare(p *MCPPrincipal, owner *users.User, args finderMCPShareArgs, link *share.Share, create bool) *MCPError {
	stored, info, failure := finderShareTarget(p, args.Source, args.Path)
	if failure != nil {
		return failure
	}
	if create {
		link.Path = stored
	}
	if failure := applyFinderShareOptions(link, args.finderMCPShareOptions, info.IsDir(), create, time.Now().Unix()); failure != nil {
		return failure
	}
	editable := share.EditableFromShare(link)
	if _, err := applyShareDefaultsPolicy(p.User, &editable, false); err != nil {
		return mcpPermissionDenied()
	}
	if link.UserID != owner.ID {
		return mcpPermissionDenied()
	}
	ownerScope, scopeErr := owner.GetScopeForSourceName(args.Source)
	if scopeErr != nil || !mcpWithin(path.Clean("/"+ownerScope), path.Clean("/"+link.Path)) {
		return mcpPermissionDenied()
	}
	perms, err := owner.FilePermsForSourceName(args.Source)
	if err != nil || !perms.View {
		return mcpPermissionDenied()
	}
	if finderShareCanUpload(*link) {
		if failure := p.RequireSubtree(MCPScopeCreate, args.Source, args.Path); failure != nil {
			return failure
		}
		if !perms.Create {
			return mcpPermissionDenied()
		}
	}
	// Clamp new links and policy transitions. Omitted settings on existing
	// shares must stay intact, including legacy presentation and limits.
	if create || args.AllowUpload != nil || args.UploadOnly != nil {
		share.ClampShareEditable(perms, &editable)
		link.FrontendShareInfo = editable.FrontendShareInfo
	}
	return nil
}

func newFinderShare(p *MCPPrincipal, args finderMCPShareArgs) (share.Share, *MCPError) {
	var link share.Share
	if failure := p.RequirePath(MCPScopeShare, args.Source, args.Path); failure != nil {
		return link, failure
	}
	source := settings.Config.Server.NameToSource[args.Source]
	if source == nil {
		return link, mcpPermissionDenied()
	}
	editable := share.ShareEditable{}
	if !p.User.Permissions.Admin {
		sharedefaults.ApplyDefaultsToEditable(&editable, state.GetShareDefaults())
	}
	editable.SourceName = args.Source
	editable.AllowDelete, editable.AllowModify, editable.AllowReplacements = false, false, false
	link = share.Share{
		ShareSettings: share.ShareSettings{FrontendShareInfo: editable.FrontendShareInfo, ShareLimits: editable.ShareLimits, MCPManaged: true},
		SourcePath:    source.Path, UserID: p.User.ID, Version: 1,
	}
	failure := prepareFinderShare(p, p.User, args, &link, true)
	return link, failure
}

func authorizeFinderShareCreate(_ context.Context, p *MCPPrincipal, raw json.RawMessage) *MCPError {
	var args finderMCPShareArgs
	if json.Unmarshal(raw, &args) != nil {
		return mcpInvalidArguments()
	}
	_, failure := newFinderShare(p, args)
	return failure
}

func authorizeFinderShareCreateReplay(ctx context.Context, p *MCPPrincipal, raw json.RawMessage, result MCPToolResult) *MCPError {
	if result.IsError {
		return authorizeFinderShareCreate(ctx, p, raw)
	}
	id, _ := result.StructuredContent["share_id"].(string)
	link, _, _, failure := lookupFinderShare(p, MCPScopeShare, id)
	if failure == nil && link.Revoked {
		return finderShareNotFound()
	}
	return failure
}

func createFinderShare(_ context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	var args finderMCPShareArgs
	if json.Unmarshal(raw, &args) != nil {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	link, failure := newFinderShare(p, args)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	origin, err := url.Parse(p.PublicOrigin())
	if err != nil || origin.Host == "" {
		return MCPToolResult{}, mcpInternalError()
	}
	link.Hash, err = generateShortUUID()
	if err != nil {
		return MCPToolResult{}, mcpInternalError()
	}
	hash, _, err := sharePasswordFromRequest(args.Password)
	if err != nil {
		return MCPToolResult{}, mcpInternalError()
	}
	link.PasswordHash, link.FrontendShareInfo.HasPassword = string(hash), len(hash) != 0
	if err := state.CreateShare(&link); err != nil {
		return MCPToolResult{}, mcpInternalError()
	}
	_, name, failure := finderSharePath(p, MCPScopeShare, link)
	if failure != nil {
		// The target was authorized before creation. Return the requested
		// logical path if access changed while the recorded result was written.
		name = args.Path
	}
	result := finderShareResult(state.ManagedShare{Share: link}, args.Source, name)
	result["url"] = share.PublicShareURL(origin.Host, origin.Scheme, link.Hash, false, link.HasPassword())
	return MCPToolResult{StructuredContent: result}, nil
}

func listFinderShares(_ context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	var query finderMCPShareQuery
	if json.Unmarshal(raw, &query) != nil || query.Limit < 0 || query.Limit > 200 {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	if query.Path != "" && !mcpValidPath(query.Path) {
		return MCPToolResult{}, &MCPError{Code: "PATH_INVALID", Message: "Use a canonical Finder path.", NextAction: "check_path"}
	}
	operation := MCPScopeShare
	if p.localGrantID != "" && !p.scopes[MCPScopeShare] {
		operation = MCPScopeRevoke
	}
	if err := p.RequireScopes(operation); err != nil {
		return MCPToolResult{}, err
	}
	links, err := state.ManageableShares(p.User.ID, p.User.Permissions.Admin)
	if err != nil {
		return MCPToolResult{}, mcpInternalError()
	}
	sort.Slice(links, func(i, j int) bool { return links[i].Hash < links[j].Hash })
	items := make([]map[string]any, 0)
	for _, entry := range links {
		source, name, fail := finderSharePath(p, operation, entry.Share)
		if fail != nil || query.Source != "" && query.Source != source || query.Path != "" && query.Path != name {
			continue
		}
		items = append(items, finderShareResult(entry, source, name))
	}
	serialized, err := json.Marshal(items)
	if err != nil {
		return MCPToolResult{}, mcpInternalError()
	}
	sum := sha256.Sum256(serialized)
	snapshot := base64.RawURLEncoding.EncodeToString(sum[:])
	cursor := query.Cursor
	query.Cursor = ""
	if query.Limit == 0 {
		query.Limit = 50
	}
	offset, failure := p.DecodeCursor("list_shares", query, snapshot, cursor)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	if offset < 0 || offset > len(items) {
		return MCPToolResult{}, &MCPError{Code: "CURSOR_EXPIRED", Message: "The share list changed.", NextAction: "restart_listing"}
	}
	end := offset + query.Limit
	if end > len(items) {
		end = len(items)
	}
	var next *string
	if end < len(items) {
		next, failure = p.EncodeCursor("list_shares", query, snapshot, end)
		if failure != nil {
			return MCPToolResult{}, failure
		}
	}
	return MCPToolResult{StructuredContent: map[string]any{"items": items[offset:end], "truncated": next != nil, "next_cursor": next}}, nil
}

func finderShareRevokeScope(p *MCPPrincipal) MCPScope {
	if p.localGrantID != "" {
		return MCPScopeRevoke
	}
	return MCPScopeShare
}

func authorizeFinderShareRevoke(_ context.Context, p *MCPPrincipal, raw json.RawMessage) *MCPError {
	var args finderMCPShareArgs
	if json.Unmarshal(raw, &args) != nil {
		return mcpInvalidArguments()
	}
	_, _, _, failure := lookupFinderShare(p, finderShareRevokeScope(p), args.ShareID)
	return failure
}

func authorizeFinderShareUpdate(_ context.Context, p *MCPPrincipal, raw json.RawMessage) *MCPError {
	var args finderMCPShareArgs
	if json.Unmarshal(raw, &args) != nil {
		return mcpInvalidArguments()
	}
	link, source, name, failure := lookupFinderShare(p, MCPScopeShare, args.ShareID)
	if failure != nil {
		return failure
	}
	if link.Revoked {
		return finderShareNotFound()
	}
	args.Source, args.Path = source, name
	owner, failure := finderShareOwner(p, link.Share)
	if failure != nil {
		return failure
	}
	return prepareFinderShare(p, owner, args, &link.Share, false)
}

func finderShareWriteError(err error) *MCPError {
	if errors.Is(err, state.ErrShareUnavailable) {
		return finderShareNotFound()
	}
	var failure *MCPError
	if errors.As(err, &failure) {
		return failure
	}
	return mcpInternalError()
}

func updateFinderShare(_ context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	var args finderMCPShareArgs
	if json.Unmarshal(raw, &args) != nil {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	initial, _, _, failure := lookupFinderShare(p, MCPScopeShare, args.ShareID)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	if initial.Revoked {
		return MCPToolResult{}, finderShareNotFound()
	}
	owner, failure := finderShareOwner(p, initial.Share)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	if args.Password != nil && len(*args.Password) > 72 {
		return MCPToolResult{}, finderShareInvalid("The share password must be at most 72 bytes.")
	}
	hash, _, err := sharePasswordFromRequest(args.Password)
	if err != nil {
		return MCPToolResult{}, mcpInternalError()
	}
	var result map[string]any
	err = state.UpdateManagedShare(initial.Hash, func(link *share.Share) error {
		source, name, failure := finderSharePath(p, MCPScopeShare, *link)
		if failure != nil {
			return failure
		}
		args.Source, args.Path = source, name
		if failure = prepareFinderShare(p, owner, args, link, false); failure != nil {
			return failure
		}
		if err := applySharePasswordUpdate(link, args.Password, string(hash)); err != nil {
			return err
		}
		link.FrontendShareInfo.HasPassword = link.HasPassword()
		result = finderShareResult(state.ManagedShare{Share: *link}, source, name)
		return nil
	})
	if err != nil {
		return MCPToolResult{}, finderShareWriteError(err)
	}
	return MCPToolResult{StructuredContent: result}, nil
}

func revokeFinderShare(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	var args finderMCPShareArgs
	if json.Unmarshal(raw, &args) != nil {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	operation := finderShareRevokeScope(p)
	entry, _, _, failure := lookupFinderShare(p, operation, args.ShareID)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	if operation == MCPScopeRevoke {
		p, failure = p.Reauthorize(ctx)
		if failure != nil {
			return MCPToolResult{}, failure
		}
	}
	err := state.RevokeManagedShare(entry.Hash, func(link share.Share) error {
		if _, _, failure := finderSharePath(p, operation, link); failure != nil {
			return failure
		}
		return nil
	})
	if err != nil {
		return MCPToolResult{}, finderShareWriteError(err)
	}
	return MCPToolResult{StructuredContent: map[string]any{"share_id": args.ShareID, "revoked": true}}, nil
}

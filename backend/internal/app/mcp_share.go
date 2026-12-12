package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"time"

	"finder.local/backend/internal/policy"
)

const (
	mcpShareScope  = "finder:share"
	mcpRevokeScope = "finder:revoke"
)

func (a *App) mcpShareTools() []mcpTool {
	options := func() map[string]any {
		return map[string]any{
			"expires_in": mcpFileInteger(0, 0), "password": mcpFileString(),
			"max_downloads": mcpFileInteger(0, 0), "max_upload_size": mcpFileInteger(0, 0),
			"allow_upload": mcpFileBool(), "upload_only": mcpFileBool(), "request_id": mcpFileUUID(),
		}
	}
	create, update := options(), options()
	create["source"], create["path"] = mcpFileString(), mcpFileString()
	update["share_id"] = mcpFileString()
	record := func(includeURL bool) map[string]any {
		properties := map[string]any{
			"share_id": mcpFileString(), "source": mcpFileString(), "path": mcpFileString(),
			"expires_at": mcpFileNullable("string"), "status": map[string]any{
				"type": "string", "enum": []string{"active", "expired", "revoked"},
			},
			"max_downloads": mcpFileInteger(0, 0), "max_upload_size": mcpFileInteger(0, 0),
			"allow_upload": mcpFileBool(), "upload_only": mcpFileBool(),
		}
		required := []string{"share_id", "source", "path", "expires_at", "status", "max_downloads",
			"max_upload_size", "allow_upload", "upload_only"}
		if includeURL {
			properties["url"] = map[string]any{"type": "string", "format": "uri"}
			required = append(required, "url")
		}
		return mcpObject(properties, required...)
	}
	return []mcpTool{
		{
			Name: "create_share", Description: "Create a Finder share and return its public URL.",
			Scopes: []string{mcpShareScope}, Mutating: true, Run: a.mcpCreateShare, Reauthorize: a.mcpReauthorizeCreateShare,
			InputSchema: mcpObject(create, "source", "path", "request_id"), OutputSchema: record(true),
		},
		{
			Name: "list_shares", Description: "List your Finder shares in the selected scope.",
			Scopes: []string{mcpShareScope, mcpRevokeScope}, Run: a.mcpListShares,
			InputSchema: mcpObject(map[string]any{"source": mcpFileString(), "path": mcpFileString(),
				"limit": mcpFileInteger(1, 200), "cursor": mcpFileString()}),
			OutputSchema: mcpObject(map[string]any{
				"items":     map[string]any{"type": "array", "items": record(false)},
				"truncated": mcpFileBool(), "next_cursor": mcpFileNullable("string"),
			}, "items", "truncated", "next_cursor"),
		},
		{
			Name: "update_share", Description: "Update the settings on one of your active Finder shares.",
			Scopes: []string{mcpShareScope}, Mutating: true, Run: a.mcpUpdateShare, Reauthorize: a.mcpReauthorizeUpdateShare,
			InputSchema: mcpObject(update, "share_id", "request_id"), OutputSchema: record(false),
		},
		{
			Name: "revoke_share", Description: "Revoke one of your Finder shares.",
			Scopes: []string{mcpRevokeScope}, Mutating: true, Run: a.mcpRevokeShare, Reauthorize: a.mcpReauthorizeRevokeShare,
			InputSchema: mcpObject(map[string]any{"share_id": mcpFileString(), "request_id": mcpFileUUID()},
				"share_id", "request_id"),
			OutputSchema: mcpObject(map[string]any{"share_id": mcpFileString(), "revoked": mcpFileBool()},
				"share_id", "revoked"),
		},
	}
}

func mcpParseSharePatch(args map[string]any) (sharePatch, error) {
	var patch sharePatch
	if value, ok := args["password"].(string); ok {
		patch.Password = &value
	}
	if value, ok := args["allow_upload"].(bool); ok {
		patch.AllowUpload = &value
	}
	if value, ok := args["upload_only"].(bool); ok {
		patch.UploadOnly = &value
	}
	for key, dest := range map[string]**int64{
		"max_downloads": &patch.MaxDownloads, "max_upload_size": &patch.MaxUploadSize,
	} {
		if _, ok := args[key]; ok {
			value, err := mcpFileNumber(args, key, 0, 0, math.MaxInt64)
			if err != nil {
				return patch, err
			}
			*dest = &value
		}
	}
	if _, ok := args["expires_in"]; ok {
		seconds, err := mcpFileNumber(args, "expires_in", 0, 0, math.MaxInt64/int64(time.Second))
		if err != nil {
			return patch, err
		}
		duration := time.Duration(seconds) * time.Second
		patch.ExpiresIn = &duration
	}
	return patch, nil
}

func (a *App) mcpCreateShare(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	name, clientPath, err := mcpFilePathArgs(args)
	if err != nil {
		return nil, err
	}
	origin, err := a.mcpFileOrigin()
	if err != nil {
		return nil, err
	}
	patch, err := mcpParseSharePatch(args)
	if err != nil {
		return nil, err
	}
	patch.Source, patch.Path = &name, &clientPath
	if patch.UploadOnly == nil {
		uploadOnly := false
		patch.UploadOnly = &uploadOnly
	}
	checkGrant := a.mcpShareAuthority(grant, mcpShareScope, "", 0)
	record, err := a.createShare(ctx, func(ctx context.Context, tx *sql.Tx) (policy.Principal, error) {
		who, err := checkGrant(ctx, tx)
		if err != nil {
			return who, err
		}
		live := grant
		live.Actor = who
		return who, a.mcpCheckReservedSource(ctx, tx, live, args)
	}, patch)
	if err != nil {
		return nil, mcpFileError(err)
	}
	result := mcpShareResult(record, "active")
	result["url"] = origin + a.cfg.BaseURL + "public/share/" + url.PathEscape(record.Hash) + "/"
	return result, nil
}

func (a *App) mcpUpdateShare(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	id, err := mcpFileRequired(args, "share_id")
	if err != nil {
		return nil, err
	}
	patch, err := mcpParseSharePatch(args)
	if err != nil {
		return nil, err
	}
	record, err := a.updateShare(ctx, a.mcpShareAuthority(grant, mcpShareScope, id, policy.View), id, patch)
	if err != nil {
		return nil, mcpFileError(err)
	}
	return mcpShareResult(record, "active"), nil
}

func (a *App) mcpRevokeShare(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	id, err := mcpFileRequired(args, "share_id")
	if err != nil {
		return nil, err
	}
	if err := a.revokeShare(ctx, a.mcpShareAuthority(grant, mcpRevokeScope, id, policy.View), id); err != nil {
		return nil, mcpFileError(err)
	}
	return map[string]any{"share_id": id, "revoked": true}, nil
}

func (a *App) mcpShareAuthority(snapshot mcpGrant, scope, id string, right policy.Action) shareAuthority {
	return func(ctx context.Context, tx *sql.Tx) (policy.Principal, error) {
		if err := mcpFileNeed(snapshot, scope); err != nil {
			return policy.Principal{}, err
		}
		grant, err := a.mcpCurrentTx(ctx, tx, snapshot.ID)
		if err != nil {
			return policy.Principal{}, err
		}
		if err := mcpFileNeed(grant, scope); err != nil {
			return policy.Principal{}, err
		}
		who, err := checkedShareOwner(ctx, tx, grant.Actor.UserID)
		if err != nil {
			return who, err
		}
		if id != "" {
			err = a.mcpCheckSharePath(ctx, tx, who, id, right, false)
		}
		return who, err
	}
}

func (a *App) mcpCheckSharePath(ctx context.Context, db shareUserReader, who policy.Principal, id string,
	right policy.Action, requireCurrentUploadRight bool) error {
	var name, canonical string
	var allowsUpload bool
	err := db.QueryRowContext(ctx, `SELECT source,path,
	coalesce(json_extract(share_settings,'$.allowUpload') = 1,0)
	OR coalesce(json_extract(share_settings,'$.shareType') = 'upload',0)
FROM shares WHERE hash=? AND user_id=?`, id, who.UserID).Scan(&name, &canonical, &allowsUpload)
	if errors.Is(err, sql.ErrNoRows) {
		return errNotFound
	}
	if err != nil {
		return err
	}
	acl, err := a.policy.Snapshot(ctx, who)
	if err != nil {
		return err
	}
	if requireCurrentUploadRight && allowsUpload {
		right |= policy.Create
	}
	if acl.Rights(name, canonical)&right != right {
		return errForbidden
	}
	return nil
}

func (a *App) mcpReauthorizeCreateShare(ctx context.Context, grant mcpGrant, args map[string]any) error {
	if err := mcpFileNeed(grant, mcpShareScope); err != nil {
		return err
	}
	who, err := checkedShareOwner(ctx, a.db.Reader, grant.Actor.UserID)
	if err != nil {
		return mcpFileError(err)
	}
	name, clientPath, err := mcpFilePathArgs(args)
	if err != nil {
		return err
	}
	acl, err := a.policy.Snapshot(ctx, who)
	if err != nil {
		return err
	}
	action := policy.View
	if args["allow_upload"] == true {
		action |= policy.Create
	}
	_, err = mcpFileSourcePath(acl, name, clientPath, action)
	return err
}

func (a *App) mcpReauthorizeUpdateShare(ctx context.Context, grant mcpGrant, args map[string]any) error {
	right := policy.View
	allowsUpload, specified := args["allow_upload"].(bool)
	if allowsUpload {
		right |= policy.Create
	}
	return a.mcpReauthorizeExistingShare(ctx, grant, args, mcpShareScope, right, !specified)
}

func (a *App) mcpReauthorizeRevokeShare(ctx context.Context, grant mcpGrant, args map[string]any) error {
	return a.mcpReauthorizeExistingShare(ctx, grant, args, mcpRevokeScope, policy.View, false)
}

func (a *App) mcpReauthorizeExistingShare(ctx context.Context, grant mcpGrant, args map[string]any, scope string,
	right policy.Action, requireCurrentUploadRight bool) error {
	if err := mcpFileNeed(grant, scope); err != nil {
		return err
	}
	who, err := checkedShareOwner(ctx, a.db.Reader, grant.Actor.UserID)
	if err != nil {
		return mcpFileError(err)
	}
	id, err := mcpFileRequired(args, "share_id")
	if err != nil {
		return err
	}
	return mcpFileError(a.mcpCheckSharePath(ctx, a.db.Reader, who, id, right, requireCurrentUploadRight))
}

func mcpShareResult(record shareRecord, status string) map[string]any {
	var expires any
	if record.Expires != 0 {
		expires = time.Unix(record.Expires, 0).UTC().Format(time.RFC3339)
	}
	return map[string]any{
		"share_id": record.Hash, "source": record.Source, "path": record.Path, "expires_at": expires, "status": status,
		"max_downloads": record.MaxDownloads, "allow_upload": record.AllowUpload,
		"upload_only": record.UploadOnly, "max_upload_size": record.MaxUploadSize,
	}
}

func (a *App) mcpListShares(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	if !grant.Scopes[mcpShareScope] && !grant.Scopes[mcpRevokeScope] {
		return nil, mcpErr("FORBIDDEN", "The grant does not allow listing shares")
	}
	who, err := checkedShareOwner(ctx, a.db.Reader, grant.Actor.UserID)
	if err != nil {
		return nil, mcpFileError(err)
	}
	acl, err := a.policy.Snapshot(ctx, who)
	if err != nil {
		return nil, err
	}
	limit, err := mcpFileNumber(args, "limit", 50, 1, 200)
	if err != nil {
		return nil, err
	}
	name, _ := args["source"].(string)
	clientPath, _ := args["path"].(string)
	if clientPath != "" {
		if _, err := policy.CanonicalPath(clientPath); err != nil {
			return nil, mcpFileError(err)
		}
		if name != "" {
			if _, err := mcpFileSourcePath(acl, name, clientPath, policy.View); err != nil {
				return nil, err
			}
		}
	}
	cursor, _ := args["cursor"].(string)
	filter := [2]string{name, clientPath}
	claims, err := a.mcpOpenCursor(grant, "shares", filter, cursor)
	if err != nil {
		return nil, err
	}

	rows, err := a.db.Reader.QueryContext(ctx, `
SELECT s.hash, s.source, s.path, s.expire, s.share_settings,
       EXISTS(SELECT 1 FROM finder_disabled_shares d WHERE d.hash=s.hash)
FROM shares s
WHERE s.user_id=? AND (?='' OR s.source=?)
ORDER BY s.source,s.path,s.hash`, who.UserID, name, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := a.clock().Unix()
	items := make([]map[string]any, 0, int(limit))
	revision := sha256.New()
	encoder := json.NewEncoder(revision)
	count := 0
	for rows.Next() {
		var record shareRecord
		var raw, canonical string
		var revoked bool
		if err := rows.Scan(&record.Hash, &record.Source, &canonical, &record.Expires, &raw, &revoked); err != nil {
			return nil, err
		}
		if acl.Rights(record.Source, canonical)&policy.View == 0 {
			continue
		}
		projected, err := acl.ClientPath(record.Source, canonical)
		if err != nil || clientPath != "" && projected != clientPath {
			continue
		}
		record.Path = projected
		var settings previewShareSettings
		if err := json.Unmarshal([]byte(raw), &settings); err != nil {
			return nil, err
		}
		record.UploadOnly = settings.ShareType == "upload"
		record.AllowUpload = settings.AllowUpload || record.UploadOnly
		record.MaxDownloads, record.MaxUploadSize = settings.MaxDownloads, settings.MaxUploadSize
		status := "active"
		if revoked {
			status = "revoked"
		} else if record.Expires != 0 && record.Expires <= now {
			status = "expired"
		}
		item := mcpShareResult(record, status)
		if err := encoder.Encode(item); err != nil {
			return nil, err
		}
		if count >= claims.Offset && len(items) < int(limit) {
			items = append(items, item)
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	currentRevision := hex.EncodeToString(revision.Sum(nil))
	if claims.Offset != 0 && claims.Revision != currentRevision {
		return nil, mcpCursorExpired()
	}
	nextOffset := claims.Offset + len(items)
	truncated := nextOffset < count
	var next any
	if truncated {
		next, err = a.mcpEncodeCursor(grant, "shares", filter, currentRevision, nextOffset)
		if err != nil {
			return nil, err
		}
	}
	return map[string]any{"items": items, "truncated": truncated, "next_cursor": next}, nil
}

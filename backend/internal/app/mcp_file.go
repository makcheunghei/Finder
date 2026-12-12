package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"strings"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"golang.org/x/sys/unix"
)

const (
	mcpFileReadScope     = "finder:read"
	mcpFileCreateScope   = "finder:create"
	mcpFileModifyScope   = "finder:modify"
	mcpFileDownloadScope = "finder:download"
)

func (a *App) mcpFileTools() []mcpTool {
	return append([]mcpTool{
		{
			Name: "read_file", Description: "Read a versioned text chunk or obtain a binary file resource URI.",
			Scopes: []string{mcpFileReadScope}, Run: a.mcpReadFile,
			InputSchema: mcpObject(map[string]any{
				"source": mcpFileString(), "path": mcpFileString(),
				"expected_version": mcpFileString(),
				"start_line":       mcpFileInteger(1, 0), "line_char_offset": mcpFileInteger(0, 0),
				"limit_lines": mcpFileInteger(1, 2000), "max_chars": mcpFileInteger(1, 65536),
				"include_hash": mcpFileBool(), "include_total_lines": mcpFileBool(),
			}, "source", "path"),
			OutputSchema: mcpObject(map[string]any{
				"source": mcpFileString(), "path": mcpFileString(),
				"kind":    map[string]any{"type": "string", "enum": []string{"text", "resource"}},
				"version": mcpFileString(), "hash": mcpFileNullable("string"), "mime_type": mcpFileString(),
				"content": mcpFileNullable("string"), "total_lines": mcpFileNullable("integer"),
				"truncated": mcpFileBool(), "next_start_line": mcpFileNullable("integer"),
				"next_line_char_offset": mcpFileNullable("integer"), "resource_uri": mcpFileNullable("string"),
			}, "source", "path", "kind", "version", "hash", "mime_type", "content", "total_lines",
				"truncated", "next_start_line", "next_line_char_offset", "resource_uri"),
		},
		{
			Name: "write_file", Description: "Create text or conditionally replace a file on an exclusive-write source.",
			Scopes: []string{mcpFileCreateScope, mcpFileModifyScope}, Mutating: true,
			Run: a.mcpWriteFile, Reauthorize: a.mcpReauthorizeWriteFile,
			InputSchema: mcpObject(map[string]any{
				"source": mcpFileString(), "path": mcpFileString(), "content": mcpFileString(),
				"overwrite": mcpFileBool(), "expected_version": mcpFileString(), "expected_hash": mcpFileString(),
				"request_id": mcpFileUUID(),
			}, "source", "path", "content", "request_id"),
			OutputSchema: mcpFileWriteResultSchema(),
		},
		{
			Name: "edit_file", Description: "Replace one exact text match, in place or at an unoccupied save_as path.",
			Scopes: []string{mcpFileCreateScope, mcpFileModifyScope}, Mutating: true,
			Run: a.mcpEditFile, Reauthorize: a.mcpReauthorizeEditFile,
			InputSchema: mcpObject(map[string]any{
				"source": mcpFileString(), "path": mcpFileString(), "old_str": mcpFileString(), "new_str": mcpFileString(),
				"expected_version": mcpFileString(), "expected_hash": mcpFileString(), "save_as": mcpFileString(),
				"request_id": mcpFileUUID(),
			}, "source", "path", "old_str", "new_str", "request_id"),
			OutputSchema: mcpFileWriteResultSchema(),
		},
		{
			Name: mcpDownloadTool, Description: "Issue a short-lived link to the current version of one file.",
			Scopes: []string{mcpFileReadScope, mcpFileDownloadScope}, Mutating: true,
			Run: a.mcpGetDownloadURL, Reauthorize: a.mcpReauthorizeDownload,
			InputSchema: mcpObject(map[string]any{
				"source": mcpFileString(), "path": mcpFileString(), "expires_in": mcpFileInteger(1, 900),
				"request_id": mcpFileUUID(),
			}, "source", "path", "request_id"),
			OutputSchema: mcpObject(map[string]any{
				"url": map[string]any{"type": "string", "format": "uri"}, "expires_at": mcpFileTime(),
			}, "url", "expires_at"),
		},
	}, a.mcpShareTools()...)
}

func mcpFileString() map[string]any { return map[string]any{"type": "string"} }
func mcpFileBool() map[string]any   { return map[string]any{"type": "boolean"} }
func mcpFileTime() map[string]any   { return map[string]any{"type": "string", "format": "date-time"} }
func mcpFileUUID() map[string]any   { return map[string]any{"type": "string", "format": "uuid"} }

func mcpFileNullable(kind string) map[string]any {
	return map[string]any{"type": []string{kind, "null"}}
}

func mcpFileInteger(minimum, maximum int64) map[string]any {
	schema := map[string]any{"type": "integer", "minimum": minimum}
	if maximum > 0 {
		schema["maximum"] = maximum
	}
	return schema
}

func mcpFileWriteResultSchema() map[string]any {
	return mcpObject(map[string]any{
		"source": mcpFileString(), "path": mcpFileString(), "version": mcpFileString(),
		"hash": mcpFileString(), "size": mcpFileInteger(0, 0),
	}, "source", "path", "version", "hash", "size")
}

func mcpFileRequired(args map[string]any, key string) (string, error) {
	text, ok := args[key].(string)
	if !ok || text == "" {
		return "", mcpErr("INVALID_ARGUMENT", key+" is required")
	}
	return text, nil
}

func mcpFileTextArg(args map[string]any, key string) (string, error) {
	text, ok := args[key].(string)
	if !ok {
		return "", mcpErr("INVALID_ARGUMENT", key+" must be a string")
	}
	return text, nil
}

func mcpFileNumber(args map[string]any, key string, fallback, low, high int64) (int64, error) {
	raw, present := args[key]
	if !present {
		return fallback, nil
	}
	number, ok := raw.(json.Number)
	if !ok {
		return 0, mcpErr("INVALID_ARGUMENT", key+" must be an integer")
	}
	value, err := number.Int64()
	if err != nil || value < low || value > high {
		return 0, mcpErr("INVALID_ARGUMENT", key+" is outside its supported range")
	}
	return value, nil
}

func mcpFilePathArgs(args map[string]any) (string, string, error) {
	name, err := mcpFileRequired(args, "source")
	if err != nil {
		return "", "", err
	}
	clientPath, err := mcpFileRequired(args, "path")
	if len(clientPath) > 4096 {
		return "", "", mcpErr("INVALID_ARGUMENT", "File path is too long")
	}
	if err != nil {
		return "", "", err
	}
	return name, clientPath, nil
}

func mcpFileSourcePath(acl *policy.Snapshot, name, clientPath string, action policy.Action) (string, error) {
	if len(clientPath) > 4096 {
		return "", mcpErr("INVALID_ARGUMENT", "File path is too long")
	}
	canonical, err := acl.Resolve(name, clientPath, action)
	return canonical, mcpFileError(err)
}

func mcpFileRelative(canonical string) string {
	relative := strings.TrimPrefix(canonical, "/")
	if relative == "" {
		return "."
	}
	return relative
}

func mcpFileNeed(grant mcpGrant, scopes ...string) error {
	for _, scope := range scopes {
		if !grant.Scopes[scope] {
			return mcpErr("FORBIDDEN", "The grant does not allow this operation")
		}
	}
	return nil
}

func mcpFileError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, policy.ErrInvalidPath), errors.Is(err, errShareOptions):
		return mcpErr("INVALID_ARGUMENT", "Invalid path or settings")
	case errors.Is(err, errForbidden), errors.Is(err, policy.ErrDenied), errors.Is(err, fs.ErrPermission):
		return mcpErr("FORBIDDEN", "The operation is not permitted")
	case errors.Is(err, errNotFound), errors.Is(err, fs.ErrNotExist), errors.Is(err, unix.ENOTDIR):
		return mcpErr("NOT_FOUND", "The requested item was not found")
	case errors.Is(err, errPublicUploadConflict), errors.Is(err, fs.ErrExist),
		errors.Is(err, unix.ENOTEMPTY), errors.Is(err, unix.ESTALE):
		return mcpErr("CONFLICT", "The requested item has changed or the destination is occupied")
	case errors.Is(err, unix.EXDEV), errors.Is(err, unix.ENOTSUP):
		return mcpErr("UNSUPPORTED", "The source does not support this operation")
	default:
		return err
	}
}

func (a *App) mcpFileVersion(sourceName, canonical string, meta source.Metadata) string {
	data, _ := json.Marshal([]string{sourceName, canonical, previewGeneration(meta)})
	return base64.RawURLEncoding.EncodeToString(a.mac("finder/mcp/file-version/" + string(data)))
}

func (a *App) mcpOpenFile(ctx context.Context, grant mcpGrant, name, clientPath string, action policy.Action) (*readTarget, error) {
	acl, err := a.policy.Snapshot(ctx, grant.Actor)
	if err != nil {
		return nil, err
	}
	canonical, err := mcpFileSourcePath(acl, name, clientPath, action)
	if err != nil {
		return nil, err
	}
	return a.mcpOpenCanonicalFile(acl, name, canonical, action)
}

func (a *App) mcpOpenCanonicalFile(acl *policy.Snapshot, name, canonical string, action policy.Action) (*readTarget, error) {
	target, err := a.resolveCanonicalRead(acl, name, canonical, action)
	if err != nil {
		return nil, mcpFileError(err)
	}
	if !target.Metadata.Mode.IsRegular() {
		target.File.Close()
		return nil, mcpErr("UNSUPPORTED", "This operation requires a regular file")
	}
	return target, nil
}

func mcpFileStillCurrent(target *readTarget) error {
	current, err := target.Source.StatRead(mcpFileRelative(target.Path))
	if err != nil || previewGeneration(current) != previewGeneration(target.Metadata) {
		return mcpErr("CONFLICT", "The file version changed")
	}
	return nil
}

func (a *App) mcpConfirmFileRead(ctx context.Context, snapshot mcpGrant, sourceName string,
	target *readTarget, action policy.Action, scopes ...string) error {
	if err := mcpFileStillCurrent(target); err != nil {
		return err
	}
	current, err := a.mcpCurrent(ctx, snapshot.ID)
	if err != nil {
		return err
	}
	if err := mcpFileNeed(current, scopes...); err != nil {
		return err
	}
	acl, err := a.policy.Snapshot(ctx, current.Actor)
	if err != nil {
		return err
	}
	confirmed, err := mcpFileSourcePath(acl, sourceName, target.ClientPath, action)
	if err != nil {
		return err
	}
	if confirmed != target.Path {
		return mcpErr("FORBIDDEN", "The authorized file path changed")
	}
	return nil
}

// Bind the publication to the source projection reserved for this request ID.
func (a *App) mcpCheckReservedSource(ctx context.Context, db shareUserReader, grant mcpGrant, args map[string]any) error {
	id, _ := args["request_id"].(string)
	var reserved []byte
	if err := db.QueryRowContext(ctx, `SELECT projection FROM finder_mcp_requests
WHERE owner=? AND grant_id=? AND request_id=?`, grant.Actor.UserID, grant.ID, id).Scan(&reserved); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return mcpErr("CONFLICT", "Finder could not confirm the source scope for this request")
		}
		return err
	}
	current, err := a.mcpRequestProjection(ctx, grant, args)
	if err != nil {
		return err
	}
	if !bytes.Equal(reserved, current[:]) {
		return mcpErr("FORBIDDEN", "The Finder source scope for this request has changed")
	}
	return nil
}

func (a *App) mcpFileOrigin() (string, error) {
	if a.public == nil {
		return "", mcpErr("UNAVAILABLE", "The server origin is unavailable")
	}
	return canonicalOrigin(a.public), nil
}

const mcpFileMaxPosition = math.MaxInt32

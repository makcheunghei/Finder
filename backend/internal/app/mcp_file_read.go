package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/url"
	"path"
	"strings"
	"unicode/utf8"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/preview"
)

const (
	mcpFileMaxScan     = 64 << 20
	mcpFileMaxResource = 8 << 20
	mcpFileResource    = "mcp-file-resource"
)

func (a *App) mcpReadFile(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	if err := mcpFileNeed(grant, mcpFileReadScope); err != nil {
		return nil, err
	}
	name, clientPath, err := mcpFilePathArgs(args)
	if err != nil {
		return nil, err
	}
	chunk, err := mcpParseFileChunk(args)
	if err != nil {
		return nil, err
	}
	wantHash, _ := args["include_hash"].(bool)
	wantLines, _ := args["include_total_lines"].(bool)
	target, err := a.mcpOpenFile(ctx, grant, name, clientPath, policy.View)
	if err != nil {
		return nil, err
	}
	defer target.File.Close()
	version := a.mcpFileVersion(name, target.Path, target.Metadata)
	if expected, _ := args["expected_version"].(string); expected != "" && version != expected {
		return nil, mcpErr("CONFLICT", "The file version changed")
	}
	mime := preview.MIME(path.Base(target.Path), target.File)
	result := map[string]any{
		"source": name, "path": target.ClientPath, "kind": "text", "version": version,
		"hash": nil, "mime_type": mime, "content": nil, "total_lines": nil,
		"truncated": false, "next_start_line": nil, "next_line_char_offset": nil, "resource_uri": nil,
	}
	var data []byte
	if target.Metadata.Size <= mcpFileMaxScan {
		data, err = mcpReadBounded(target, mcpFileMaxScan)
		if err != nil {
			return nil, err
		}
	} else if wantHash || wantLines || strings.HasPrefix(mime, "text/") {
		return nil, mcpErr("TOO_LARGE", "The file exceeds the scan limit")
	}
	if wantHash {
		result["hash"] = digest(data)
	}
	if data == nil || !mcpIsText(data, mime) {
		result["kind"] = "resource"
		result["resource_uri"], err = a.mcpFileResourceURI(grant, name, target, version)
		if err != nil {
			return nil, err
		}
	} else if err := chunk.fill(result, data, wantLines); err != nil {
		return nil, err
	}
	if err := a.mcpConfirmFileRead(ctx, grant, name, target, policy.View, mcpFileReadScope); err != nil {
		return nil, err
	}
	return result, nil
}

func mcpReadBounded(target *readTarget, limit int64) ([]byte, error) {
	if target.Metadata.Size > limit {
		return nil, mcpErr("TOO_LARGE", "The file exceeds the size limit")
	}
	data, err := io.ReadAll(io.LimitReader(target.File, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != target.Metadata.Size {
		return nil, mcpErr("CONFLICT", "The file version changed")
	}
	return data, nil
}

func mcpIsText(data []byte, mediaType string) bool {
	if !utf8.Valid(data) || bytes.ContainsRune(data, '\x00') {
		return false
	}
	media, _, _ := strings.Cut(mediaType, ";")
	switch media {
	case "application/pdf", "application/zip", "application/gzip", "application/wasm", "application/x-tar":
		return false
	}
	return !strings.HasPrefix(media, "image/") || media == "image/svg+xml"
}

type mcpFileChunk struct{ line, offset, lines, chars int }

func mcpParseFileChunk(args map[string]any) (mcpFileChunk, error) {
	var chunk mcpFileChunk
	for _, field := range []struct {
		name                string
		dst                 *int
		fallback, low, high int64
	}{
		{"start_line", &chunk.line, 1, 1, mcpFileMaxPosition},
		{"line_char_offset", &chunk.offset, 0, 0, mcpFileMaxPosition},
		{"limit_lines", &chunk.lines, 2000, 1, 2000},
		{"max_chars", &chunk.chars, 65536, 1, 65536},
	} {
		value, err := mcpFileNumber(args, field.name, field.fallback, field.low, field.high)
		if err != nil {
			return chunk, err
		}
		*field.dst = int(value)
	}
	return chunk, nil
}

func (c mcpFileChunk) fill(result map[string]any, data []byte, wantLines bool) error {
	if wantLines {
		total := bytes.Count(data, []byte{'\n'})
		if len(data) > 0 && data[len(data)-1] != '\n' {
			total++
		}
		result["total_lines"] = total
	}
	for line := 1; line < c.line && len(data) != 0; line++ {
		breakAt := bytes.IndexByte(data, '\n')
		if breakAt < 0 {
			data = nil
		} else {
			data = data[breakAt+1:]
		}
	}
	var out strings.Builder
	offset := 0
	for ; offset < c.offset; offset++ {
		if len(data) == 0 || data[0] == '\n' {
			return mcpErr("INVALID_ARGUMENT", "line_char_offset is outside the starting line")
		}
		_, n := utf8.DecodeRune(data)
		data = data[n:]
	}
	line := c.line
	for len(data) > 0 && c.chars > 0 && c.lines > 0 {
		r, n := utf8.DecodeRune(data)
		out.Write(data[:n])
		data = data[n:]
		c.chars--
		if r == '\n' {
			line++
			offset = 0
			c.lines--
		} else {
			offset++
		}
	}
	result["content"] = out.String()
	if len(data) > 0 {
		result["truncated"] = true
		result["next_start_line"] = line
		result["next_line_char_offset"] = offset
	}
	return nil
}

type mcpFileReference struct {
	Grant, Source, Path, Version string
}

func (a *App) mcpFileResourceURI(grant mcpGrant, name string, target *readTarget, version string) (string, error) {
	origin, err := a.mcpFileOrigin()
	if err != nil {
		return "", err
	}
	server, err := url.Parse(origin)
	if err != nil {
		return "", err
	}
	token, err := a.sealPreview(mcpFileResource, mcpFileReference{grant.ID, name, target.Path, version})
	if err != nil {
		return "", err
	}
	return (&url.URL{Scheme: "finder", Host: server.Host, Path: "/file/" + token}).String(), nil
}

func (a *App) mcpReadFileResource(ctx context.Context, grant mcpGrant, uri string) (map[string]any, error) {
	ref, err := url.Parse(uri)
	if err != nil || ref.Scheme != "finder" || ref.User != nil || ref.RawQuery != "" || ref.ForceQuery ||
		ref.Fragment != "" || ref.RawPath != "" {
		return nil, mcpErr("NOT_FOUND", "The requested file resource was not found")
	}
	origin, err := a.mcpFileOrigin()
	if err != nil {
		return nil, err
	}
	server, err := url.Parse(origin)
	if err != nil {
		return nil, err
	}
	token, ok := strings.CutPrefix(ref.Path, "/file/")
	var claims mcpFileReference
	if !ok || ref.Host != server.Host || !a.openPreview(mcpFileResource, token, &claims) || claims.Grant != grant.ID {
		return nil, mcpErr("NOT_FOUND", "The requested file resource was not found")
	}
	if err := mcpFileNeed(grant, mcpFileReadScope); err != nil {
		return nil, err
	}
	current, err := a.mcpCurrent(ctx, grant.ID)
	if err != nil {
		return nil, err
	}
	if err := mcpFileNeed(current, mcpFileReadScope); err != nil {
		return nil, err
	}
	target, err := a.mcpOpenReferencedFile(ctx, current, claims, policy.View)
	if err != nil {
		return nil, err
	}
	defer target.File.Close()
	mediaType := preview.MIME(path.Base(target.Path), target.File)
	data, err := mcpReadBounded(target, mcpFileMaxResource)
	if err != nil {
		return nil, err
	}
	if err := a.mcpConfirmFileRead(ctx, current, claims.Source, target, policy.View, mcpFileReadScope); err != nil {
		return nil, err
	}
	return map[string]any{"contents": []map[string]any{
		{"uri": uri, "mimeType": mediaType, "blob": base64.StdEncoding.EncodeToString(data)},
	}}, nil
}

func (a *App) mcpOpenReferencedFile(ctx context.Context, grant mcpGrant, ref mcpFileReference, action policy.Action) (*readTarget, error) {
	acl, err := a.policy.Snapshot(ctx, grant.Actor)
	if err != nil {
		return nil, err
	}
	target, err := a.mcpOpenCanonicalFile(acl, ref.Source, ref.Path, action)
	if err != nil {
		return nil, err
	}
	if !target.Metadata.Identity.Known() || a.mcpFileVersion(ref.Source, target.Path, target.Metadata) != ref.Version {
		target.File.Close()
		return nil, mcpErr("CONFLICT", "The file version changed")
	}
	return target, nil
}

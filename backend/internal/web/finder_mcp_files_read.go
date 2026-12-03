package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	finderMCPTextPageLines = 200
	finderMCPTextPageChars = 16_384
	finderMCPResourceBytes = 8 << 20
)

var errFinderMCPInvalidText = errors.New("not UTF-8 text")

type finderMCPReadFileArgs struct {
	Source          string `json:"source"`
	Path            string `json:"path"`
	StartLine       int    `json:"start_line"`
	LineCharOffset  int    `json:"line_char_offset"`
	LimitLines      int    `json:"limit_lines"`
	MaxChars        int    `json:"max_chars"`
	ExpectedVersion string `json:"expected_version"`
	IncludeHash     *bool  `json:"include_hash"`
	IncludeTotal    *bool  `json:"include_total_lines"`
}

func finderMCPReadFileParams(raw json.RawMessage) (finderMCPReadFileArgs, *MCPError) {
	req := finderMCPReadFileArgs{StartLine: 1, LimitLines: finderMCPTextPageLines, MaxChars: finderMCPTextPageChars}
	if err := json.Unmarshal(raw, &req); err != nil {
		return req, finderMCPFileProblem("INVALID_ARGUMENT", "Invalid read_file arguments.", "check_arguments")
	}
	if problem := finderMCPFileDestination(req.Source, req.Path); problem != nil {
		return req, problem
	}
	if req.StartLine < 1 || req.LineCharOffset < 0 || req.LimitLines < 1 || req.LimitLines > 2000 || req.MaxChars < 1 || req.MaxChars > 65536 {
		return req, finderMCPFileProblem("INVALID_ARGUMENT", "The requested line or character bounds are invalid.", "check_arguments")
	}
	if (req.StartLine != 1 || req.LineCharOffset != 0) && req.ExpectedVersion == "" {
		return req, finderMCPFileProblem("INVALID_ARGUMENT", "Supply expected_version when reading from a continuation position.", "read_current_file")
	}
	return req, nil
}

func finderMCPAuthorizeReadFile(_ context.Context, p *MCPPrincipal, raw json.RawMessage) *MCPError {
	req, problem := finderMCPReadFileParams(raw)
	if problem != nil {
		return problem
	}
	return p.RequirePath(MCPScopeRead, req.Source, req.Path)
}

func finderMCPReadFile(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	req, problem := finderMCPReadFileParams(raw)
	if problem != nil {
		return MCPToolResult{}, problem
	}
	ctx, cancel := context.WithTimeout(ctx, finderMCPFileIOTimeout)
	defer cancel()
	file, problem := finderMCPOpenFile(p, MCPScopeRead, req.Source, req.Path)
	if problem != nil {
		return MCPToolResult{}, problem
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return MCPToolResult{}, finderMCPFileError(err)
	}
	version, err := finderMCPFileGeneration(info)
	if err != nil {
		return MCPToolResult{}, finderMCPFileError(err)
	}
	if req.ExpectedVersion != "" && req.ExpectedVersion != version {
		return MCPToolResult{}, finderMCPFileError(errMCPFileChanged)
	}
	sample := make([]byte, 512)
	n, err := file.ReadAt(sample, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return MCPToolResult{}, finderMCPFileError(err)
	}
	mimeType := finderMCPFileMIME(req.Path, sample[:n])
	binary := finderMCPKnownBinary(mimeType) || bytes.IndexByte(sample[:n], 0) >= 0

	var hash *string
	var total *int
	var reader io.Reader = io.NewSectionReader(file, 0, info.Size())
	memo := finderMCPFileMemoAt(version)
	if req.IncludeHash == nil || *req.IncludeHash {
		hash = memo.hash
	}
	if !binary && (req.IncludeTotal == nil || *req.IncludeTotal) {
		total = memo.lines
	}
	wantHash := hash == nil && finderMCPFileWantsScan(info.Size(), req.IncludeHash)
	wantTotal := !binary && total == nil && finderMCPFileWantsScan(info.Size(), req.IncludeTotal)
	if wantHash || wantTotal {
		// Line counting and hashing share one bounded scan and one file generation.
		snapshot, scanErr := finderMCPScanFile(ctx, file, finderMCPMaxFileScanBytes, !binary)
		if scanErr != nil {
			return MCPToolResult{}, finderMCPFileError(scanErr)
		}
		if !finderMCPFileStatMatches(info, snapshot.info) {
			return MCPToolResult{}, finderMCPFileError(errMCPFileChanged)
		}
		if wantHash {
			hash = &snapshot.hash
		}
		var scannedLines *int
		if !binary {
			binary = !utf8.Valid(snapshot.data) || bytes.IndexByte(snapshot.data, 0) >= 0
			if wantTotal && !binary {
				lines := finderMCPCountTextLines(snapshot.data)
				total, scannedLines = &lines, &lines
			}
			reader = bytes.NewReader(snapshot.data)
		}
		finderMCPRememberFile(version, &snapshot.hash, scannedLines)
	}

	result := MCPToolResult{StructuredContent: map[string]any{
		"source": req.Source, "path": req.Path, "kind": "text", "version": version, "hash": hash,
		"mime_type": mimeType, "content": nil, "total_lines": total, "truncated": false,
		"next_start_line": nil, "next_line_char_offset": nil, "resource_uri": nil,
	}}
	if !binary {
		page, pageErr := finderMCPTextPage(ctx, reader, info.Size(), req)
		if errors.Is(pageErr, errFinderMCPInvalidText) {
			binary = true
		} else if pageErr != nil {
			if errors.Is(pageErr, errMCPFilePosition) {
				return MCPToolResult{}, finderMCPFileProblem("INVALID_ARGUMENT", "The requested position is outside the text.", "read_current_file")
			}
			return MCPToolResult{}, finderMCPFileError(pageErr)
		} else {
			result.StructuredContent["content"] = page.text
			result.StructuredContent["truncated"] = page.truncated
			if page.truncated {
				result.StructuredContent["next_start_line"] = page.line
				result.StructuredContent["next_line_char_offset"] = page.column
			}
		}
	}
	if problem := finderMCPFileVerifyRead(ctx, p, req.Source, req.Path, file, info); problem != nil {
		return MCPToolResult{}, problem
	}
	if binary {
		uri := finderMCPResourceURI(req.Source, req.Path)
		result.StructuredContent["kind"] = "resource"
		result.StructuredContent["resource_uri"] = uri
		result.StructuredContent["total_lines"] = nil
		result.Content = []MCPContent{{Type: "resource_link", URI: uri, Name: filepath.Base(req.Path), MIMEType: mimeType}}
	}
	return result, nil
}

func finderMCPFileVerifyRead(ctx context.Context, p *MCPPrincipal, source, path string, file *os.File, before os.FileInfo) *MCPError {
	after, err := file.Stat()
	if err != nil {
		return finderMCPFileError(err)
	}
	if !finderMCPFileStatMatches(before, after) {
		return finderMCPFileError(errMCPFileChanged)
	}
	fresh, problem := p.Reauthorize(ctx)
	if problem != nil {
		return problem
	}
	current, problem := finderMCPOpenFile(fresh, MCPScopeRead, source, path)
	if problem != nil {
		if problem.Code == "NOT_FOUND" {
			return finderMCPFileError(errMCPFileChanged)
		}
		return problem
	}
	defer current.Close()
	currentInfo, err := current.Stat()
	if err != nil {
		return finderMCPFileError(err)
	}
	if !finderMCPFileStatMatches(before, currentInfo) {
		return finderMCPFileError(errMCPFileChanged)
	}
	return finderMCPFileError(ctx.Err())
}

func finderMCPCountTextLines(data []byte) int {
	lines := bytes.Count(data, []byte{'\n'})
	if len(data) != 0 && data[len(data)-1] != '\n' {
		lines++
	}
	return lines
}

type finderMCPTextResult struct {
	text         string
	truncated    bool
	line, column int
}

var errMCPFilePosition = errors.New("position is outside the file")

func finderMCPTextPage(ctx context.Context, input io.Reader, size int64, req finderMCPReadFileArgs) (finderMCPTextResult, error) {
	limited := &io.LimitedReader{R: input, N: finderMCPMaxFileScanBytes}
	reader := bufio.NewReaderSize(limited, 32<<10)
	var output strings.Builder
	line, column, chars := 1, 0, 0
	for {
		if err := ctx.Err(); err != nil {
			return finderMCPTextResult{}, err
		}
		if output.Len() != 0 && (chars == req.MaxChars || line-req.StartLine >= req.LimitLines) {
			if _, err := reader.Peek(1); err == nil {
				return finderMCPTextResult{text: output.String(), truncated: true, line: line, column: column}, nil
			}
		}
		r, width, err := reader.ReadRune()
		if errors.Is(err, io.EOF) {
			if limited.N == 0 && size > finderMCPMaxFileScanBytes {
				return finderMCPTextResult{}, errMCPFileLimit
			}
			if line < req.StartLine || line == req.StartLine && column < req.LineCharOffset {
				return finderMCPTextResult{}, errMCPFilePosition
			}
			return finderMCPTextResult{text: output.String()}, nil
		}
		if err != nil {
			return finderMCPTextResult{}, err
		}
		if r == 0 || r == utf8.RuneError && width == 1 {
			if limited.N == 0 && reader.Buffered() == 0 && size > finderMCPMaxFileScanBytes {
				return finderMCPTextResult{}, errMCPFileLimit
			}
			return finderMCPTextResult{}, errFinderMCPInvalidText
		}
		newline, crlf := r == '\n', false
		count := 1
		if r == '\r' {
			next, peekErr := reader.Peek(1)
			if errors.Is(peekErr, io.EOF) && limited.N == 0 && size > finderMCPMaxFileScanBytes {
				return finderMCPTextResult{}, errMCPFileLimit
			}
			if peekErr == nil && next[0] == '\n' {
				newline, crlf, count = true, true, 2
				_, _ = reader.Discard(1)
			}
		}
		if line == req.StartLine && column < req.LineCharOffset && newline {
			return finderMCPTextResult{}, errMCPFilePosition
		}
		if line > req.StartLine || line == req.StartLine && column >= req.LineCharOffset {
			if line-req.StartLine >= req.LimitLines || chars+count > req.MaxChars {
				if output.Len() == 0 {
					return finderMCPTextResult{}, errMCPFileLimit
				}
				return finderMCPTextResult{text: output.String(), truncated: true, line: line, column: column}, nil
			}
			output.WriteRune(r)
			if crlf {
				output.WriteByte('\n')
			}
			chars += count
		}
		if newline {
			line++
			column = 0
		} else {
			column++
		}
	}
}

func finderMCPFileMIME(name string, sample []byte) string {
	ext := strings.ToLower(filepath.Ext(name))
	if ext == ".docx" || ext == ".xlsx" || ext == ".pptx" {
		return map[string]string{
			".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
			".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
			".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
		}[ext]
	}
	detected := http.DetectContentType(sample)
	if finderMCPKnownBinary(detected) {
		return detected
	}
	if declared := mime.TypeByExtension(ext); declared != "" {
		return declared
	}
	return detected
}

func finderMCPKnownBinary(mimeType string) bool {
	return strings.HasPrefix(mimeType, "image/") || strings.HasPrefix(mimeType, "audio/") ||
		strings.HasPrefix(mimeType, "video/") || mimeType == "application/pdf" || mimeType == "application/zip" ||
		mimeType == "application/msword" || strings.HasPrefix(mimeType, "application/vnd.")
}

func finderMCPResourceURI(source, path string) string {
	authority := strings.NewReplacer(":", "%3A", "@", "%40").Replace(url.PathEscape(source))
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return "finder://" + authority + "/" + strings.Join(parts, "/")
}

func finderMCPParseResourceURI(uri string) (string, string, *MCPError) {
	address, ok := strings.CutPrefix(uri, "finder://")
	if !ok || strings.ContainsAny(address, "?#") {
		return "", "", finderMCPInvalidFilePath()
	}
	authority, tail, ok := strings.Cut(address, "/")
	if !ok || strings.ContainsAny(authority, ":@") {
		return "", "", finderMCPInvalidFilePath()
	}
	source, err := url.PathUnescape(authority)
	if err != nil || !finderMCPValidFilePart(source) {
		return "", "", finderMCPInvalidFilePath()
	}
	parts := strings.Split(tail, "/")
	for i, part := range parts {
		decoded, err := url.PathUnescape(part)
		if err != nil || !finderMCPValidFilePart(decoded) {
			return "", "", finderMCPInvalidFilePath()
		}
		parts[i] = decoded
	}
	path := "/" + strings.Join(parts, "/")
	return source, path, finderMCPFileDestination(source, path)
}

func finderMCPReadResource(ctx context.Context, p *MCPPrincipal, uri string) (map[string]any, *MCPError) {
	source, path, problem := finderMCPParseResourceURI(uri)
	if problem != nil {
		return nil, problem
	}
	file, problem := finderMCPOpenFile(p, MCPScopeRead, source, path)
	if problem != nil {
		return nil, problem
	}
	defer file.Close()
	snapshot, err := finderMCPScanFile(ctx, file, finderMCPResourceBytes, true)
	if err != nil {
		return nil, finderMCPFileError(err)
	}
	if problem := finderMCPFileVerifyRead(ctx, p, source, path, file, snapshot.info); problem != nil {
		return nil, problem
	}
	sample := snapshot.data
	if len(sample) > 512 {
		sample = sample[:512]
	}
	mimeType := finderMCPFileMIME(path, sample)
	content := map[string]any{"uri": uri, "mimeType": mimeType}
	if !finderMCPKnownBinary(mimeType) && utf8.Valid(snapshot.data) && bytes.IndexByte(snapshot.data, 0) < 0 {
		content["text"] = string(snapshot.data)
	} else {
		content["blob"] = base64.StdEncoding.EncodeToString(snapshot.data)
	}
	return map[string]any{"resultType": "complete", "contents": []map[string]any{content}}, nil
}

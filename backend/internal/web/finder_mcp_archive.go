package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"

	"github.com/google/uuid"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
)

func init() {
	registerFinderMCPArchiveTool("compress_items", "archive", "Create a ZIP or TAR.GZ archive in a background Finder job.")
	registerFinderMCPArchiveTool("extract_archive", "extract", "Extract a ZIP or TAR.GZ archive into a directory in a background Finder job.")
}

func registerFinderMCPArchiveTool(name, kind, description string) {
	strategies := []string{"error", "rename", "skip", "overwrite"}
	if kind == "extract" {
		strategies = append(strategies, "merge")
	}
	properties := map[string]any{
		"source":     map[string]any{"type": "string", "minLength": 1},
		"dest_path":  map[string]any{"type": "string", "minLength": 2},
		"request_id": map[string]any{"type": "string", "format": "uuid"},
		"on_conflict": map[string]any{
			"type": "string", "enum": strategies, "default": "error",
		},
	}
	required := []string{"source", "dest_path", "request_id"}
	if kind == "archive" {
		properties["paths"] = map[string]any{
			"type": "array", "minItems": 1, "maxItems": finderArchiveEntryLimit, "uniqueItems": true,
			"items": map[string]any{"type": "string", "minLength": 2},
		}
		properties["format"] = map[string]any{"type": "string", "enum": []string{"zip", "tar.gz"}}
		required = append(required, "paths", "format")
	} else {
		properties["archive_path"] = map[string]any{"type": "string", "minLength": 2}
		required = append(required, "archive_path")
	}
	RegisterMCPTool(MCPTool{
		Name: name, Description: description, Scopes: []MCPScope{MCPScopeRead, MCPScopeCreate},
		Annotations: MCPToolAnnotations{DestructiveHint: true},
		InputSchema: map[string]any{
			"type": "object", "properties": properties, "required": required, "additionalProperties": false,
		},
		OutputSchema: map[string]any{
			"type": "object", "required": []string{"job_id", "state"}, "additionalProperties": false,
			"properties": map[string]any{
				"job_id": map[string]any{"type": "string", "format": "uuid"},
				"state":  map[string]any{"type": "string"},
			},
		},
		Authorize: func(_ context.Context, p *MCPPrincipal, raw json.RawMessage) *MCPError {
			request, failure := decodeFinderMCPArchiveRequest(raw, kind)
			if failure != nil {
				return failure
			}
			return authorizeFinderMCPArchiveRequest(p, request)
		},
		ReplayAuthorize: func(ctx context.Context, p *MCPPrincipal, _ json.RawMessage, result MCPToolResult) *MCPError {
			id, ok := result.StructuredContent["job_id"].(string)
			if !ok {
				return nil
			}
			job, err := state.FinderJobByID(p.User.ID, id)
			if err != nil {
				return finderMCPArchiveError(err)
			}
			return finderMCPArchiveError(state.AuthorizeFinderMCPJob(ctx, p.User.ID, p.GrantRef(), job, "submission"))
		},
		Handler: func(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
			request, failure := decodeFinderMCPArchiveRequest(raw, kind)
			if failure != nil {
				return MCPToolResult{}, failure
			}
			request.GrantRef = p.GrantRef()
			job, err := state.CreateFinderJobContext(ctx, p.User, request)
			if err != nil {
				return MCPToolResult{}, finderMCPArchiveError(err)
			}
			return MCPToolResult{StructuredContent: map[string]any{"job_id": job.ID, "state": job.State}}, nil
		},
	})
}

func decodeFinderMCPArchiveRequest(raw json.RawMessage, kind string) (state.FinderJobRequest, *MCPError) {
	var args struct {
		Source      string   `json:"source"`
		Paths       []string `json:"paths"`
		ArchivePath string   `json:"archive_path"`
		DestPath    string   `json:"dest_path"`
		Format      string   `json:"format"`
		Policy      *string  `json:"on_conflict"`
		RequestID   string   `json:"request_id"`
	}
	var zero state.FinderJobRequest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil || args.Source == "" {
		return zero, mcpInvalidArguments()
	}
	id, err := uuid.Parse(args.RequestID)
	if err != nil || id == uuid.Nil || len(args.RequestID) != 36 {
		return zero, mcpInvalidArguments()
	}
	policy := "error"
	if args.Policy != nil {
		policy = *args.Policy
	}
	if !slices.Contains([]string{"error", "rename", "skip", "overwrite", "merge"}, policy) || kind == "archive" && policy == "merge" {
		return zero, mcpInvalidArguments()
	}
	paths := args.Paths
	if kind == "extract" {
		if len(paths) != 0 || args.Format != "" || args.ArchivePath == "" {
			return zero, mcpInvalidArguments()
		}
		paths = []string{args.ArchivePath}
	} else if len(paths) == 0 || args.ArchivePath != "" || args.Format == "" {
		return zero, mcpInvalidArguments()
	}
	if len(paths) > finderArchiveEntryLimit {
		return zero, finderMCPArchiveError(finderArchiveJobFailure(errFinderArchiveLimit))
	}
	if !mcpValidPath(args.DestPath) || args.DestPath == "/" {
		return zero, finderMCPArchiveError(state.ErrFinderPath)
	}
	seen := make(map[string]bool, len(paths))
	for _, from := range paths {
		if !mcpValidPath(from) || from == "/" || mcpWithin(from, args.DestPath) || mcpWithin(args.DestPath, from) {
			return zero, finderMCPArchiveError(state.ErrFinderPath)
		}
		if seen[from] {
			return zero, mcpInvalidArguments()
		}
		seen[from] = true
	}
	if kind == "archive" && args.Format != "zip" && args.Format != "tar.gz" ||
		kind == "extract" && finderExtractionFormat(args.ArchivePath) == "" {
		return zero, &MCPError{Code: "UNSUPPORTED", Message: "Use ZIP or TAR.GZ format.", NextAction: "check_format"}
	}
	return state.FinderJobRequest{
		RequestID: id.String(), Kind: kind, ConflictPolicy: policy,
		Items: []state.CopyTarget{{
			FromSource: args.Source, ToSource: args.Source, FromPath: args.ArchivePath,
			ToPath: args.DestPath, Paths: args.Paths, ArchiveFormat: args.Format, Directory: kind == "extract",
		}},
	}, nil
}

func authorizeFinderMCPArchiveRequest(p *MCPPrincipal, request state.FinderJobRequest) *MCPError {
	target := request.Items[0]
	_, destination, failure := p.mcpAuthorizedPath(MCPScopeCreate, target.ToSource, target.ToPath)
	if failure != nil {
		return failure
	}
	paths := target.Paths
	if request.Kind == "extract" {
		paths = []string{target.FromPath}
	}
	for _, relative := range paths {
		_, input, failure := p.mcpAuthorizedPath(MCPScopeRead, target.FromSource, relative)
		if failure != nil {
			return failure
		}
		if finderArchivePathsOverlap(input, destination) {
			return finderMCPArchiveError(state.ErrFinderPath)
		}
		if request.Kind == "archive" {
			if failure := p.RequireSubtree(MCPScopeRead, target.FromSource, relative); failure != nil {
				return failure
			}
		}
	}
	if request.ConflictPolicy == "overwrite" {
		if failure := p.RequirePath(MCPScopeModify, target.ToSource, target.ToPath); failure != nil {
			return failure
		}
		return p.RequirePath(MCPScopeDelete, target.ToSource, target.ToPath)
	}
	return nil
}

func finderArchivePathsOverlap(first, second string) bool {
	if mcpWithin(filepath.ToSlash(first), filepath.ToSlash(second)) || mcpWithin(filepath.ToSlash(second), filepath.ToSlash(first)) {
		return true
	}
	// Case-insensitive filesystems and filesystem aliases can give the same
	// incumbent distinct spellings without involving a symbolic link.
	return finderArchivePathHasAncestor(first, second) || finderArchivePathHasAncestor(second, first)
}

func finderArchivePathHasAncestor(candidate, ancestor string) bool {
	incumbent, err := os.Lstat(ancestor)
	if err != nil {
		return false
	}
	for current := candidate; ; current = filepath.Dir(current) {
		if info, err := os.Lstat(current); err == nil && os.SameFile(info, incumbent) {
			return true
		}
		if current == filepath.Dir(current) || !incumbent.IsDir() {
			return false
		}
	}
}

func finderMCPArchiveError(err error) *MCPError {
	if err == nil {
		return nil
	}
	var failure *MCPError
	if errors.As(err, &failure) {
		return failure
	}
	status, _ := state.FinderJobError(err)
	switch status {
	case http.StatusBadRequest:
		return &MCPError{Code: "PATH_INVALID", Message: "Use distinct, canonical Finder paths below the source root.", NextAction: "check_path"}
	case http.StatusForbidden:
		return mcpPermissionDenied()
	case http.StatusNotFound:
		return &MCPError{Code: "NOT_FOUND", Message: "Finder could not find the requested item.", NextAction: "check_path"}
	case http.StatusConflict, http.StatusUnprocessableEntity:
		return &MCPError{Code: "CONFLICT", Message: "The request conflicts with the current Finder item or job.", NextAction: "check_status"}
	case http.StatusRequestEntityTooLarge:
		return &MCPError{Code: "LIMIT_EXCEEDED", Message: "The archive exceeds Finder's processing limits.", NextAction: "reduce_archive_size"}
	case state.FinderJobArchiveUnsafeCode:
		return &MCPError{Code: "ARCHIVE_UNSAFE", Message: "The archive contains unsafe or invalid entries.", NextAction: "check_archive"}
	case http.StatusInsufficientStorage:
		return &MCPError{Code: "QUOTA_EXCEEDED", Message: "The destination has insufficient capacity.", NextAction: "check_quota"}
	case http.StatusServiceUnavailable:
		return &MCPError{Code: "SOURCE_OFFLINE", Message: "Finder source is unavailable.", Retryable: true, NextAction: "check_source"}
	default:
		return mcpInternalError()
	}
}

package web

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

type mcpJobMutationArgs struct {
	RequestID      string `json:"request_id"`
	ConflictPolicy string `json:"on_conflict"`
	Items          []struct {
		Source     string `json:"source"`
		Path       string `json:"path"`
		FromSource string `json:"from_source"`
		FromPath   string `json:"from_path"`
		ToSource   string `json:"to_source"`
		ToPath     string `json:"to_path"`
		TrashID    string `json:"trash_id"`
		RestoreTo  string `json:"restore_to"`
	} `json:"items"`
	DryRun         bool   `json:"dry_run"`
	Permanent      bool   `json:"permanent"`
	ConfirmationID string `json:"confirmation_id"`
}

type mcpDirectoryArgs struct {
	Source    string `json:"source"`
	Path      string `json:"path"`
	Recursive bool   `json:"recursive"`
}

var mcpJobsTrashItemSchema = mcpJobsObject(map[string]any{
	"trash_id": mcpJobsString(), "source": mcpJobsString(), "original_path": mcpJobsString(),
	"deleted_at": mcpJobsString(), "size": mcpJobsInt(), "is_directory": mcpJobsBool(),
}, "trash_id", "source", "original_path", "deleted_at", "size", "is_directory")

func init() {
	transfer := mcpJobsObject(map[string]any{
		"from_source": mcpJobsString(), "from_path": mcpJobsString(), "to_source": mcpJobsString(), "to_path": mcpJobsString(),
	}, "from_source", "from_path", "to_source", "to_path")
	transferArgs := mcpJobsObject(map[string]any{
		"items": mcpJobsBatch(transfer), "on_conflict": mcpJobsEnum("error", "rename", "skip", "overwrite", "merge"),
	}, "items")
	mcpRegisterJobMutation("move_item", "move", "Move or rename Finder items, including across sources.",
		[]MCPScope{MCPScopeRead, MCPScopeCreate, MCPScopeModify, MCPScopeDelete}, transferArgs)
	mcpRegisterJobMutation("copy_item", "copy", "Copy Finder files or directories with their extended attributes.",
		[]MCPScope{MCPScopeRead, MCPScopeCreate}, transferArgs)
	mcpRegisterJobMutation("restore_item", "restore", "Restore selected trash items without overwriting their destinations.",
		[]MCPScope{MCPScopeRead, MCPScopeCreate}, mcpJobsObject(map[string]any{
			"items": mcpJobsBatch(mcpJobsObject(map[string]any{
				"trash_id": mcpJobsString(), "restore_to": mcpJobsString(),
			}, "trash_id")),
		}, "items"))
	previewItem := mcpJobsObject(map[string]any{
		"source": mcpJobsString(), "path": mcpJobsString(), "trash_id": mcpJobsString(), "size": mcpJobsNullable(mcpJobsInt()),
		"shares": mcpJobsNullable(mcpJobsInt()),
	}, "source", "path", "size", "shares")
	previewFields := map[string]any{
		"items": mcpJobsArray(previewItem), "count": mcpJobsInt(), "size": mcpJobsNullable(mcpJobsInt()),
		"confirmation_url": mcpJobsString(),
	}
	deletionOutput := map[string]any{
		"type": "object",
		"oneOf": []map[string]any{
			mcpJobsAcceptedSchema, mcpJobsObject(previewFields, "items", "count", "size"),
		},
	}
	RegisterMCPTool(MCPTool{
		Name: "delete_item", Description: "Preview deletion, move items to trash, or purge approved trash IDs.",
		Scopes: []MCPScope{MCPScopeDelete}, Annotations: MCPToolAnnotations{DestructiveHint: true},
		InputSchema: mcpJobsObject(map[string]any{
			"items": mcpJobsBatch(map[string]any{"oneOf": []map[string]any{
				mcpJobsObject(map[string]any{"source": mcpJobsString(), "path": mcpJobsString()}, "source", "path"),
				mcpJobsObject(map[string]any{"trash_id": mcpJobsString()}, "trash_id"),
			}}),
			"permanent": mcpJobsBool(), "dry_run": mcpJobsBool(), "confirmation_id": mcpJobsString(),
		}, "items"),
		OutputSchema: deletionOutput,
		RequiresRequestID: func(raw json.RawMessage) bool {
			var a mcpJobMutationArgs
			return json.Unmarshal(raw, &a) != nil || !a.DryRun
		},
		Authorize:       mcpAuthorizeDeletion,
		ReplayAuthorize: mcpReplayJobSubmission,
		Handler:         mcpDeleteItems,
	})
	RegisterMCPTool(MCPTool{
		Name: "list_trash", Description: "List recoverable items in the part of Finder trash visible to this grant.",
		Scopes: []MCPScope{MCPScopeRead}, Annotations: MCPToolAnnotations{ReadOnlyHint: true},
		InputSchema:  mcpJobsObject(mcpJobsPageArgs(map[string]any{"source": mcpJobsString()})),
		OutputSchema: mcpJobsPageSchema(mcpJobsTrashItemSchema), Handler: mcpListTrash,
	})
	RegisterMCPTool(MCPTool{
		Name: "create_directory", Description: "Create a directory and optionally any missing parent directories.",
		Scopes: []MCPScope{MCPScopeCreate}, Annotations: MCPToolAnnotations{IdempotentHint: true},
		InputSchema: mcpJobsObject(map[string]any{
			"source": mcpJobsString(), "path": mcpJobsString(), "recursive": mcpJobsBool(),
		}, "source", "path"),
		OutputSchema: mcpJobsObject(map[string]any{"source": mcpJobsString(), "path": mcpJobsString()}, "source", "path"),
		Authorize:    mcpAuthorizeDirectory,
		Handler:      mcpCreateDirectory,
	})
	RegisterMCPWebRoutes(registerFinderMCPPurgeRoutes)
}

func mcpJobMutationRequest(a mcpJobMutationArgs, kind string) (state.FinderJobRequest, *MCPError) {
	req := state.FinderJobRequest{RequestID: a.RequestID, Kind: kind, ConfirmationID: a.ConfirmationID}
	if kind == "copy" || kind == "move" {
		req.ConflictPolicy = a.ConflictPolicy
		if req.ConflictPolicy == "" {
			req.ConflictPolicy = "error"
		}
	}
	if len(a.Items) == 0 || len(a.Items) > 1000 {
		return req, mcpInvalidArguments()
	}
	for _, item := range a.Items {
		var t state.CopyTarget
		switch kind {
		case "copy", "move":
			t = state.CopyTarget{FromSource: item.FromSource, FromPath: item.FromPath, ToSource: item.ToSource, ToPath: item.ToPath}
		case "trash":
			if item.TrashID != "" {
				return req, mcpInvalidArguments()
			}
			t = state.CopyTarget{FromSource: item.Source, FromPath: item.Path}
		case "purge", "restore":
			if item.Source != "" || item.Path != "" {
				return req, mcpInvalidArguments()
			}
			if id, e := uuid.Parse(item.TrashID); e != nil || id == uuid.Nil || id.String() != item.TrashID {
				return req, mcpInvalidArguments()
			}
			t = state.CopyTarget{TrashID: item.TrashID, ToPath: item.RestoreTo}
		}
		req.Items = append(req.Items, t)
	}
	return req, nil
}

func mcpRegisterJobMutation(name, kind, description string, scopes []MCPScope, input map[string]any) {
	RegisterMCPTool(MCPTool{
		Name: name, Description: description, Scopes: scopes, Annotations: MCPToolAnnotations{DestructiveHint: true},
		InputSchema: input, OutputSchema: mcpJobsAcceptedSchema, ReplayAuthorize: mcpReplayJobSubmission,
		Authorize: func(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) *MCPError {
			var a mcpJobMutationArgs
			if json.Unmarshal(raw, &a) != nil {
				return mcpInvalidArguments()
			}
			req, failure := mcpJobMutationRequest(a, kind)
			if failure != nil {
				return failure
			}
			return mcpJobsFailure(state.AuthorizeFinderMCPJobSubmission(ctx, p.User, p.GrantRef(), req.Kind, req.Items))
		},
		Handler: func(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
			var a mcpJobMutationArgs
			if json.Unmarshal(raw, &a) != nil {
				return MCPToolResult{}, mcpInvalidArguments()
			}
			req, failure := mcpJobMutationRequest(a, kind)
			if failure != nil {
				return MCPToolResult{}, failure
			}
			return mcpSubmitJob(ctx, p, req)
		},
	})
}

func mcpReplayJobSubmission(ctx context.Context, p *MCPPrincipal, _ json.RawMessage, result MCPToolResult) *MCPError {
	id, ok := result.StructuredContent["job_id"].(string)
	if !ok {
		return nil
	}
	_, failure := mcpJobLookup(ctx, p, id, "submission")
	return failure
}

func mcpSubmitJob(ctx context.Context, p *MCPPrincipal, req state.FinderJobRequest) (MCPToolResult, *MCPError) {
	req.GrantRef = p.GrantRef()
	j, err := state.CreateFinderJobContext(ctx, p.User, req)
	if err != nil {
		return MCPToolResult{}, mcpJobsFailure(err)
	}
	return MCPToolResult{StructuredContent: map[string]any{"job_id": j.ID, "state": j.State}}, nil
}

func mcpDecodeDeletion(p *MCPPrincipal, raw json.RawMessage) (mcpJobMutationArgs, state.FinderJobRequest, *MCPError) {
	var a mcpJobMutationArgs
	if json.Unmarshal(raw, &a) != nil {
		return a, state.FinderJobRequest{}, mcpInvalidArguments()
	}
	kind := "trash"
	if a.Permanent {
		if fail := p.RequireScopes(MCPScopePurge); fail != nil {
			return a, state.FinderJobRequest{}, fail
		}
		kind = "purge"
	}
	if a.ConfirmationID != "" && (!a.Permanent || a.DryRun) {
		return a, state.FinderJobRequest{}, mcpInvalidArguments()
	}
	req, failure := mcpJobMutationRequest(a, kind)
	return a, req, failure
}

func mcpAuthorizeDeletion(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) *MCPError {
	_, req, fail := mcpDecodeDeletion(p, raw)
	if fail != nil {
		return fail
	}
	return mcpJobsFailure(state.AuthorizeFinderMCPJobSubmission(ctx, p.User, p.GrantRef(), req.Kind, req.Items))
}

func mcpDeleteItems(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	a, req, failure := mcpDecodeDeletion(p, raw)
	if failure != nil {
		return MCPToolResult{}, failure
	}
	if !a.DryRun {
		return mcpSubmitJob(ctx, p, req)
	}
	items, id, err := state.PreviewFinderMCPDeletion(ctx, p.User, p.GrantRef(), req.Items, a.Permanent)
	if err != nil {
		return MCPToolResult{}, mcpJobsFailure(err)
	}
	var total int64
	for _, t := range items {
		total += t.Size
	}
	result := map[string]any{"items": items, "count": len(items), "size": total}
	if id != "" {
		result["confirmation_url"] = strings.TrimRight(settings.Config.Http.BaseURL, "/") + finderMCPPurgePublicPath + id
	}
	return MCPToolResult{StructuredContent: result}, nil
}

func mcpListTrash(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	var q mcpJobQuery
	if json.Unmarshal(raw, &q) != nil {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	if q.Source != "" && !p.CanSeeSource(q.Source) {
		return MCPToolResult{}, mcpPermissionDenied()
	}
	ctx, err := state.FinderMCPJobContext(ctx, p.User.ID, p.GrantRef())
	if err != nil {
		return MCPToolResult{}, mcpJobsFailure(err)
	}
	rows := make([]map[string]any, 0)
	for first := ""; ; {
		page, next, err := state.FinderTrashList(p.User, q.Source, first)
		if err != nil {
			return MCPToolResult{}, mcpJobsFailure(err)
		}
		for _, item := range page {
			if state.FinderMCPTrashVisible(ctx, p.User, p.GrantRef(), item) != nil {
				continue
			}
			rows = append(rows, map[string]any{
				"trash_id": item.ID, "source": item.Source, "original_path": item.Path,
				"deleted_at": item.DeletedAt, "size": item.Size, "is_directory": item.IsDir,
			})
		}
		if next == "" {
			break
		}
		first = next
	}
	page, next, failure := mcpJobsPaginate(p, "list_trash", q, mcpJobsDigest(rows), rows)
	return MCPToolResult{StructuredContent: map[string]any{"items": page, "truncated": next != nil, "next_cursor": next}}, failure
}

func mcpAuthorizeDirectory(_ context.Context, p *MCPPrincipal, raw json.RawMessage) *MCPError {
	var a mcpDirectoryArgs
	if json.Unmarshal(raw, &a) != nil {
		return mcpInvalidArguments()
	}
	if a.Path == "/" {
		return mcpJobsFailure(state.ErrFinderPath)
	}
	return p.RequirePath(MCPScopeCreate, a.Source, a.Path)
}

func mcpCreateDirectory(ctx context.Context, p *MCPPrincipal, raw json.RawMessage) (MCPToolResult, *MCPError) {
	var a mcpDirectoryArgs
	if json.Unmarshal(raw, &a) != nil {
		return MCPToolResult{}, mcpInvalidArguments()
	}
	err := state.MakeFinderMCPDirectory(ctx, p.User, p.GrantRef(), a.Source, a.Path, a.Recursive)
	if errors.Is(err, state.ErrFinderParent) {
		return MCPToolResult{}, mcpJobProblem(422)
	}
	if err != nil {
		return MCPToolResult{}, mcpJobsFailure(err)
	}
	return MCPToolResult{StructuredContent: map[string]any{"source": a.Source, "path": a.Path}}, nil
}

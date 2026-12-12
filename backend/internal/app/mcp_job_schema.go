package app

import (
	"context"
	"maps"
	"regexp"
)

var mcpTrashIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func mcpJobTyped(kind string) map[string]any { return map[string]any{"type": kind} }

func mcpJobNullable(schema map[string]any) map[string]any {
	return map[string]any{"anyOf": []map[string]any{schema, mcpJobTyped("null")}}
}

func mcpJobArray(item map[string]any, max int) map[string]any {
	result := map[string]any{"type": "array", "items": item}
	if max > 0 {
		result["minItems"], result["maxItems"] = 1, max
	}
	return result
}

func mcpJobEnum(values ...string) map[string]any {
	return map[string]any{"type": "string", "enum": values}
}

func mcpJobPageSchema(item map[string]any) map[string]any {
	return mcpObject(map[string]any{"items": mcpJobArray(item, 0), "truncated": mcpJobTyped("boolean"),
		"next_cursor": mcpJobNullable(mcpJobTyped("string"))}, "items", "truncated", "next_cursor")
}

func (a *App) mcpJobTools() []mcpTool {
	str, integer, boolean := mcpJobTyped("string"), mcpJobTyped("integer"), mcpJobTyped("boolean")
	uuid := map[string]any{"type": "string", "format": "uuid", "pattern": "^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"}
	opaqueTrashID := map[string]any{"type": "string", "pattern": mcpTrashIDPattern.String()}
	date := map[string]any{"type": "string", "format": "date-time"}
	displayPath := map[string]any{"type": "string", "minLength": 1, "pattern": "^/"}
	limit := map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "default": 50}
	accepted := mcpObject(map[string]any{"job_id": uuid, "state": mcpJobEnum("queued")}, "job_id", "state")
	summaryProps := map[string]any{"job_id": uuid, "state": str, "kind": str, "updated_at": date, "actions": mcpJobArray(str, 0)}
	summaryRequired := []string{"job_id", "state", "kind", "updated_at", "actions"}
	item := mcpObject(map[string]any{"ordinal": integer, "state": str, "source": str, "path": displayPath,
		"error": mcpJobNullable(str), "to_source": str, "to_path": displayPath, "trash_id": opaqueTrashID},
		"ordinal", "state", "source", "path", "error")
	conflict := mcpObject(map[string]any{"ordinal": integer, "token": str, "source": str, "path": displayPath,
		"target_kind": str, "choices": mcpJobArray(str, 0)}, "ordinal", "token", "source", "path", "target_kind", "choices")
	statusProps := maps.Clone(summaryProps)
	maps.Copy(statusProps, map[string]any{"completed_items": integer, "total_items": integer, "copied_bytes": integer,
		"total_bytes": mcpJobNullable(integer), "percent": mcpJobNullable(mcpJobTyped("number")),
		"error": mcpJobNullable(str), "conflict": mcpJobNullable(conflict), "items": mcpJobArray(item, 0),
		"truncated": boolean, "next_cursor": mcpJobNullable(str)})
	statusRequired := append(summaryRequired[:len(summaryRequired):len(summaryRequired)],
		"completed_items", "total_items", "copied_bytes", "total_bytes", "percent", "error", "conflict", "items", "truncated", "next_cursor")
	controlProps := maps.Clone(statusProps)
	controlProps["restore_job_id"] = uuid

	transferItem := mcpObject(map[string]any{"from_source": str, "from_path": displayPath, "to_source": str, "to_path": displayPath},
		"from_source", "from_path", "to_source", "to_path")
	transfer := mcpObject(map[string]any{"request_id": uuid, "items": mcpJobArray(transferItem, 1000),
		"on_conflict": mcpJobEnum("rename", "skip", "overwrite", "merge")}, "request_id", "items")
	trashPath := mcpObject(map[string]any{"source": str, "path": displayPath}, "source", "path")
	trashID := mcpObject(map[string]any{"trash_id": opaqueTrashID}, "trash_id")
	deleteItem := map[string]any{"oneOf": []map[string]any{trashPath, trashID}}
	deleteArgs := mcpObject(map[string]any{"request_id": uuid, "items": mcpJobArray(deleteItem, 1000), "permanent": boolean,
		"dry_run": boolean, "confirmation_id": uuid}, "items")
	deleteArgs["if"] = map[string]any{"properties": map[string]any{"dry_run": map[string]any{"const": true}}, "required": []string{"dry_run"}}
	deleteArgs["else"] = map[string]any{"required": []string{"request_id"}}
	previewItem := mcpObject(map[string]any{"source": str, "path": displayPath, "size": integer, "shares": integer, "trash_id": opaqueTrashID},
		"source", "path", "size", "shares")
	preview := mcpObject(map[string]any{"items": mcpJobArray(previewItem, 1000), "count": integer, "size": integer,
		"confirmation_url": map[string]any{"type": "string", "format": "uri"}}, "items", "count", "size")
	trashListItem := mcpObject(map[string]any{"trash_id": opaqueTrashID, "source": str, "original_path": displayPath,
		"deleted_at": date, "size": integer, "is_directory": boolean},
		"trash_id", "source", "original_path", "deleted_at", "size", "is_directory")
	restoreItem := mcpObject(map[string]any{"trash_id": opaqueTrashID, "restore_to": displayPath}, "trash_id")
	archiveConflict := mcpJobEnum("rename", "skip")

	mutate := func(name, description string, input, output map[string]any, scopes ...string) mcpTool {
		return mcpTool{Name: name, Description: description, InputSchema: input, OutputSchema: output,
			Scopes: append([]string{mcpJobRead}, scopes...), Mutating: true, Run: a.runMCPJob(name)}
	}
	read := func(name, description string, input, output map[string]any,
		run func(context.Context, mcpGrant, map[string]any) (map[string]any, error),
	) mcpTool {
		return mcpTool{Name: name, Description: description, InputSchema: input, OutputSchema: output,
			Scopes: []string{mcpJobRead}, Run: run}
	}
	return []mcpTool{
		mutate("create_directory", "Create a Finder directory", mcpObject(map[string]any{"request_id": uuid,
			"source": str, "path": displayPath, "recursive": boolean}, "request_id", "source", "path"), trashPath, mcpJobCreate),
		mutate("move_item", "Move items through a Finder job", transfer, accepted, mcpJobCreate, mcpJobDelete),
		mutate("copy_item", "Copy items through a Finder job", transfer, accepted, mcpJobCreate),
		mutate("delete_item", "Move items to Trash or purge browser-approved Trash items", deleteArgs,
			map[string]any{"type": "object", "oneOf": []map[string]any{accepted, preview}}),
		read("list_trash", "List visible items in the current account's Trash", mcpObject(map[string]any{
			"source": str, "limit": limit, "cursor": str}), mcpJobPageSchema(trashListItem), a.mcpListTrash),
		mutate("restore_item", "Restore items from Finder Trash", mcpObject(map[string]any{
			"request_id": uuid, "items": mcpJobArray(restoreItem, 1000)}, "request_id", "items"), accepted, mcpJobCreate),
		mutate("compress_items", "Create a ZIP or tar.gz archive", mcpObject(map[string]any{"request_id": uuid, "source": str,
			"paths": mcpJobArray(displayPath, 10000), "dest_path": displayPath, "format": mcpJobEnum("zip", "tar.gz"),
			"on_conflict": archiveConflict}, "request_id", "source", "paths", "dest_path", "format"), accepted, mcpJobCreate),
		mutate("extract_archive", "Extract an archive to a Finder directory", mcpObject(map[string]any{"request_id": uuid,
			"source": str, "archive_path": displayPath, "dest_path": displayPath, "on_conflict": archiveConflict},
			"request_id", "source", "archive_path", "dest_path"), accepted, mcpJobCreate),
		mutate("trigger_reindex", "Queue a directory search reindex", mcpObject(map[string]any{"request_id": uuid, "source": str,
			"path": displayPath}, "request_id", "source"), accepted, mcpJobAdmin),
		read("list_jobs", "List visible Finder jobs", mcpObject(map[string]any{"source": str, "kind": str, "state": str,
			"limit": limit, "cursor": str}), mcpJobPageSchema(mcpObject(summaryProps, summaryRequired...)), a.mcpListJobs),
		read("get_job_status", "Read a Finder job and its per-item outcomes", mcpObject(map[string]any{"job_id": uuid,
			"limit": limit, "cursor": str}, "job_id"), mcpObject(statusProps, statusRequired...), a.mcpGetJobStatus),
		{Name: "control_job", Description: "Control a Finder job or undo committed items", Scopes: []string{mcpJobRead}, Mutating: true,
			InputSchema: mcpObject(map[string]any{"request_id": uuid, "job_id": uuid,
				"action": mcpJobEnum("pause", "resume", "restart", "cancel", "resolve", "retarget", "undo"), "token": str,
				"choice": mcpJobEnum("keepBoth", "skip", "replace", "merge"), "apply_all": boolean, "ordinal": integer,
				"destination": displayPath}, "request_id", "job_id", "action"),
			OutputSchema: mcpObject(controlProps, statusRequired...), Run: a.mcpControlJob},
	}
}

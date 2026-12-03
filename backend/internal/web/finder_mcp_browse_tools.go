package web

import (
	"context"
	"encoding/json"

	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
)

var finderBrowseSorts = []string{"name", "name_desc", "size", "size_desc", "modified", "modified_desc", "path", "path_desc"}

func finderBrowseObject(properties map[string]any, required ...string) map[string]any {
	result := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		result["required"] = required
	}
	return result
}

func finderBrowseArray(item map[string]any) map[string]any {
	return map[string]any{"type": "array", "items": item}
}

func finderBrowseItems(item map[string]any) map[string]any {
	return finderBrowseObject(map[string]any{"items": finderBrowseArray(item)}, "items")
}

func finderBrowsePageSchema(item map[string]any) map[string]any {
	return finderBrowseObject(map[string]any{
		"items": finderBrowseArray(item), "truncated": map[string]any{"type": "boolean"},
		"next_cursor": map[string]any{"type": []string{"string", "null"}},
	}, "items", "truncated", "next_cursor")
}

func finderBrowseAuthorizeRead(_ context.Context, p *MCPPrincipal, raw json.RawMessage) *MCPError {
	var args finderBrowseArgs
	if json.Unmarshal(raw, &args) != nil {
		return mcpInvalidArguments()
	}
	failure := p.RequirePath(MCPScopeRead, args.Source, args.Path)
	if failure != nil && args.Cursor != "" && failure.Code == "PERMISSION_DENIED" {
		return finderBrowseCursorExpired()
	}
	return failure
}

func init() {
	state.RegisterFinderReindexExecutor(finderBrowseExecuteReindex)

	text := map[string]any{"type": "string"}
	name := map[string]any{"type": "string", "minLength": 1}
	finderPath := map[string]any{"type": "string", "minLength": 1, "description": "Canonical path starting at / in the account's source scope."}
	boolean := map[string]any{"type": "boolean"}
	integer := map[string]any{"type": "integer"}
	nonnegative := map[string]any{"type": "integer", "minimum": 0}
	dateTime := map[string]any{"type": "string", "format": "date-time"}
	nullableDateTime := map[string]any{"type": []string{"string", "null"}, "format": "date-time"}
	nullableText := map[string]any{"type": []string{"string", "null"}}
	nullableInteger := map[string]any{"type": []string{"integer", "null"}}
	sortBy := map[string]any{"type": "string", "enum": finderBrowseSorts, "default": "name"}
	limit := map[string]any{"type": "integer", "minimum": 1, "maximum": 500, "default": 100}

	readScope := []MCPScope{MCPScopeRead}
	adminScope := []MCPScope{MCPScopeAdmin}
	readOnly := MCPToolAnnotations{ReadOnlyHint: true}

	rowProperties := func() map[string]any {
		return map[string]any{
			"source": name, "path": finderPath, "name": text, "type": map[string]any{"enum": []string{"file", "directory", "other"}},
			"mime": nullableText, "size": nullableInteger, "modified_at": dateTime,
		}
	}
	rowRequired := []string{"source", "path", "name", "type", "mime", "size", "modified_at"}
	row := finderBrowseObject(rowProperties(), rowRequired...)
	info := rowProperties()
	info["version"], info["hash"] = nullableText, nullableText
	info["media"] = map[string]any{
		"type": []string{"object", "null"}, "properties": map[string]any{"kind": text, "width": integer, "height": integer, "format": text},
		"required": []string{"kind"}, "additionalProperties": false,
	}
	info["effective_permissions"] = finderBrowseObject(map[string]any{
		"read": boolean, "create": boolean, "modify": boolean, "delete": boolean,
		"share": boolean, "download": boolean, "purge": boolean, "admin": boolean,
	}, "read", "create", "modify", "delete", "share", "download", "purge", "admin")

	ruleSet := finderBrowseObject(map[string]any{"users": finderBrowseArray(text), "groups": finderBrowseArray(text)}, "users", "groups")
	subject := finderBrowseObject(map[string]any{
		"type": map[string]any{"enum": []string{"user", "group"}}, "name": name,
	}, "type", "name")
	permission := map[string]any{"enum": []string{"allow", "deny", "inherit"}}

	for _, tool := range []MCPTool{
		{
			Name: "list_sources", Description: "List visible Finder sources, availability and read-only status.",
			Scopes: readScope, Annotations: readOnly, Handler: finderBrowseListSources,
			InputSchema: finderBrowseObject(map[string]any{}),
			OutputSchema: finderBrowseItems(finderBrowseObject(map[string]any{
				"source": name, "available": boolean, "read_only": boolean,
			}, "source", "available", "read_only")),
		},
		{
			Name: "list_directory", Description: "List direct children in stable pages. Unknown or restricted folder sizes are null.",
			Scopes: readScope, Annotations: readOnly, Handler: finderBrowseListDirectory, Authorize: finderBrowseAuthorizeRead,
			InputSchema:  finderBrowseObject(map[string]any{"source": name, "path": finderPath, "sort": sortBy, "limit": limit, "cursor": text}, "source", "path"),
			OutputSchema: finderBrowsePageSchema(row),
		},
		{
			Name: "get_item_info", Description: "Read file or folder metadata and effective Finder permissions. SHA-256 is included by default for regular files up to 10 MiB.",
			Scopes: readScope, Annotations: readOnly, Handler: finderBrowseGetItem, Authorize: finderBrowseAuthorizeRead,
			InputSchema:  finderBrowseObject(map[string]any{"source": name, "path": finderPath, "include_hash": boolean}, "source", "path"),
			OutputSchema: finderBrowseObject(info, append(rowRequired, "media", "version", "hash", "effective_permissions")...),
		},
		{
			Name: "search_files", Description: "Search indexed names in visible source subtrees with size, type and modification-date filters.",
			Scopes: readScope, Annotations: readOnly, Handler: finderBrowseSearch,
			InputSchema: finderBrowseObject(map[string]any{
				"query": text, "source": name, "path_prefix": finderPath,
				"type":     map[string]any{"type": "string", "description": "file, directory, MIME type, or MIME family such as image."},
				"min_size": nonnegative, "max_size": nonnegative, "modified_after": dateTime, "modified_before": dateTime,
				"sort": sortBy, "limit": limit, "cursor": text,
			}, "query"),
			OutputSchema: finderBrowsePageSchema(row),
		},
		{
			Name: "get_index_status", Description: "Read index availability and, where the full source is visible, its last scan time and revision.",
			Scopes: readScope, Annotations: readOnly, Handler: finderBrowseIndexStatus,
			InputSchema: finderBrowseObject(map[string]any{"source": name}),
			OutputSchema: finderBrowseItems(finderBrowseObject(map[string]any{
				"source": name, "state": text, "last_scan_at": nullableDateTime, "index_version": nullableInteger,
			}, "source", "state", "last_scan_at", "index_version")),
		},
		{
			Name: "trigger_reindex", Description: "Queue a persistent background scan for an authorized directory or source.",
			Scopes: adminScope, Annotations: MCPToolAnnotations{DestructiveHint: true},
			Handler: finderBrowseTriggerReindex, Authorize: finderBrowseAuthorizeReindex,
			InputSchema:  finderBrowseObject(map[string]any{"source": name, "path": finderPath}, "source"),
			OutputSchema: finderBrowseObject(map[string]any{"job_id": name, "state": name}, "job_id", "state"),
		},
		{
			Name: "get_quota_usage", Description: "Read quota limits and usage for fully visible account scopes and folder quotas.",
			Scopes: readScope, Annotations: readOnly, Handler: finderBrowseQuotaUsage,
			InputSchema: finderBrowseObject(map[string]any{"source": name}),
			OutputSchema: finderBrowseItems(finderBrowseObject(map[string]any{
				"source": name, "path": finderPath, "kind": text, "limit_bytes": nullableInteger,
				"used_bytes": integer, "reserved_bytes": integer, "remaining_bytes": nullableInteger, "meter": text, "measurement_status": text,
			}, "source", "path", "kind", "limit_bytes", "used_bytes", "reserved_bytes", "remaining_bytes", "meter", "measurement_status")),
		},
		{
			Name: "get_access_rules", Description: "Read explicit user and group access rules at an administrative path.",
			Scopes: adminScope, Annotations: readOnly, Handler: finderBrowseGetAccess, Authorize: finderBrowseAuthorizeAccess(false),
			InputSchema: finderBrowseObject(map[string]any{"source": name, "path": finderPath}, "source", "path"),
			OutputSchema: finderBrowseObject(map[string]any{
				"source": name, "path": finderPath, "allow": ruleSet, "deny": ruleSet, "deny_all": boolean,
				"explicit": boolean, "source_deny_by_default": boolean,
			}, "source", "path", "allow", "deny", "deny_all", "explicit", "source_deny_by_default"),
		},
		{
			Name: "set_access_rule", Description: "Set a user's or group's exact path rule to allow, deny or inherit.",
			Scopes: adminScope, Annotations: MCPToolAnnotations{DestructiveHint: true, IdempotentHint: true},
			Handler: finderBrowseSetAccess, Authorize: finderBrowseAuthorizeAccess(true),
			InputSchema: finderBrowseObject(map[string]any{
				"source": name, "path": finderPath, "subject": subject, "permissions": permission,
			}, "source", "path", "subject", "permissions"),
			OutputSchema: finderBrowseObject(map[string]any{
				"source": name, "path": finderPath, "subject": subject, "permissions": permission,
			}, "source", "path", "subject", "permissions"),
		},
	} {
		RegisterMCPTool(tool)
	}
}

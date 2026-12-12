package app

import "encoding/json"

const (
	mcpBrowseRead  = "finder:read"
	mcpBrowseAdmin = "finder:admin"
)

func (a *App) mcpBrowseTools() []mcpTool {
	str := mcpBrowseType("string")
	date := map[string]any{"type": "string", "format": "date-time"}
	dateOrNull := map[string]any{"type": []string{"string", "null"}, "format": "date-time"}
	integerOrNull := mcpBrowseNullable("integer")
	boolType := mcpBrowseType("boolean")
	itemFields := mcpBrowseItemFields()
	directory := mcpBrowsePageInput()
	directory["source"], directory["path"] = mcpBrowseNonempty(), mcpBrowsePath()
	search := mcpBrowsePageInput()
	search["query"], search["source"], search["path_prefix"] = mcpBrowseNonempty(), mcpBrowseNonempty(), mcpBrowsePath()
	search["type"] = mcpBrowseEnum("file", "directory", "other")
	search["min_size"], search["max_size"] = mcpBrowseBytes(), mcpBrowseBytes()
	search["modified_after"], search["modified_before"] = date, date
	info := mcpBrowseItemFields()
	info["media"] = map[string]any{
		"type": []string{"object", "null"}, "additionalProperties": false,
		"properties": map[string]any{"has_preview": boolType}, "required": []string{"has_preview"},
	}
	info["version"], info["hash"] = mcpBrowseNullable("string"), mcpBrowseNullable("string")
	rights := []string{"read", "create", "modify", "delete", "share", "download", "purge", "admin"}
	rightFields := make(map[string]any, len(rights))
	for _, right := range rights {
		rightFields[right] = boolType
	}
	info["effective_permissions"] = mcpObject(rightFields, rights...)
	subject := mcpObject(map[string]any{
		"type": mcpBrowseEnum("user", "group"), "name": mcpBrowseNonempty(),
	}, "type", "name")
	ruleFields := map[string]any{
		"source": mcpBrowseNonempty(), "path": mcpBrowsePath(), "subject": subject,
		"permissions": mcpBrowseEnum("allow", "deny", "inherit"),
	}
	ruleInput := map[string]any{
		"source": ruleFields["source"], "path": ruleFields["path"],
		"subject": subject, "permissions": ruleFields["permissions"],
		"request_id": map[string]any{"type": "string", "format": "uuid",
			"pattern": "^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$"},
	}

	return []mcpTool{
		{
			Name: "list_sources", Description: "List Finder sources visible to the current grant.",
			InputSchema: mcpObject(nil),
			OutputSchema: mcpBrowseItems(mcpObject(map[string]any{
				"source": str, "available": boolType, "read_only": boolType,
			}, "source", "available", "read_only")),
			Scopes: []string{mcpBrowseRead}, Run: a.mcpListSources,
		},
		{
			Name: "list_directory", Description: "List the visible children of a Finder directory.",
			InputSchema:  mcpObject(directory, "source", "path"),
			OutputSchema: mcpBrowsePageSchema(mcpObject(itemFields, mcpBrowseItemKeys...)),
			Scopes:       []string{mcpBrowseRead}, Run: a.mcpListDirectory,
		},
		{
			Name: "get_item_info", Description: "Read item metadata and effective Finder permissions.",
			InputSchema: mcpObject(map[string]any{
				"source": mcpBrowseNonempty(), "path": mcpBrowsePath(), "include_hash": boolType,
			}, "source", "path"),
			OutputSchema: mcpObject(info, append(append([]string(nil), mcpBrowseItemKeys...),
				"media", "version", "hash", "effective_permissions")...),
			Scopes: []string{mcpBrowseRead}, Run: a.mcpGetItemInfo,
		},
		{
			Name: "search_files", Description: "Find accessible entries by filename and metadata.",
			InputSchema:  mcpObject(search, "query"),
			OutputSchema: mcpBrowsePageSchema(mcpObject(itemFields, mcpBrowseItemKeys...)),
			Scopes:       []string{mcpBrowseRead}, Run: a.mcpSearchFiles,
		},
		{
			Name: "get_index_status", Description: "Report the current filename index state of visible sources.",
			InputSchema: mcpObject(map[string]any{"source": mcpBrowseNonempty()}),
			OutputSchema: mcpBrowseItems(mcpObject(map[string]any{
				"source": str, "state": mcpBrowseEnum("ready", "unavailable"),
				"last_scan_at": dateOrNull, "index_version": integerOrNull,
			}, "source", "state", "last_scan_at", "index_version")),
			Scopes: []string{mcpBrowseRead}, Run: a.mcpIndexStatus,
		},
		{
			Name: "get_quota_usage", Description: "Report logical file bytes for each visible source scope.",
			InputSchema: mcpObject(map[string]any{"source": mcpBrowseNonempty()}),
			OutputSchema: mcpBrowseItems(mcpObject(map[string]any{
				"source": str, "path": str, "kind": mcpBrowseEnum("scope"),
				"limit_bytes": integerOrNull, "used_bytes": integerOrNull, "reserved_bytes": mcpBrowseBytes(),
				"remaining_bytes": integerOrNull, "meter": mcpBrowseEnum("index_size"),
				"measurement_status": mcpBrowseEnum("ready", "unavailable"),
			}, "source", "path", "kind", "limit_bytes", "used_bytes", "reserved_bytes",
				"remaining_bytes", "meter", "measurement_status")),
			Scopes: []string{mcpBrowseRead}, Run: a.mcpQuotaUsage,
		},
		{
			Name: "get_access_rules", Description: "Read explicit access rules on a Finder path.",
			InputSchema:  mcpObject(map[string]any{"source": mcpBrowseNonempty(), "path": mcpBrowsePath()}, "source", "path"),
			OutputSchema: mcpBrowseAccessSchema(),
			Scopes:       []string{mcpBrowseAdmin}, Run: a.mcpGetAccessRules,
		},
		{
			Name: "set_access_rule", Description: "Set or remove one user's or group's explicit path rule.",
			InputSchema:  mcpObject(ruleInput, "source", "path", "subject", "permissions", "request_id"),
			OutputSchema: mcpObject(ruleFields, "source", "path", "subject", "permissions"),
			Scopes:       []string{mcpBrowseAdmin}, Mutating: true, Run: a.mcpSetAccessRule,
		},
	}
}

var mcpBrowseItemKeys = []string{"source", "path", "name", "type", "mime", "size", "modified_at"}

func mcpBrowseItemFields() map[string]any {
	return map[string]any{
		"source": mcpBrowseType("string"), "path": mcpBrowseType("string"), "name": mcpBrowseType("string"),
		"type": mcpBrowseEnum("file", "directory", "other"), "mime": mcpBrowseNullable("string"),
		"size": mcpBrowseNullable("integer"), "modified_at": map[string]any{"type": "string", "format": "date-time"},
	}
}

func mcpBrowsePageInput() map[string]any {
	return map[string]any{
		"sort":   mcpBrowseEnum("name", "name_desc", "size", "size_desc", "modified", "modified_desc", "path", "path_desc"),
		"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 500, "default": 100},
		"cursor": mcpBrowseNonempty(),
	}
}

func mcpBrowseType(kind string) map[string]any { return map[string]any{"type": kind} }

func mcpBrowsePath() map[string]any {
	return map[string]any{"type": "string", "pattern": "^/"}
}

func mcpBrowseNonempty() map[string]any { return map[string]any{"type": "string", "minLength": 1} }

func mcpBrowseBytes() map[string]any { return map[string]any{"type": "integer", "minimum": 0} }

func mcpBrowseNullable(kind string) map[string]any {
	return map[string]any{"type": []string{kind, "null"}}
}

func mcpBrowseEnum(values ...string) map[string]any {
	return map[string]any{"type": "string", "enum": values}
}

func mcpBrowseItems(item map[string]any) map[string]any {
	return mcpObject(map[string]any{"items": map[string]any{"type": "array", "items": item}}, "items")
}

func mcpBrowsePageSchema(item map[string]any) map[string]any {
	return mcpObject(map[string]any{
		"items": map[string]any{"type": "array", "items": item}, "truncated": mcpBrowseType("boolean"),
		"next_cursor": mcpBrowseNullable("string"),
	}, "items", "truncated", "next_cursor")
}

func mcpBrowseAccessSchema() map[string]any {
	names := map[string]any{"type": "array", "items": mcpBrowseType("string")}
	subjects := mcpObject(map[string]any{"users": names, "groups": names}, "users", "groups")
	boolType := mcpBrowseType("boolean")
	return mcpObject(map[string]any{
		"source": mcpBrowseType("string"), "path": mcpBrowseType("string"), "allow": subjects,
		"deny": subjects, "deny_all": boolType, "explicit": boolType, "source_deny_by_default": boolType,
	}, "source", "path", "allow", "deny", "deny_all", "explicit", "source_deny_by_default")
}

func mcpBrowseInt(args map[string]any, key string, fallback int64) (int64, error) {
	if args[key] == nil {
		return fallback, nil
	}
	number, ok := args[key].(json.Number)
	if !ok {
		return 0, mcpErr("INVALID_ARGUMENT", key+" must be an integer.")
	}
	value, err := number.Int64()
	if err != nil {
		return 0, mcpErr("INVALID_ARGUMENT", key+" must be an integer in range.")
	}
	return value, nil
}

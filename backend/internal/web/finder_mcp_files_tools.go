package web

func init() {
	stringType := map[string]any{"type": "string"}
	optionalString := map[string]any{"type": []string{"string", "null"}}
	boolType := map[string]any{"type": "boolean"}
	optionalInteger := map[string]any{"type": []string{"integer", "null"}}

	RegisterMCPTool(MCPTool{
		Name:        "read_file",
		Description: "Read a page of UTF-8 text or return a Finder link for binary content.",
		Scopes:      []MCPScope{MCPScopeRead},
		Annotations: MCPToolAnnotations{ReadOnlyHint: true},
		Authorize:   finderMCPAuthorizeReadFile,
		Handler:     finderMCPReadFile,
		InputSchema: finderMCPFileSchema(map[string]any{
			"source": stringType, "path": stringType, "expected_version": stringType,
			"start_line": finderMCPFileIntegerSchema(1, 0), "line_char_offset": finderMCPFileIntegerSchema(0, 0),
			"limit_lines": finderMCPFileIntegerSchema(1, 2000), "max_chars": finderMCPFileIntegerSchema(1, 65536),
			"include_hash": boolType, "include_total_lines": boolType,
		}, "source", "path"),
		OutputSchema: finderMCPFileSchema(map[string]any{
			"source": stringType, "path": stringType, "kind": map[string]any{"enum": []string{"text", "resource"}},
			"version": stringType, "hash": optionalString, "mime_type": stringType,
			"content": optionalString, "total_lines": optionalInteger, "truncated": boolType,
			"next_start_line": optionalInteger, "next_line_char_offset": optionalInteger, "resource_uri": optionalString,
		}, "source", "path", "kind", "version", "hash", "mime_type", "content", "total_lines", "truncated",
			"next_start_line", "next_line_char_offset", "resource_uri"),
	})

	mutationOutput := finderMCPFileSchema(map[string]any{
		"source": stringType, "path": stringType, "version": stringType,
		"hash": stringType, "size": finderMCPFileIntegerSchema(0, 0),
	}, "source", "path", "version", "hash", "size")

	RegisterMCPTool(MCPTool{
		Name:        "write_file",
		Description: "Create a UTF-8 file. Conditional overwrite requires a source that supports atomic comparison and replacement.",
		AnyScopes:   []MCPScope{MCPScopeCreate, MCPScopeModify},
		Annotations: MCPToolAnnotations{DestructiveHint: true},
		Authorize:   finderMCPAuthorizeMutation(false),
		Handler:     finderMCPWriteFile,
		InputSchema: finderMCPFileSchema(map[string]any{
			"source": stringType, "path": stringType, "content": stringType, "overwrite": boolType,
			"expected_version": stringType, "expected_hash": stringType,
		}, "source", "path", "content"),
		OutputSchema: mutationOutput,
	})

	RegisterMCPTool(MCPTool{
		Name:        "edit_file",
		Description: "Replace one exact text match. Set save_as to create a new edited copy in the same source, or omit it for conditional replacement on an exclusive-writer source.",
		Scopes:      []MCPScope{MCPScopeRead},
		AnyScopes:   []MCPScope{MCPScopeCreate, MCPScopeModify},
		Annotations: MCPToolAnnotations{DestructiveHint: true},
		Authorize:   finderMCPAuthorizeMutation(true),
		Handler:     finderMCPEditFile,
		InputSchema: finderMCPFileSchema(map[string]any{
			"source": stringType, "path": stringType, "old_str": map[string]any{"type": "string", "minLength": 1},
			"new_str": stringType, "expected_version": stringType, "expected_hash": stringType,
			"save_as": map[string]any{"type": "string", "minLength": 1, "description": "New path starting with / in the same Finder source."},
		}, "source", "path", "old_str", "new_str"),
		OutputSchema: mutationOutput,
	})
	RegisterMCPResourceReader(finderMCPReadResource)
}

func finderMCPFileSchema(properties map[string]any, required ...string) map[string]any {
	return map[string]any{
		"type": "object", "properties": properties, "required": required, "additionalProperties": false,
	}
}

func finderMCPFileIntegerSchema(minimum, maximum int) map[string]any {
	schema := map[string]any{"type": "integer", "minimum": minimum}
	if maximum > 0 {
		schema["maximum"] = maximum
	}
	return schema
}

package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"finder.local/backend/internal/policy"
)

func (a *App) mcpTools() []mcpTool {
	tools := append(a.mcpBrowseTools(), a.mcpFileTools()...)
	return append(tools, a.mcpJobTools()...)
}

func mcpToolRequirements(tool mcpTool, args map[string]any) [][]string {
	s := func(names ...string) []string {
		for i := range names {
			names[i] = "finder:" + names[i]
		}
		return names
	}
	switch tool.Name {
	case "write_file":
		if args != nil {
			if overwrite, _ := args["overwrite"].(bool); overwrite {
				return [][]string{s("modify")}
			}
			return [][]string{s("create")}
		}
		return [][]string{s("create"), s("modify")}
	case "edit_file":
		if args != nil {
			if saveAs, _ := args["save_as"].(string); saveAs != "" {
				return [][]string{s("read", "create")}
			}
			return [][]string{s("read", "modify")}
		}
		return [][]string{s("read", "create"), s("read", "modify")}
	case "list_shares":
		return [][]string{s("share"), s("revoke")}
	case "get_download_url":
		return [][]string{s("read", "download")}
	case "delete_item":
		if args != nil {
			if permanent, _ := args["permanent"].(bool); permanent {
				return [][]string{s("read", "purge")}
			}
			return [][]string{s("read", "delete")}
		}
		return [][]string{s("read", "delete"), s("read", "purge")}
	case "move_item", "copy_item":
		if args["on_conflict"] == "overwrite" {
			return [][]string{s("read", "create", "modify", "delete")}
		}
		return [][]string{tool.Scopes}
	case "control_job":
		switch args["action"] {
		case "undo":
			return [][]string{s("read", "create")}
		case "resolve":
			if args["choice"] == "replace" {
				return [][]string{s("read", "create", "modify", "delete")}
			}
		}
		return [][]string{s("read", "create"), s("read", "modify"), s("read", "delete"), s("read", "purge"), s("read", "admin")}
	default:
		return [][]string{tool.Scopes}
	}
}

func mcpHasScopes(available map[string]bool, required []string) bool {
	for _, scope := range required {
		if !available[scope] {
			return false
		}
	}
	return true
}

func mcpAllowedScopes(available map[string]bool, choices [][]string) (bool, []string) {
	var needed []string
	for _, scopes := range choices {
		if mcpHasScopes(available, scopes) {
			return true, nil
		}
		missing := make([]string, 0, len(scopes))
		for _, scope := range scopes {
			if !available[scope] {
				missing = append(missing, scope)
			}
		}
		if len(needed) == 0 || len(missing) < len(needed) {
			needed = missing
		}
	}
	return false, needed
}

// Qualify the grant ceilings using live account preferences and projected ACLs.
// A right on a visible descendant can qualify a tool even if the root is read-only by ACL.
func (a *App) mcpVisibleScopes(ctx context.Context, g mcpGrant) (map[string]bool, error) {
	acl, err := a.policy.Snapshot(ctx, g.Actor)
	if err != nil {
		return nil, err
	}
	var rights policy.Action
	for _, name := range a.sourceNames {
		if root, ok := acl.Scope(name); ok {
			rights |= root.Permissions.Mask()
		}
	}
	if rights != policy.All {
		rows, err := a.db.Reader.QueryContext(ctx, `SELECT DISTINCT source,path FROM path_acls
			WHERE user_id=? OR group_id IN (SELECT group_id FROM group_members WHERE user_id=?)`,
			g.Actor.UserID, g.Actor.UserID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var source, target string
			if err := rows.Scan(&source, &target); err != nil {
				return nil, err
			}
			rights |= acl.Rights(source, target)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	var share bool
	if rights&policy.View != 0 && (g.Scopes["finder:share"] || g.Scopes["finder:revoke"]) {
		_, err := checkedShareOwner(ctx, a.db.Reader, g.Actor.UserID)
		if err != nil && !errors.Is(err, errForbidden) {
			return nil, err
		}
		share = err == nil
	}
	live := map[string]bool{
		"finder:read": rights&policy.View != 0, "finder:download": rights&policy.Download != 0,
		"finder:create": rights&policy.Create != 0, "finder:modify": rights&policy.Modify != 0,
		"finder:delete": rights&policy.Delete != 0, "finder:purge": rights&policy.Delete != 0,
		"finder:share": share, "finder:revoke": share, "finder:admin": g.Actor.Admin,
	}
	for scope := range live {
		live[scope] = live[scope] && g.Scopes[scope]
	}
	return live, nil
}

func (a *App) mcpVisibleTools(ctx context.Context, g mcpGrant) ([]map[string]any, error) {
	live, err := a.mcpVisibleScopes(ctx, g)
	if err != nil {
		return nil, err
	}
	catalog := make([]map[string]any, 0, 28)
	for _, tool := range a.mcpTools() {
		if allowed, _ := mcpAllowedScopes(live, mcpToolRequirements(tool, nil)); !allowed {
			continue
		}
		entry := map[string]any{
			"name": tool.Name, "description": tool.Description, "inputSchema": tool.InputSchema,
			"outputSchema": tool.OutputSchema,
		}
		catalog = append(catalog, entry)
	}
	slices.SortFunc(catalog, func(left, right map[string]any) int {
		return strings.Compare(left["name"].(string), right["name"].(string))
	})
	return catalog, nil
}

func (a *App) mcpCall(ctx context.Context, g mcpGrant, version string, req mcpRPCRequest) (mcpRPCReply, int, []string) {
	name, _ := req.params["name"].(string)
	var tool mcpTool
	for _, item := range a.mcpTools() {
		if item.Name == name {
			tool = item
			break
		}
	}
	if tool.Run == nil {
		return mcpRPCFailure(req.id, -32602, "unknown Finder tool"), http.StatusOK, nil
	}
	args := map[string]any{}
	if value, present := req.params["arguments"]; present {
		var ok bool
		args, ok = value.(map[string]any)
		if !ok {
			return mcpRPCFailure(req.id, -32602, "arguments must be an object"), http.StatusOK, nil
		}
	}
	if allowed, missing := mcpAllowedScopes(g.Scopes, mcpToolRequirements(tool, args)); !allowed {
		return mcpRPCFailure(req.id, -32003, "insufficient scope"), http.StatusForbidden, missing
	}
	if argument := mcpInvalidArgument(tool.InputSchema, args, "arguments"); argument != "" {
		result := mcpToolFailure("INVALID_ARGUMENT", argument+" does not match the tool schema")
		return mcpRPCResult(req.id, version, result), http.StatusOK, nil
	}
	var body map[string]any
	var err error
	if tool.Mutating && !(name == "delete_item" && args["dry_run"] == true) {
		body, err = a.mcpRunMutation(ctx, g, tool, args)
	} else {
		body, err = tool.Run(ctx, g, args)
	}
	if err != nil {
		code, message := mcpErrorDetails(err)
		if code == "UNAUTHORIZED" {
			return mcpRPCFailure(req.id, -32001, message), http.StatusUnauthorized, nil
		}
		result := mcpToolFailure(code, message)
		return mcpRPCResult(req.id, version, result), http.StatusOK, nil
	}
	result, err := mcpToolSuccess(version, tool.Name, body)
	if err != nil {
		return mcpRPCFailure(req.id, -32603, "unable to encode Finder tool result"), http.StatusOK, nil
	}
	return mcpRPCResult(req.id, version, result), http.StatusOK, nil
}

func mcpToolFailure(code, message string) map[string]any {
	detail := map[string]any{"code": code, "message": message}
	raw, _ := json.Marshal(map[string]any{"error": detail})
	return map[string]any{
		"isError": true, "structuredContent": map[string]any{"error": detail},
		"content": []map[string]any{{"type": "text", "text": string(raw)}},
	}
}

func mcpToolSuccess(version, tool string, body map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	content := []map[string]any{{"type": "text", "text": string(raw)}}
	result := map[string]any{"isError": false, "structuredContent": body}
	if tool == "read_file" {
		if uri, _ := body["resource_uri"].(string); uri != "" {
			content = append(content, map[string]any{"type": "resource_link", "uri": uri, "name": "Finder file"})
		}
	}
	if version == mcpCurrentVersion {
		if id, _ := body["job_id"].(string); id != "" {
			content = append(content, map[string]any{
				"type": "resource_link", "uri": "finder-job://status/" + id, "name": "Finder job status", "mimeType": "application/json",
			})
		}
	}
	result["content"] = content
	return result, nil
}

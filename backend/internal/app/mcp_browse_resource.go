package app

import (
	"context"
	"encoding/json"
)

const mcpBrowseInfoURI = "finder://info"
const mcpBrowseInfoMIME = "application/json"

func mcpBrowseInfoResource() map[string]any {
	return map[string]any{
		"uri": mcpBrowseInfoURI, "name": "Finder information", "mimeType": mcpBrowseInfoMIME,
		"description": "Finder browsing information and sources visible to this grant.",
	}
}

func (a *App) mcpReadBrowseInfo(ctx context.Context, grant mcpGrant) (map[string]any, error) {
	sources, err := a.mcpListSources(ctx, grant, nil)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(map[string]any{
		"name": "Finder", "sources": sources["items"],
		"paths": "An absolute path starts at the current grant's visible source root.",
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"contents": []map[string]any{{
		"uri": mcpBrowseInfoURI, "mimeType": mcpBrowseInfoMIME, "text": string(data),
	}}}, nil
}

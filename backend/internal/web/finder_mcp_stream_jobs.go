package web

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
)

const mcpJobResourcePrefix = "finder-job://status/"

func mcpJobResourceTemplate() map[string]string {
	return map[string]string{
		"uriTemplate": mcpJobResourcePrefix + "{job_id}",
		"name":        "Finder job status",
		"description": "Current state and progress counters for a Finder background job.",
		"mimeType":    "application/json",
	}
}

func mcpJobResourceID(uri string) (string, bool) {
	id, ok := strings.CutPrefix(uri, mcpJobResourcePrefix)
	if !ok || len(id) != 36 {
		return "", false
	}
	parsed, err := uuid.Parse(id)
	return id, err == nil && parsed != uuid.Nil && parsed.String() == id
}

func mcpAddJobResourceLink(result *MCPToolResult) {
	if id := mcpResultJobID(*result); id != "" && !result.IsError {
		result.Content = append(result.Content, MCPContent{
			Type: "resource_link", URI: mcpJobResourcePrefix + id,
			Name: "Finder job status", MIMEType: "application/json",
		})
	}
}

type mcpJobResource struct {
	ID        string `json:"job_id"`
	Kind      string `json:"kind"`
	State     string `json:"state"`
	Updated   string `json:"updated_at"`
	Completed int    `json:"completed_items"`
	Count     int    `json:"total_items"`
	Copied    int64  `json:"copied_bytes"`
	Total     *int64 `json:"total_bytes"`
	Conflict  bool   `json:"has_conflict"`
}

func mcpJobResourceValue(job state.CopyJob) mcpJobResource {
	value := mcpJobResource{
		ID: job.ID, Kind: job.Kind, State: job.State,
		Updated:   time.UnixMilli(job.Updated).UTC().Format(time.RFC3339Nano),
		Completed: job.Completed, Count: job.Count, Conflict: job.Conflict != nil,
	}
	if job.Kind == "copy" {
		value.Copied = job.Copied
		if job.Known {
			value.Total = &job.Total
		}
	}
	return value
}

func mcpReadResource(ctx context.Context, p *MCPPrincipal, uri string) (map[string]any, *MCPError) {
	if !strings.HasPrefix(uri, mcpJobResourcePrefix) {
		return mcpResourceReader(ctx, p, uri)
	}
	id, ok := mcpJobResourceID(uri)
	if !ok {
		return nil, mcpJobProblem(404)
	}
	job, failure := mcpJobLookup(ctx, p, id, "")
	if failure != nil {
		return nil, failure
	}
	wire, err := json.Marshal(mcpJobResourceValue(job))
	if err != nil {
		return nil, mcpInternalError()
	}
	return map[string]any{"contents": []map[string]string{{
		"uri": uri, "mimeType": "application/json", "text": string(wire),
	}}}, nil
}

package app

import (
	"net/http"

	"finder.local/backend/internal/policy"
)

func (a *App) mountWorkspace(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/finder/jobs", a.workspaceJobs)
	mux.HandleFunc("GET /api/finder/jobs/{id}", a.workspaceJobDetail)
	mux.HandleFunc("GET /api/finder/jobs/{id}/items", a.workspaceJobItems)
	mux.HandleFunc("GET /api/finder/jobs/{id}/input", a.workspaceJobInput)
	mux.HandleFunc("GET /api/trash", a.workspaceTrash)
	mux.HandleFunc("GET /api/finder/library", a.workspaceLibrary)
}

// Historical job and trash entries can refer to paths that no longer exist.
// Resolve their current metadata visibility without opening the old path.
func workspaceClientPath(acl *policy.Snapshot, name, path string) (string, error) {
	if acl.Rights(name, path)&policy.View == 0 {
		return "", errNotFound
	}
	clientPath, err := acl.ClientPath(name, path)
	if err != nil {
		return "", errNotFound
	}
	return clientPath, nil
}

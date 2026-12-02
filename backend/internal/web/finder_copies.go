package web

import (
	"errors"
	"net/http"

	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
)

func finderCopiesList(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	w.Header().Set("Cache-Control", "private, no-store")
	jobs, err := state.FinderCopies(d.User.ID)
	if err != nil {
		return 500, err
	}
	return RenderJSON(w, r, jobs)
}
func copyReply(w http.ResponseWriter, r *http.Request, job state.CopyJob, err error) (int, error) {
	w.Header().Set("Cache-Control", "private, no-store")
	if err != nil {
		if errors.Is(err, state.ErrCopyAction) {
			return 409, err
		}
		code, msg := finderStatus(err)
		return code, errors.New(msg)
	}
	return RenderJSON(w, r, job)
}
func finderCopiesCreate(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	var req struct {
		RequestID string             `json:"requestId"`
		Items     []state.CopyTarget `json:"items"`
	}
	if err := finderBody(w, r, &req); err != nil {
		return 400, err
	}
	job, err := state.CreateFinderCopy(d.User, req.RequestID, req.Items)
	return copyReply(w, r, job, err)
}
func finderCopiesControl(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	prior, e := state.FinderJobByID(d.User.ID, r.PathValue("id"))
	if e != nil || prior.Kind != "copy" {
		return 404, errors.New("找不到複製工作")
	}
	job, err := state.ControlFinderCopy(d.User.ID, r.PathValue("id"), r.PathValue("action"))
	return copyReply(w, r, job, err)
}

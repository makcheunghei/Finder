package web

import (
	"errors"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"net/http"
)

func finderLibraryGet(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	items, err := state.FinderLibrary(d.User)
	if err != nil {
		return 500, err
	}
	w.Header().Set("Cache-Control", "private, no-store")
	return RenderJSON(w, r, items)
}
func finderLibraryPatch(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	var body state.FinderMarkEdit
	if err := finderBody(w, r, &body); err != nil {
		return 400, err
	}
	item, err := state.UpdateFinderMark(d.User, body)
	if err != nil {
		status, message := finderStatus(err)
		return status, errors.New(message)
	}
	w.Header().Set("Cache-Control", "private, no-store")
	return RenderJSON(w, r, item)
}

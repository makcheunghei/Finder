package app

import (
	"bytes"
	"errors"
	"net/http"
	"path"
	"strings"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/preview"
)

type previewKind uint8

const (
	previewView previewKind = iota
	previewMedia
	previewDownload
	previewThumbnail
)

func previewAction(kind previewKind) policy.Action {
	if kind == previewDownload {
		return policy.Download
	}
	return policy.View
}

func (a *App) mountPrivatePreview(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/resources/view", a.previewPrivateFile(previewView))
	mux.HandleFunc("GET /api/media/stream", a.previewPrivateFile(previewMedia))
	mux.HandleFunc("GET /api/resources/download", a.previewPrivateFile(previewDownload))
	mux.HandleFunc("GET /api/resources/preview", a.previewPrivateFile(previewThumbnail))
}

func (a *App) mountPublicPreview(mux *http.ServeMux) {
	mux.HandleFunc("GET /public/api/share/info", a.previewShareInfo)
	mux.HandleFunc("GET /public/api/resources", a.previewShareListing)
	mux.HandleFunc("POST /public/api/resources/view-token", a.previewIssueShareView)
	mux.HandleFunc("GET /public/api/resources/view", a.previewPublicFile(previewView))
	mux.HandleFunc("GET /public/api/media/stream", a.previewPublicFile(previewMedia))
	mux.HandleFunc("GET /public/api/resources/download", a.previewPublicFile(previewDownload))
	mux.HandleFunc("GET /public/api/resources/preview", a.previewPublicFile(previewThumbnail))
}

func (a *App) previewReadSession(r *http.Request, kind previewKind) (session, error) {
	if kind != previewMedia || r.Header.Get("Authorization") != "" {
		return a.requestSession(r, 0)
	}
	// AVURLAsset carries the Apple session as an HTTP cookie instead of a
	// Bearer header. Only this token-bound endpoint accepts that transport.
	cookie, err := r.Cookie(mainCookie)
	if err != nil {
		return session{}, errUnauthorized
	}
	return a.lookupSession(r.Context(), cookie.Value, 0)
}

func (a *App) previewPrivateFile(kind previewKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, err := a.previewReadSession(r, kind)
		if err != nil {
			a.failure(w, err)
			return
		}
		sourceName, name := previewRequestPath(r, kind)
		if sourceName == "" || name == "" {
			fail(w, http.StatusBadRequest, "source and file path are required")
			return
		}
		var claims previewClaims
		if kind == previewView || kind == previewMedia {
			claims, err = a.readPreviewToken(r, privatePreviewPurpose, sourceName, s.Digest)
			if err != nil {
				a.failure(w, err)
				return
			}
		}
		target, err := a.resolveRead(r.Context(), s.User.Principal, sourceName, name, previewAction(kind))
		if err != nil {
			a.previewPathFailure(w, err)
			return
		}
		defer target.File.Close()
		if (kind == previewView || kind == previewMedia) && checkPreviewTarget(target, claims) != nil {
			a.failure(w, errForbidden)
			return
		}
		a.servePreviewFile(w, r, target, kind)
	}
}

func previewRequestPath(r *http.Request, kind previewKind) (sourceName, name string) {
	query := r.URL.Query()
	key := "file"
	if kind == previewThumbnail {
		key = "path"
	}
	return query.Get("source"), query.Get(key)
}

func (a *App) previewPathFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, errBrowsePath) {
		fail(w, http.StatusBadRequest, "invalid file path")
		return
	}
	a.failure(w, err)
}

func (a *App) servePreviewFile(w http.ResponseWriter, r *http.Request, target *readTarget, kind previewKind) {
	if !target.Metadata.Mode.IsRegular() {
		a.failure(w, errNotFound)
		return
	}
	generation := previewGeneration(target.Metadata)
	name := path.Base(target.Path)
	if kind == previewThumbnail {
		a.serveThumbnail(w, r, target, generation, name)
		return
	}
	mediaType := "application/octet-stream"
	if kind != previewDownload {
		mediaType = preview.MIME(name, target.File)
	}
	preview.Serve(w, r, name, mediaType, preview.ETag(generation, "raw"),
		target.Metadata.Modified, target.File, target.Metadata.Size, kind == previewDownload)
}

func (a *App) serveThumbnail(w http.ResponseWriter, r *http.Request, target *readTarget, generation, name string) {
	size := r.URL.Query().Get("size")
	var limit int
	switch size {
	case "small":
		limit = 256
	case "large":
		limit = 1024
	case "original":
	default:
		fail(w, http.StatusBadRequest, "invalid thumbnail size")
		return
	}
	data, err := preview.Thumbnail(target.File, target.Metadata.Size, limit)
	if errors.Is(err, preview.ErrNoThumbnail) {
		// These image formats are displayed by the existing Web image
		// component. Delivery stays sandboxed under the preview policy.
		contentType := strings.SplitN(preview.MIME(name, target.File), ";", 2)[0]
		switch contentType {
		case "image/webp", "image/avif", "image/bmp", "image/svg+xml":
			if target.Metadata.Size <= 32<<20 {
				preview.Serve(w, r, name, contentType, preview.ETag(generation, "image-original"),
					target.Metadata.Modified, target.File, target.Metadata.Size, false)
				return
			}
		}
		a.failure(w, errNotFound)
		return
	}
	if err != nil {
		a.failure(w, err)
		return
	}
	preview.Serve(w, r, name+".png", "image/png", preview.ETag(generation, "png-"+size+"-v1"),
		target.Metadata.Modified, bytes.NewReader(data), int64(len(data)), false)
}

package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
)

type browseOptions struct {
	HideDotfiles      bool
	Content           bool
	SkipExtendedAttrs bool
	Allow             func(canonical string, action policy.Action) bool
	ViewToken         func(canonical string, meta source.Metadata) (string, error)
}

type browseEntry struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	Size       int64  `json:"size"`
	Modified   string `json:"modified"`
	Created    string `json:"created,omitempty"`
	HasPreview bool   `json:"hasPreview"`
	ViewToken  string `json:"viewToken,omitempty"`
	Content    string `json:"content,omitempty"`
}

type browseResponse struct {
	browseEntry
	Folders *[]browseEntry `json:"folders,omitempty"`
	Files   *[]browseEntry `json:"files,omitempty"`
}

func (a *App) mountBrowse(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/resources", a.browseResources)
	mux.HandleFunc("GET /api/finder/archive", a.previewArchive)
}

func (a *App) browseResources(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query["source"]) != 1 || query.Get("source") == "" || len(query["path"]) != 1 {
		fail(w, http.StatusBadRequest, "source and path are required")
		return
	}
	opts := browseOptions{HideDotfiles: !s.User.ShowHidden}
	var wantTokens bool
	for _, flag := range []struct {
		name  string
		value *bool
	}{
		{"content", &opts.Content}, {"skipExtendedAttrs", &opts.SkipExtendedAttrs}, {"viewTokens", &wantTokens},
	} {
		values := query[flag.name]
		if len(values) == 0 {
			continue
		}
		value, err := strconv.ParseBool(values[0])
		if err != nil || len(values) != 1 {
			fail(w, http.StatusBadRequest, "invalid "+flag.name)
			return
		}
		*flag.value = value
	}
	sourceName := query.Get("source")
	if wantTokens && !a.gray() {
		opts.ViewToken = func(canonical string, meta source.Metadata) (string, error) {
			return a.issueBrowseViewToken(s, sourceName, canonical, meta)
		}
	}
	target, err := a.resolveRead(r.Context(), s.User.Principal, sourceName, query.Get("path"), policy.View)
	if errors.Is(err, errBrowsePath) {
		fail(w, http.StatusBadRequest, "invalid source path")
		return
	}
	if err != nil {
		a.failure(w, err)
		return
	}
	defer target.File.Close()
	result, err := a.readListing(r.Context(), target, opts)
	if err != nil {
		a.failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// readListing renders a resource already opened under the owner's policy. A
// public share may supply an additional per-path filter using Allow.
func (a *App) readListing(ctx context.Context, target *readTarget, opts browseOptions) (browseResponse, error) {
	allows := func(canonical string) bool {
		return target.ACL.Rights(target.Source.Name, canonical)&policy.View != 0 &&
			(opts.Allow == nil || opts.Allow(canonical, policy.View))
	}
	if !allows(target.Path) {
		return browseResponse{}, errForbidden
	}
	name := path.Base(target.ClientPath)
	if target.ClientPath == "/" {
		name = target.Source.Name
	}
	entry, err := makeBrowseEntry(name, target.Path, target.Metadata, opts)
	if err != nil {
		return browseResponse{}, err
	}
	result := browseResponse{browseEntry: entry}
	if !target.Metadata.Mode.IsDir() {
		if opts.Content && strings.HasPrefix(entry.Type, "text/") {
			const maxSnippet = 65536
			buf, err := io.ReadAll(io.NewSectionReader(target.File, 0, maxSnippet))
			if err != nil {
				return browseResponse{}, err
			}
			if utf8.Valid(buf) && bytes.IndexByte(buf, 0) < 0 {
				result.Content = string(buf)
			}
		}
		return result, nil
	}

	dir, err := source.OpenDirectory(target.File)
	if err != nil {
		return browseResponse{}, browseFileError(err)
	}
	files, folders := []browseEntry{}, []browseEntry{}
	parent := strings.TrimSuffix(target.Path, "/") + "/"
	for {
		if err := ctx.Err(); err != nil {
			return browseResponse{}, err
		}
		entries, scanErr := dir.ReadDir(1024)
		if scanErr != nil && scanErr != io.EOF {
			return browseResponse{}, browseFileError(scanErr)
		}
		for _, item := range entries {
			if opts.HideDotfiles && strings.HasPrefix(item.Name(), ".") {
				continue
			}
			canonical := parent + item.Name()
			if !allows(canonical) {
				continue
			}
			meta, err := dir.Stat(item.Name())
			if err != nil {
				switch browseFileError(err) {
				case errForbidden, errNotFound:
					continue
				default:
					return browseResponse{}, err
				}
			}
			entry, err := makeBrowseEntry(item.Name(), canonical, meta, opts)
			if err != nil {
				return browseResponse{}, err
			}
			if meta.Mode.IsDir() {
				folders = append(folders, entry)
			} else {
				files = append(files, entry)
			}
		}
		if scanErr == io.EOF {
			break
		}
	}
	result.Files, result.Folders = &files, &folders
	return result, nil
}

func makeBrowseEntry(name, canonical string, meta source.Metadata, opts browseOptions) (browseEntry, error) {
	entry := browseEntry{Name: name, Modified: meta.Modified.Format(time.RFC3339Nano)}
	if !meta.Identity.BirthTime.IsZero() {
		entry.Created = meta.Identity.BirthTime.Format(time.RFC3339Nano)
	}
	if meta.Mode.IsDir() {
		entry.Type = "directory"
		return entry, nil
	}
	entry.Type = browseMIMEType(name)
	entry.Size = meta.Size
	if !opts.SkipExtendedAttrs {
		switch entry.Type {
		case "image/jpeg", "image/png", "image/gif":
			entry.HasPreview = true
		}
	}
	if opts.ViewToken != nil && meta.Identity.Known() {
		var err error
		entry.ViewToken, err = opts.ViewToken(canonical, meta)
		if err != nil {
			return browseEntry{}, err
		}
	}
	return entry, nil
}

func browseMIMEType(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if typeWithParams := mime.TypeByExtension(ext); typeWithParams != "" {
		mediaType, _, _ := strings.Cut(typeWithParams, ";")
		return mediaType
	}
	switch ext {
	case ".log":
		return "text/plain"
	case ".md":
		return "text/markdown"
	case ".csv":
		return "text/csv"
	default:
		return "application/octet-stream"
	}
}

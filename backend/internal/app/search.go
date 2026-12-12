package app

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/search"
	"finder.local/backend/internal/source"
	"golang.org/x/sys/unix"
)

func (a *App) prepareGraySearch() error {
	scratch, err := filepath.EvalSymlinks(a.grayScratch)
	if err != nil {
		return err
	}
	protected := []string{filepath.Dir(a.cfg.Database)}
	for _, src := range a.sources {
		parent := filepath.Dir(src.FilesPath)
		protected = append(protected, src.FilesPath, filepath.Join(parent, "stage"), filepath.Join(parent, "park"))
		if src.TrashPath != "" {
			protected = append(protected, src.TrashPath)
		}
	}
	for _, directory := range protected {
		root, err := filepath.EvalSymlinks(directory)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		absolute, err := filepath.Abs(root)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(absolute, scratch)
		if err != nil || filepath.IsLocal(rel) {
			return errors.New("gray scratch must be outside database and storage directories")
		}
	}
	a.grayIndexDir, err = os.MkdirTemp(scratch, "finder-gray-")
	return err
}

func (a *App) startSearch(ctx context.Context) error {
	idx, err := a.openSearchIndex(ctx, time.Minute)
	if err != nil {
		return err
	}
	a.searchIndex = idx
	return nil
}

func (a *App) openSearchIndex(ctx context.Context, period time.Duration) (*search.Index, error) {
	dir := a.cfg.Database + ".search"
	if a.gray() {
		dir = a.grayIndexDir
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil {
		return nil, err
	}
	walks := make(map[string]search.Walk, len(a.sources))
	for name, src := range a.sources {
		// The derived index may contain names from other sources. Keep it
		// outside every browsable tree.
		root, err := filepath.EvalSymlinks(src.FilesPath)
		if err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(root, filepath.Join(parent, filepath.Base(dir)))
		if err != nil || filepath.IsLocal(rel) {
			return nil, errors.New("search index must be outside configured files roots")
		}
		walks[name] = func(ctx context.Context, directory string, emit func(search.Entry) error) error {
			return walkSearchSource(ctx, src, directory, emit)
		}
	}
	return search.Open(ctx, filepath.Join(dir, "search.sqlite"), walks, period, func(err error) { a.log.Print(err) })
}

func (a *App) mountSearch(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/tools/search", a.toolsSearch)
}

func (a *App) reconcileSearch(ctx context.Context, name string) error {
	return a.searchIndex.Reconcile(ctx, name)
}

// workspaceInodeCandidates only finds candidates. The caller must verify
// current scope, ACL, and complete identity against an opened source handle.
func (a *App) workspaceInodeCandidates(ctx context.Context, name string, device, inode uint64) ([]string, error) {
	return a.searchIndex.InodeCandidates(ctx, name, device, inode)
}

func walkSearchSource(ctx context.Context, src *source.Source, directory string, emit func(search.Entry) error) error {
	pending := []string{directory}
	for len(pending) != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		canonical := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		children, err := walkSearchDirectory(ctx, src, canonical, emit)
		if err != nil {
			return err
		}
		pending = append(pending, children...)
	}
	return nil
}

func walkSearchDirectory(ctx context.Context, src *source.Source, canonical string, emit func(search.Entry) error) ([]string, error) {
	file, err := src.OpenRead(searchSourceRelative(canonical))
	if err != nil {
		if canonical != "/" && searchSkip(err) {
			return nil, nil
		}
		return nil, err
	}
	defer file.Close()
	dir, err := source.OpenDirectory(file)
	if err != nil {
		if canonical != "/" && searchSkip(err) {
			return nil, nil
		}
		return nil, err
	}
	meta, err := source.ReadMetadata(file)
	if err != nil {
		return nil, err
	}
	if err := emit(directorySearchEntry(canonical, meta)); err != nil {
		return nil, err
	}
	var children []string
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, err := dir.ReadDir(256)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		for _, entry := range entries {
			full := path.Join(canonical, entry.Name())
			if _, err := policy.CanonicalPath(full); err != nil {
				continue
			}
			info, err := dir.Stat(entry.Name())
			if searchSkip(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if info.Mode.IsDir() {
				children = append(children, full)
			} else if info.Mode.IsRegular() {
				if err := emit(search.Entry{Path: full, Device: info.Identity.Device, Inode: info.Identity.Inode}); err != nil {
					return nil, err
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return children, nil
		}
	}
}

func directorySearchEntry(path string, meta source.Metadata) search.Entry {
	return search.Entry{
		Path: path, Device: meta.Identity.Device, Inode: meta.Identity.Inode, DirChanged: meta.Changed,
	}
}

// Only query directories that passed the session's scope and path ACL.
func (a *App) refreshSearchDirectory(ctx context.Context, dir searchScope) {
	if ctx.Err() != nil {
		return
	}
	info, err := a.sources[dir.source].StatRead(searchSourceRelative(dir.path))
	if err != nil || !info.Mode.IsDir() {
		return
	}
	err = a.searchIndex.RefreshDirectory(ctx, dir.source, directorySearchEntry(dir.path, info))
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		a.log.Printf("refresh search source %q: %v", dir.source, err)
	}
}

func searchSkip(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) ||
		errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EXDEV) ||
		errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ESTALE)
}

func searchSourceRelative(canonical string) string {
	if canonical == "/" {
		return "."
	}
	return strings.TrimPrefix(canonical, "/")
}

const maxSearchLimit = 1000

type searchInput struct {
	terms   string
	limit   int
	sources []string
	scopes  []searchScope
}

type searchScope struct {
	source string
	path   string
}

func parseSearchInput(raw string) (searchInput, error) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return searchInput{}, errors.New("invalid search query")
	}
	input := searchInput{terms: strings.TrimSpace(values.Get("terms")), limit: 100}
	if len(values["terms"]) != 1 || len(input.terms) < 3 ||
		!utf8.ValidString(input.terms) || strings.ContainsRune(input.terms, 0) {
		return searchInput{}, errors.New("invalid search terms")
	}
	if value := values.Get("limit"); value != "" {
		limit, err := strconv.Atoi(value)
		if err != nil || limit < 1 {
			return searchInput{}, errors.New("limit must be a positive integer")
		}
		input.limit = min(limit, maxSearchLimit)
	}
	for _, rawScope := range values["scope"] {
		name, value, ok := strings.Cut(rawScope, ":")
		if !ok || !validSearchSource(name) || !utf8.ValidString(value) || strings.ContainsAny(value, "\\\x00") {
			return searchInput{}, errors.New("invalid search scope")
		}
		// Both "Source:Folder/" and "Source:/Folder/" address the
		// same folder inside the client's current scope alias.
		input.scopes = append(input.scopes, searchScope{source: name, path: path.Clean("/" + value)})
	}
	if len(input.scopes) == 0 {
		names := values.Get("sources")
		if names == "" {
			return searchInput{}, errors.New("sources or scope is required")
		}
		for _, name := range strings.Split(names, ",") {
			name = strings.TrimSpace(name)
			if !validSearchSource(name) {
				return searchInput{}, errors.New("invalid search source")
			}
			input.sources = append(input.sources, name)
		}
	}
	return input, nil
}

func validSearchSource(name string) bool {
	return name != "" && name == strings.TrimSpace(name) && utf8.ValidString(name) &&
		!strings.ContainsAny(name, ",:/\\\x00")
}

type searchHit struct {
	Source     string `json:"source"`
	Path       string `json:"path"`
	Type       string `json:"type"`
	Size       int64  `json:"size"`
	Modified   string `json:"modified"`
	Created    string `json:"created,omitempty"`
	HasPreview bool   `json:"hasPreview"`
}

type searchMatch struct {
	hit       searchHit
	canonical string
	directory searchScope
}

var errSearchSource = errors.New("unknown search source")

func (a *App) toolsSearch(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	input, err := parseSearchInput(r.URL.RawQuery)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	acl, err := a.policy.Snapshot(ctx, s.User.Principal)
	if err != nil {
		a.failure(w, err)
		return
	}
	directories, err := a.searchDirectories(acl, s.User.Admin, input)
	if err != nil {
		a.searchFailure(w, err)
		return
	}
	// The legacy search syntax accepts ordinary punctuation but does not
	// match terms containing glob metacharacters.
	if strings.ContainsAny(input.terms, "*?[]\\") {
		writeJSON(w, http.StatusOK, []searchHit{})
		return
	}

	matches := make([]searchMatch, 0, input.limit)
	seen := make(map[searchScope]struct{})
	refreshCtx, stopRefresh := context.WithTimeout(ctx, 5*time.Second)
	defer stopRefresh()
	for _, dir := range directories {
		a.refreshSearchDirectory(refreshCtx, dir)
		err := a.searchIndex.Visit(ctx, dir.source, dir.path, input.terms, func(batch []search.Entry) bool {
			allowed := batch[:0]
			flush := func() {
				for _, result := range validateSearchBatch(ctx, a.sources[dir.source], dir, allowed) {
					if result.canonical != "" {
						matches = append(matches, result)
						seen[searchScope{source: dir.source, path: result.canonical}] = struct{}{}
					}
				}
				allowed = allowed[:0]
			}
			for _, entry := range batch {
				key := searchScope{source: dir.source, path: entry.Path}
				if _, found := seen[key]; found || acl.Rights(dir.source, entry.Path)&policy.View == 0 {
					continue
				}
				clientPath, err := acl.ClientPath(dir.source, entry.Path)
				if err != nil || !s.User.ShowHidden && searchHidden(clientPath) {
					continue
				}
				allowed = append(allowed, entry)
				if len(allowed) == input.limit-len(matches) {
					flush()
					if len(matches) == input.limit {
						return false
					}
				}
			}
			if len(allowed) != 0 {
				flush()
			}
			return len(matches) < input.limit
		})
		if err != nil {
			if ctx.Err() == nil {
				a.log.Printf("search source %q: %v", dir.source, err)
				fail(w, http.StatusServiceUnavailable, "search index unavailable")
			}
			return
		}
		if len(matches) == input.limit {
			break
		}
	}
	if len(matches) == 0 {
		writeJSON(w, http.StatusOK, []searchHit{})
		return
	}
	// The scan may have waited for startup or run across an ACL update.
	// Recheck the exact scope mapping and visibility before serializing.
	current, err := a.requestSession(r, 0)
	if err != nil {
		a.failure(w, err)
		return
	}
	fresh, err := a.policy.Snapshot(ctx, current.User.Principal)
	if err != nil {
		a.failure(w, err)
		return
	}
	freshDirs, err := a.searchDirectories(fresh, current.User.Admin, input)
	if err != nil {
		a.searchFailure(w, err)
		return
	}
	allowedDirs := make(map[searchScope]struct{}, len(freshDirs))
	for _, dir := range freshDirs {
		allowedDirs[dir] = struct{}{}
	}
	hits := make([]searchHit, 0, len(matches))
	for _, result := range matches {
		if _, ok := allowedDirs[result.directory]; !ok {
			continue
		}
		clientPath, err := fresh.ClientPath(result.hit.Source, result.canonical)
		if err == nil && (current.User.ShowHidden || !searchHidden(clientPath)) &&
			fresh.Rights(result.hit.Source, result.canonical)&policy.View != 0 {
			hits = append(hits, result.hit)
		}
	}
	writeJSON(w, http.StatusOK, hits)
}

// Validate a small batch concurrently while retaining SQL's path ordering.
// Every returned candidate still goes through the confined live stat.
func validateSearchBatch(ctx context.Context, src *source.Source, dir searchScope, entries []search.Entry) []searchMatch {
	matches := make([]searchMatch, len(entries))
	prefix := strings.TrimSuffix(dir.path, "/") + "/"
	const parallel = 4
	check := func(offset, stride int) {
		for i := offset; i < len(entries) && ctx.Err() == nil; i += stride {
			entry := entries[i]
			info, err := src.StatRead(searchSourceRelative(entry.Path))
			if err != nil || info.Identity.Device != entry.Device || info.Identity.Inode != entry.Inode ||
				!info.Mode.IsRegular() && !info.Mode.IsDir() {
				continue
			}
			relative := strings.TrimPrefix(entry.Path, prefix)
			matches[i] = searchMatch{
				hit: newSearchHit(dir.source, relative, info), canonical: entry.Path, directory: dir,
			}
		}
	}
	if len(entries) < 8 {
		check(0, 1)
		return matches
	}
	var wg sync.WaitGroup
	for i := 1; i < parallel; i++ {
		wg.Go(func() { check(i, parallel) })
	}
	check(0, parallel)
	wg.Wait()
	return matches
}

func (a *App) searchFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, errSearchSource) {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	a.failure(w, err)
}

func (a *App) searchDirectories(acl *policy.Snapshot, admin bool, input searchInput) ([]searchScope, error) {
	var targets []searchScope
	seen := make(map[searchScope]bool)
	if len(input.scopes) != 0 {
		for _, dir := range input.scopes {
			if admin && a.sources[dir.source] == nil {
				return nil, errSearchSource
			}
			canonical, err := acl.Resolve(dir.source, dir.path, policy.View)
			if err != nil {
				return nil, errForbidden
			}
			target := searchScope{source: dir.source, path: canonical}
			if !seen[target] {
				seen[target] = true
				targets = append(targets, target)
			}
		}
		return targets, nil
	}
	for _, name := range input.sources {
		if admin && a.sources[name] == nil {
			return nil, errSearchSource
		}
		if entry, ok := acl.Scope(name); ok {
			target := searchScope{source: name, path: entry.Path}
			if !seen[target] {
				seen[target] = true
				targets = append(targets, target)
			}
		}
	}
	return targets, nil
}

func searchHidden(clientPath string) bool {
	return strings.HasPrefix(clientPath, ".") || strings.Contains(clientPath, "/.")
}

func newSearchHit(sourceName, relative string, info source.Metadata) searchHit {
	kind := "directory"
	size := int64(0)
	if info.Mode.IsDir() {
		relative += "/"
	} else {
		kind = browseMIMEType(relative)
		size = info.Size
	}
	hit := searchHit{
		Source: sourceName, Path: relative, Type: kind, Size: size,
		Modified:   info.Modified.Format(time.RFC3339Nano),
		HasPreview: kind == "image/jpeg" || kind == "image/png" || kind == "image/gif",
	}
	if !info.Identity.BirthTime.IsZero() {
		hit.Created = info.Identity.BirthTime.Format(time.RFC3339Nano)
	}
	return hit
}

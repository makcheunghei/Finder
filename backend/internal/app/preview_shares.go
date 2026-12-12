package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"golang.org/x/crypto/bcrypt"
)

const (
	previewShareCookieName     = "filebrowser_share_session"
	previewShareCookieLifetime = time.Hour
)

type previewShareSettings struct {
	ShareType         string           `json:"shareType"`
	Title             string           `json:"title"`
	Description       string           `json:"description"`
	DisableDownload   bool             `json:"disableDownload"`
	DisableFileViewer bool             `json:"disableFileViewer"`
	AllowUpload       bool             `json:"allowUpload,omitempty"`
	MaxUploadSize     int64            `json:"maxUploadSize,omitempty"`
	MaxDownloads      int64            `json:"maxDownloads,omitempty"`
	UploadRoot        *source.Identity `json:"uploadRoot,omitempty"`
}

type previewShare struct {
	hash         string
	source       string
	root         string
	owner        policy.Principal
	ownerVersion int64
	expires      int64
	version      int64
	passwordHash string
	settingsJSON string
	settings     previewShareSettings
}

func validPreviewShareHash(hash string) bool {
	return hash != "" && len(hash) <= 255 && hash != "." && hash != ".." &&
		!strings.ContainsAny(hash, "/\\\x00")
}

func (a *App) findPreviewShare(r *http.Request) (previewShare, error) {
	return a.loadPreviewShare(r.Context(), r.URL.Query().Get("hash"))
}

func (a *App) loadPreviewShare(ctx context.Context, hash string) (previewShare, error) {
	return a.readPreviewShare(ctx, a.db.Reader, hash)
}

func (a *App) readPreviewShare(ctx context.Context, db shareUserReader, hash string) (previewShare, error) {
	if !validPreviewShareHash(hash) {
		return previewShare{}, errNotFound
	}
	share := previewShare{hash: hash}
	err := db.QueryRowContext(ctx, `
SELECT s.user_id, u.username, u.admin, u.auth_version, s.source, s.path, s.expire,
       s.version, coalesce(s.password_hash,''), s.share_settings
FROM shares s JOIN users u ON u.id=s.user_id
WHERE s.hash=? AND (s.expire=0 OR s.expire>?)
  AND NOT EXISTS (SELECT 1 FROM finder_disabled_shares d WHERE d.hash=s.hash)`,
		hash, a.clock().Unix()).Scan(&share.owner.UserID, &share.owner.Username, &share.owner.Admin, &share.ownerVersion,
		&share.source, &share.root, &share.expires, &share.version, &share.passwordHash, &share.settingsJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return previewShare{}, errNotFound
	}
	if err != nil {
		return previewShare{}, err
	}
	if canonical, err := policy.CanonicalPath(share.root); err != nil || canonical != share.root || a.sources[share.source] == nil {
		return previewShare{}, errNotFound
	}
	if err := json.Unmarshal([]byte(share.settingsJSON), &share.settings); err != nil {
		return previewShare{}, err
	}
	if share.settings.ShareType == "" {
		share.settings.ShareType = "normal"
	}
	if share.settings.ShareType != "normal" && share.settings.ShareType != "upload" {
		return previewShare{}, errNotFound
	}
	return share, nil
}

func (s previewShare) binding() string {
	// Compare cookies and view tokens to the current database record. Changes
	// to the password, owner, expiry or settings invalidate old authorizations.
	fields, _ := json.Marshal([]any{s.hash, s.owner.UserID, s.source, s.root, s.expires,
		s.version, s.passwordHash, s.settingsJSON})
	return digest(fields)
}

func (s previewShare) limitExpiry(expires int64) int64 {
	if s.expires != 0 {
		return min(expires, s.expires)
	}
	return expires
}

func (s previewShare) resolve(name string) (string, error) {
	client, err := policy.CanonicalPath(name)
	if err != nil {
		return "", errBrowsePath
	}
	if client == "/" {
		return s.root, nil
	}
	return strings.TrimSuffix(s.root, "/") + client, nil
}

func (s previewShare) allows(kind previewKind) bool {
	if s.settings.ShareType != "normal" {
		return false
	}
	if kind == previewDownload {
		return !s.settings.DisableDownload
	}
	return !s.settings.DisableFileViewer
}

func (a *App) previewShareInfo(w http.ResponseWriter, r *http.Request) {
	share, err := a.findPreviewShare(r)
	if err != nil {
		a.failure(w, err)
		return
	}
	if a.gray() {
		if err := a.checkGrayShareRoot(r.Context(), share); err != nil {
			a.failure(w, err)
			return
		}
	}
	title := share.settings.Title
	if title == "" {
		title = share.source
		if share.root != "/" {
			title = path.Base(share.root)
		}
	}
	origin, err := a.origin(r)
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid host")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		previewShareSettings
		HasPassword bool   `json:"hasPassword"`
		ShareURL    string `json:"shareURL"`
	}{previewShareSettings: previewShareSettings{
		ShareType: share.settings.ShareType, Title: title, Description: share.settings.Description,
		DisableDownload: a.gray() || !share.allows(previewDownload), DisableFileViewer: a.gray() || !share.allows(previewView),
	}, HasPassword: share.passwordHash != "",
		ShareURL: origin + a.cfg.BaseURL + "public/share/" + url.PathEscape(share.hash) + "/"})
}

type previewShareSession struct {
	Binding string `json:"b"`
	Expires int64  `json:"e"`
}

func (a *App) acceptPreviewShare(w http.ResponseWriter, r *http.Request, share previewShare) error {
	if share.passwordHash == "" {
		return nil
	}
	headers := r.Header.Values("X-SHARE-PASSWORD")
	if len(headers) == 0 {
		cookie, err := r.Cookie(previewShareCookieName)
		var claims previewShareSession
		if err != nil || !a.openPreview(shareCookiePurpose, cookie.Value, &claims) ||
			claims.Binding != share.binding() || claims.Expires <= a.clock().Unix() {
			return errUnauthorized
		}
		return nil
	}
	if len(headers) != 1 || len(headers[0]) > 216 {
		return errUnauthorized
	}
	password, err := url.PathUnescape(headers[0])
	if err != nil || len(password) > 72 {
		return errUnauthorized
	}
	if !a.limiter.allow("share-password:"+a.clientIP(r), 60, time.Minute, a.clock()) {
		return errRateLimit
	}
	select {
	case a.passwordSlots <- struct{}{}:
		defer func() { <-a.passwordSlots }()
	default:
		return errRateLimit
	}
	if err := bcrypt.CompareHashAndPassword([]byte(share.passwordHash), []byte(password)); err != nil {
		return errUnauthorized
	}
	if a.gray() {
		// Authenticate this request without creating a new share session.
		return nil
	}

	now := a.clock()
	expires := share.limitExpiry(now.Add(previewShareCookieLifetime).Unix())
	if expires <= now.Unix() {
		return errNotFound
	}
	cookie, err := a.sealPreview(shareCookiePurpose, previewShareSession{
		Binding: share.binding(), Expires: expires,
	})
	if err != nil {
		return err
	}
	origin, err := a.origin(r)
	if err != nil {
		return errForbidden
	}
	http.SetCookie(w, &http.Cookie{
		Name: previewShareCookieName, Value: cookie, Path: a.cfg.BaseURL, HttpOnly: true,
		Secure: strings.HasPrefix(origin, "https://"), SameSite: http.SameSiteLaxMode,
		Expires: time.Unix(expires, 0), MaxAge: int(expires - now.Unix()),
	})
	return nil
}

func (a *App) previewShareListing(w http.ResponseWriter, r *http.Request) {
	share, err := a.findPreviewShare(r)
	if err != nil {
		a.failure(w, err)
		return
	}
	if a.gray() {
		if err := a.checkGrayShareRoot(r.Context(), share); err != nil {
			a.failure(w, err)
			return
		}
	} else if share.settings.ShareType != "normal" {
		a.failure(w, errForbidden)
		return
	}
	if err := a.acceptPreviewShare(w, r, share); err != nil {
		a.failure(w, err)
		return
	}
	opened, err := a.previewSharedTarget(r.Context(), share, r.URL.Query().Get("path"), policy.View)
	if err != nil {
		a.previewPathFailure(w, err)
		return
	}
	target := opened.target
	defer target.File.Close()
	listing, err := a.readListing(r.Context(), target, browseOptions{
		SkipExtendedAttrs: a.gray() || !share.allows(previewThumbnail),
		Allow:             func(canonical string, _ policy.Action) bool { return previewContains(share.root, canonical) },
	})
	if err != nil {
		a.previewPathFailure(w, err)
		return
	}
	latest, err := a.revalidatePreviewShare(r.Context(), opened)
	if err != nil {
		a.previewPathFailure(w, err)
		return
	}
	// Enumeration can outlive a descendant ACL change. Apply the final
	// owner policy to every name before sending the listing.
	for _, entries := range []*[]browseEntry{listing.Folders, listing.Files} {
		if entries != nil {
			*entries = slices.DeleteFunc(*entries, func(entry browseEntry) bool {
				return latest.Rights(share.source, path.Join(target.Path, entry.Name))&policy.View == 0
			})
		}
	}
	if target.Path != "/" {
		listing.Name = path.Base(target.Path)
	}
	writeJSON(w, http.StatusOK, listing)
}

func (a *App) previewIssueShareView(w http.ResponseWriter, r *http.Request) {
	if !a.acceptOrigin(r, false) {
		a.failure(w, errForbidden)
		return
	}
	share, err := a.findPreviewShare(r)
	if err != nil {
		a.failure(w, err)
		return
	}
	if !share.allows(previewView) {
		a.failure(w, errForbidden)
		return
	}
	if err := a.acceptPreviewShare(w, r, share); err != nil {
		a.failure(w, err)
		return
	}
	opened, err := a.previewSharedTarget(r.Context(), share, "/", policy.View)
	if err != nil {
		a.previewPathFailure(w, err)
		return
	}
	defer opened.target.File.Close()
	claims := previewClaims{
		Source: share.source, Root: share.root, Session: share.binding(),
		Expires: share.limitExpiry(a.clock().Add(previewTokenLifetime).Unix()),
	}
	if opened.root.Mode.IsRegular() {
		claims.Path, claims.Generation = share.root, previewGeneration(opened.root)
	} else {
		claims.Generation = previewShareRootGeneration(opened.root)
	}
	a.writePreviewToken(w, publicPreviewPurpose, claims)
}

type previewShareRead struct {
	share  previewShare
	target *readTarget
	root   source.Metadata
	action policy.Action
}

func (a *App) previewSharedTarget(ctx context.Context, share previewShare, clientPath string, action policy.Action) (previewShareRead, error) {
	canonical, err := share.resolve(clientPath)
	if err != nil {
		return previewShareRead{}, err
	}
	acl, err := a.policy.Snapshot(ctx, share.owner)
	if err != nil {
		return previewShareRead{}, err
	}
	disk := a.sources[share.source]
	if disk == nil || acl.Rights(share.source, canonical)&action != action {
		return previewShareRead{}, errForbidden
	}
	root, err := statPreviewSharePath(disk, share.root)
	if err != nil {
		return previewShareRead{}, err
	}
	if pinned := share.settings.UploadRoot; pinned != nil && !pinned.Same(root.Identity) {
		return previewShareRead{}, errNotFound
	}
	before := root
	if canonical != share.root {
		before, err = statPreviewSharePath(disk, canonical)
		if err != nil {
			return previewShareRead{}, err
		}
	}
	target, err := a.resolveCanonicalRead(acl, share.source, canonical, action)
	if err != nil {
		return previewShareRead{}, err
	}
	if !samePreviewShareRevision(before, target.Metadata) {
		_ = target.File.Close()
		return previewShareRead{}, errNotFound
	}
	opened := previewShareRead{share: share, target: target, root: root, action: action}
	target.ACL, err = a.revalidatePreviewShare(ctx, opened)
	if err != nil {
		_ = target.File.Close()
		return previewShareRead{}, err
	}
	return opened, nil
}

func statPreviewSharePath(disk *source.Source, canonical string) (source.Metadata, error) {
	relative := strings.TrimPrefix(canonical, "/")
	if relative == "" {
		relative = "."
	}
	meta, err := disk.StatRead(relative)
	return meta, browseFileError(err)
}

func samePreviewShareRevision(first, current source.Metadata) bool {
	return first.Mode == current.Mode && previewGeneration(first) == previewGeneration(current)
}

func previewShareRootGeneration(meta source.Metadata) string {
	if meta.Mode.IsDir() && meta.Identity.Known() {
		// Directory tokens stay valid when the same folder's contents change.
		meta = source.Metadata{Identity: meta.Identity}
	}
	return previewGeneration(meta)
}

func (a *App) revalidatePreviewShare(ctx context.Context, opened previewShareRead) (*policy.Snapshot, error) {
	share, target := opened.share, opened.target
	current, err := a.loadPreviewShare(ctx, share.hash)
	if err != nil {
		return nil, err
	}
	if current.binding() != share.binding() {
		return nil, errNotFound
	}
	acl, err := a.policy.Snapshot(ctx, current.owner)
	if err != nil {
		return nil, err
	}
	if acl.Rights(share.source, target.Path)&opened.action != opened.action {
		return nil, errForbidden
	}
	pinned, err := source.ReadMetadata(target.File)
	if err != nil {
		return nil, browseFileError(err)
	}
	visible, err := statPreviewSharePath(target.Source, target.Path)
	if err != nil {
		return nil, err
	}
	if !samePreviewShareRevision(target.Metadata, pinned) || !samePreviewShareRevision(pinned, visible) {
		return nil, errNotFound
	}
	if target.Path != share.root {
		root, err := statPreviewSharePath(target.Source, share.root)
		if err != nil {
			return nil, err
		}
		if previewShareRootGeneration(root) != previewShareRootGeneration(opened.root) {
			return nil, errNotFound
		}
	}
	return acl, nil
}

func (a *App) previewPublicFile(kind previewKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		share, err := a.findPreviewShare(r)
		if err != nil {
			a.failure(w, err)
			return
		}
		if !share.allows(kind) {
			a.failure(w, errForbidden)
			return
		}
		if err := a.acceptPreviewShare(w, r, share); err != nil {
			a.failure(w, err)
			return
		}
		_, name := previewRequestPath(r, kind)
		if name == "" {
			fail(w, http.StatusBadRequest, "file path is required")
			return
		}
		var claims previewClaims
		if kind == previewView || kind == previewMedia {
			claims, err = a.readPreviewToken(r, publicPreviewPurpose, share.source, share.binding())
			if err != nil {
				a.failure(w, err)
				return
			}
		}
		opened, err := a.previewSharedTarget(r.Context(), share, name, previewAction(kind))
		if err != nil {
			a.previewPathFailure(w, err)
			return
		}
		target := opened.target
		defer target.File.Close()
		if kind == previewView || kind == previewMedia {
			if checkPreviewTarget(target, claims) != nil ||
				claims.Path == "" && claims.Generation != "" && claims.Generation != previewShareRootGeneration(opened.root) {
				a.failure(w, errForbidden)
				return
			}
		}
		w = &previewShareWriter{
			ResponseWriter: w,
			check: func(status int) error {
				if kind == previewDownload && r.Method == http.MethodGet &&
					(status == http.StatusOK || status == http.StatusPartialContent) {
					return a.countPreviewDownload(r.Context(), opened)
				}
				_, err := a.revalidatePreviewShare(r.Context(), opened)
				return err
			},
			fail: a.failure,
		}
		a.servePreviewFile(w, r, target, kind)
	}
}

func (a *App) countPreviewDownload(ctx context.Context, opened previewShareRead) error {
	// The writer reservation keeps share and ACL updates out of the interval
	// between validation and accounting. The response streams afterwards.
	return store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		if _, err := a.revalidatePreviewShare(ctx, opened); err != nil {
			return err
		}
		limit := int64(9223372036854775807)
		if opened.share.settings.MaxDownloads > 0 {
			limit = opened.share.settings.MaxDownloads
		}
		res, err := tx.ExecContext(ctx, `
UPDATE shares SET downloads=downloads+1
WHERE hash=? AND downloads < ?`, opened.share.hash, limit)
		if err != nil {
			return err
		}
		changed, err := res.RowsAffected()
		if err == nil && changed != 1 {
			return errNotFound
		}
		return err
	})
}

// Check before emitting any file response, including HEAD and range metadata.
// The file passed to the renderer is always the original pinned handle.
type previewShareWriter struct {
	http.ResponseWriter
	check   func(int) error
	fail    func(http.ResponseWriter, error)
	wrote   bool
	blocked error
}

func (w *previewShareWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *previewShareWriter) WriteHeader(status int) {
	if w.wrote {
		return
	}
	w.wrote = true
	if err := w.check(status); err != nil {
		w.blocked = err
		for _, header := range []string{"Content-Length", "Content-Disposition", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified", "Set-Cookie"} {
			w.Header().Del(header)
		}
		w.fail(w.ResponseWriter, err)
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *previewShareWriter) Write(data []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	if w.blocked != nil {
		return 0, w.blocked
	}
	return w.ResponseWriter.Write(data)
}

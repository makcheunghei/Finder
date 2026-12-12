package app

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"

	"finder.local/backend/internal/httpdeadline"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"finder.local/backend/internal/upload"
	"golang.org/x/sys/unix"
)

var (
	errPublicUploadInput    = errors.New("invalid public upload")
	errPublicUploadConflict = errors.New("upload destination or session has changed")
	errPublicUploadTooLarge = errors.New("upload exceeds the allowed size")
)

type publicUploadHeaders struct {
	session       string
	offset, total int64
}

type publicUploadReceipt struct {
	Offset   int64 `json:"offset"`
	Total    int64 `json:"total"`
	Complete bool  `json:"complete"`
}

type publicUploadRoots struct {
	Root, Parent source.Identity
}

func (r publicUploadRoots) same(other publicUploadRoots) bool {
	return r.Root.Same(other.Root) && r.Parent.Same(other.Parent)
}

type publicUploadTarget struct {
	share                 previewShare
	disk                  *source.Source
	clientPath, canonical string
	roots                 publicUploadRoots
}

func (t publicUploadTarget) binding() string {
	return t.share.binding() + ":" + strconv.FormatInt(t.share.ownerVersion, 10)
}

func (a *App) postPublicUpload(w http.ResponseWriter, r *http.Request) {
	if !a.acceptOrigin(r, false) {
		a.failure(w, errForbidden)
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query["hash"]) != 1 || len(query["path"]) != 1 {
		writePublicUploadError(a, w, errPublicUploadInput)
		return
	}
	share, err := a.loadPreviewShare(r.Context(), query.Get("hash"))
	if err == nil && !share.settings.AllowUpload && share.settings.ShareType != "upload" {
		err = errForbidden
	}
	if err == nil {
		err = a.acceptPreviewShare(w, r, share)
	}
	var target publicUploadTarget
	if err == nil {
		target, err = a.resolvePublicUpload(r.Context(), a.db.Reader, share, query.Get("path"))
	}
	if err != nil {
		writePublicUploadError(a, w, err)
		return
	}
	headers, err := parsePublicUploadHeaders(r.Header)
	if err != nil {
		writePublicUploadError(a, w, err)
		return
	}
	if headers.session == "" {
		err := a.uploadPublicWhole(w, r, target)
		if err != nil {
			writePublicUploadBodyError(a, w, r, err)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	cap := target.share.settings.MaxUploadSize
	if cap > 0 && headers.total > cap || r.ContentLength > upload.ChunkSize {
		writePublicUploadError(a, w, errPublicUploadTooLarge)
		return
	}
	reader, finish := httpdeadline.Upload(w, http.MaxBytesReader(w, r.Body, upload.ChunkSize))
	body, err := io.ReadAll(reader)
	finish()
	if err != nil {
		writePublicUploadBodyError(a, w, r, publicUploadBodyError(err))
		return
	}
	if int64(len(body)) > headers.total-headers.offset ||
		len(body) == 0 && headers.total != 0 {
		writePublicUploadError(a, w, errPublicUploadConflict)
		return
	}
	receipt, err := a.uploadPublicChunk(r.Context(), target, headers, body)
	if err != nil {
		writePublicUploadError(a, w, err)
		return
	}
	writeJSON(w, http.StatusOK, receipt)
}

func parsePublicUploadHeaders(headers http.Header) (publicUploadHeaders, error) {
	session := headers.Values("X-File-Upload-Session")
	offset := headers.Values("X-File-Chunk-Offset")
	total := headers.Values("X-File-Total-Size")
	if len(session)+len(offset)+len(total) == 0 {
		return publicUploadHeaders{}, nil
	}
	if len(session) != 1 || len(offset) != 1 || len(total) != 1 ||
		session[0] == "" || len(session[0]) > 256 || strings.TrimSpace(session[0]) != session[0] {
		return publicUploadHeaders{}, errPublicUploadInput
	}
	start, err := uploadNumber(offset[0])
	if err != nil {
		return publicUploadHeaders{}, errPublicUploadInput
	}
	length, err := uploadNumber(total[0])
	if err != nil || start > length {
		return publicUploadHeaders{}, errPublicUploadInput
	}
	return publicUploadHeaders{session: session[0], offset: start, total: length}, nil
}

func (a *App) resolvePublicUpload(ctx context.Context, db shareUserReader, share previewShare,
	clientPath string) (publicUploadTarget, error) {
	name, err := share.resolve(clientPath)
	if err != nil || name == share.root {
		return publicUploadTarget{}, errPublicUploadInput
	}
	if !share.settings.AllowUpload && share.settings.ShareType != "upload" {
		return publicUploadTarget{}, errForbidden
	}
	owner, err := checkedShareOwner(ctx, db, share.owner.UserID)
	if err != nil {
		return publicUploadTarget{}, err
	}
	acl, err := a.policy.Snapshot(ctx, owner)
	if err != nil {
		return publicUploadTarget{}, err
	}
	disk := a.sources[share.source]
	if disk == nil || disk.ReadOnly || acl.Rights(share.source, share.root)&policy.View == 0 ||
		acl.Rights(share.source, name)&policy.Create == 0 {
		return publicUploadTarget{}, errForbidden
	}
	root, err := statPreviewSharePath(disk, share.root)
	if err != nil {
		return publicUploadTarget{}, err
	}
	if !root.Mode.IsDir() || !root.Identity.Known() {
		return publicUploadTarget{}, errPublicUploadConflict
	}
	if pinned := share.settings.UploadRoot; pinned != nil && !pinned.Same(root.Identity) {
		return publicUploadTarget{}, errPublicUploadConflict
	}
	parent, err := statPreviewSharePath(disk, path.Dir(name))
	if err != nil {
		return publicUploadTarget{}, err
	}
	if !parent.Mode.IsDir() || !parent.Identity.Known() {
		return publicUploadTarget{}, errPublicUploadConflict
	}
	return publicUploadTarget{
		share: share, disk: disk, clientPath: clientPath, canonical: name,
		roots: publicUploadRoots{Root: root.Identity, Parent: parent.Identity},
	}, nil
}

func (a *App) recheckPublicUpload(ctx context.Context, tx *sql.Tx, target publicUploadTarget) error {
	current, err := a.readPreviewShare(ctx, tx, target.share.hash)
	if err != nil {
		return err
	}
	latest, err := a.resolvePublicUpload(ctx, tx, current, target.clientPath)
	if err != nil {
		return err
	}
	if latest.binding() != target.binding() || latest.canonical != target.canonical || !latest.roots.same(target.roots) {
		return errPublicUploadConflict
	}
	return nil
}

func (t publicUploadTarget) lockPath() jobPath {
	return jobPath{source: t.share.source, path: path.Dir(t.canonical)}
}

func (a *App) uploadPublicWhole(w http.ResponseWriter, r *http.Request, target publicUploadTarget) error {
	cap := target.share.settings.MaxUploadSize
	if cap > 0 && r.ContentLength > cap {
		return errPublicUploadTooLarge
	}
	if err := target.requireAbsent(); err != nil {
		return err
	}
	key, err := newShareKey()
	if err != nil {
		return err
	}
	stage, err := target.disk.OpenWriteDir(source.StageArea, ".")
	if err != nil {
		return err
	}
	defer stage.Close()
	name := publicUploadStageName(key)
	f, err := stage.Create(name, 0600)
	if err != nil {
		return err
	}
	created, err := source.WriteFileInfo(f)
	if err != nil {
		_ = f.Close()
		return err
	}
	defer func() {
		// Remove only our unpublished private object. Once moved, this name
		// no longer exists in the stage directory.
		if err := stage.Remove(name, created); err == nil {
			_ = stage.Sync()
		} else if !errors.Is(err, fs.ErrNotExist) {
			a.log.Printf("remove unpublished public upload: %v", err)
		}
	}()
	body := r.Body
	if cap > 0 && cap < math.MaxInt64 {
		body = http.MaxBytesReader(w, r.Body, cap)
	}
	reader, finish := httpdeadline.Upload(w, body)
	n, err := io.Copy(f, reader)
	finish()
	if err != nil {
		_ = f.Close()
		return publicUploadBodyError(err)
	}
	if r.ContentLength >= 0 && n != r.ContentLength {
		_ = f.Close()
		return errPublicUploadInput
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	ready, err := source.WriteFileInfo(f)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	if err := stage.Sync(); err != nil {
		return err
	}
	unlock, err := a.lockJobPaths(r.Context(), target.lockPath())
	if err != nil {
		return err
	}
	defer unlock()
	return store.Write(r.Context(), a.db.Writer, func(tx *sql.Tx) error {
		if err := a.recheckPublicUpload(r.Context(), tx, target); err != nil {
			return err
		}
		_, err := publishPublicUpload(target, stage, name, ready)
		return err
	})
}

func publicUploadBodyError(err error) error {
	var maxBytes *http.MaxBytesError
	if errors.As(err, &maxBytes) {
		return errPublicUploadTooLarge
	}
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) {
		return err
	}
	return errPublicUploadInput
}

func writePublicUploadBodyError(a *App, w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		uploadTimeout(w, r)
		return
	}
	writePublicUploadError(a, w, err)
}

func writePublicUploadError(a *App, w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errPublicUploadInput), errors.Is(err, errBrowsePath):
		fail(w, http.StatusBadRequest, "invalid public upload")
	case errors.Is(err, errPublicUploadConflict), errors.Is(err, upload.ErrPrefix):
		fail(w, http.StatusConflict, errPublicUploadConflict.Error())
	case errors.Is(err, errPublicUploadTooLarge):
		fail(w, http.StatusRequestEntityTooLarge, errPublicUploadTooLarge.Error())
	case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT):
		fail(w, http.StatusInsufficientStorage, "insufficient upload storage")
	default:
		a.failure(w, err)
	}
}

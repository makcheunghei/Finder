package app

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"finder.local/backend/internal/archive"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
)

// A listing is a read of the archive, never a grant to read its contents by path.
func (a *App) previewArchive(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	s, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["source"]) != 1 || q.Get("source") == "" || len(q["path"]) != 1 || !archivePath(q.Get("path"), false) {
		fail(w, 400, "invalid archive location")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	target, err := a.resolveRead(ctx, s.User.Principal, q.Get("source"), q.Get("path"), policy.View|policy.Download)
	if err != nil {
		a.failure(w, err)
		return
	}
	defer target.File.Close()
	format := archive.Format(target.Path)
	if format == "" || !target.Metadata.Mode.IsRegular() {
		fail(w, 422, "不支援此壓縮檔格式。")
		return
	}
	select {
	case a.archiveSlots <- struct{}{}:
		defer func() { <-a.archiveSlots }()
	case <-ctx.Done():
		fail(w, 503, "預覽逾時，請稍後再試。")
		return
	}
	listing, err := archive.List(ctx, target.File, target.Metadata.Size, format)
	switch {
	case errors.Is(err, archive.ErrLimit):
		fail(w, 413, "壓縮檔超出預覽上限。")
	case errors.Is(err, archive.ErrAmbiguous):
		fail(w, 422, "無法辨識 ZIP 檔名編碼。")
	case ctx.Err() != nil:
		fail(w, 503, "預覽逾時，請稍後再試。")
	case err != nil:
		fail(w, 422, "無法預覽，壓縮檔可能已損壞、已加密或格式不受支援。")
	default:
		meta, err := source.ReadMetadata(target.File)
		if err != nil || meta != target.Metadata {
			fail(w, 409, "壓縮檔已變更，請重新開啟。")
			return
		}
		if err := a.authorizeJobPath(ctx, s.User.UserID, target.Source.Name, target.Path, policy.View|policy.Download); err != nil {
			a.failure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, listing)
	}
}

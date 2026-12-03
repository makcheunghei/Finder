package web

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/internal/activity"
	"github.com/gtsteffaniak/filebrowser/backend/internal/adapters/fs/files"
	"github.com/gtsteffaniak/filebrowser/backend/internal/adapters/fs/fileutils"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/access"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/share"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
	"github.com/gtsteffaniak/filebrowser/backend/internal/logger"
)

var errShareUploadSize = errors.New("file exceeds this share's upload size limit")
var errShareChunkTooLarge = errors.New("chunk exceeds declared total size")
var errShareChunkConflict = errors.New("chunk does not match the previous upload")

func checkShareUploadSize(link share.Share, sizes ...int64) error {
	for _, size := range sizes {
		if link.MaxUploadSize > 0 && size > link.MaxUploadSize {
			return errShareUploadSize
		}
	}
	return nil
}

// copyShareUpload copies at most limit bytes and checks for an extra byte without staging it.
func copyShareUpload(dst io.Writer, src io.Reader, limit int64, overflow error) (int64, error) {
	if limit < 0 || limit == math.MaxInt64 {
		return io.Copy(dst, src)
	}
	n, err := io.Copy(dst, io.LimitReader(src, limit))
	if err != nil || n < limit {
		return n, err
	}
	var next [1]byte
	if _, err = io.ReadFull(src, next[:]); err == nil {
		return n, overflow
	}
	if errors.Is(err, io.EOF) {
		return n, nil
	}
	return n, err
}

func shareUploadBody(w io.Writer, r *http.Request, link share.Share) (int64, error) {
	if link.MaxUploadSize > 0 {
		return copyShareUpload(w, r.Body, link.MaxUploadSize, errShareUploadSize)
	}
	return io.Copy(w, r.Body)
}

func withCurrentShareUpload(d *Context, r *http.Request, source, indexPath, realPath string, size int64, modify bool, publish func() error) error {
	if d.Share.Hash == "" {
		unlock, err := beginFinderOrdinaryMutation()
		if err != nil {
			return err
		}
		defer unlock()
		return publish()
	}
	if !state.FinderMutationBarrier.TryRLock() {
		return state.ErrFinderMutationBusy
	}
	defer state.FinderMutationBarrier.RUnlock()
	// Resolve the account before taking the share lock. State shutdown acquires
	// the user lock before the share lock.
	owner, err := state.UserForShareOwner(d.Share)
	if err != nil {
		return state.ErrShareUnavailable
	}
	return state.WithActiveShareUpload(d.Share.Hash, func(link share.Share) error {
		if link.UserID != owner.ID || link.SourcePath != d.Share.SourcePath || link.Path != d.Share.Path ||
			link.PasswordHash != d.Share.PasswordHash || link.QuotaLimitBytes != d.Share.QuotaLimitBytes {
			return state.ErrShareUnavailable
		}
		if d.User == nil || (link.DisableAnonymous && d.User.Username == "anonymous") ||
			(len(link.AllowedUsernames) > 0 && !slices.Contains(link.AllowedUsernames, d.User.Username)) {
			return state.ErrShareUnavailable
		}
		overwrite := r.URL.Query().Get("override") == "true" || r.URL.Query().Get("action") == "override"
		if (modify && (!link.AllowModify || (link.MCPManaged && link.ShareType == "upload"))) ||
			(!modify && link.ShareType != "upload" && !link.AllowCreate) ||
			(overwrite && (!link.AllowReplacements || (link.MCPManaged && link.ShareType == "upload"))) {
			return state.ErrShareUnavailable
		}
		perms, err := owner.FilePermsForSourceName(source)
		if err != nil || ((modify || overwrite) && !perms.Modify) || (!modify && !overwrite && !perms.Create) {
			return state.ErrShareUnavailable
		}
		ownerScope, err := owner.GetScopeForSourceName(source)
		scopePath, sharePath := path.Clean("/"+ownerScope), path.Clean("/"+link.Path)
		if err != nil || (scopePath != "/" && sharePath != scopePath && !strings.HasPrefix(sharePath, scopePath+"/")) {
			return state.ErrShareUnavailable
		}
		cfg := settings.Config.Server.NameToSource[source]
		idx := indexing.GetIndex(source)
		if cfg == nil || cfg.Config.Private || cfg.Config.Disabled || idx == nil || idx.Config.ReadOnly {
			return state.ErrShareUnavailable
		}
		resolved, err := idx.GetRealPathForMutation(sharePath, indexPath)
		if err != nil || resolved != realPath ||
			!state.AccessPermitted(idx.Path, utils.IndexPathFromNormalized(indexPath, true), owner.Username) ||
			!state.AccessPermittedAtRealPath(idx, owner.Username, realPath, access.IsDirAtRealPath(realPath)) {
			return state.ErrShareUnavailable
		}
		if err := checkShareUploadSize(link, size); err != nil {
			return err
		}
		return publish()
	})
}

func shareUploadErrorStatus(err error) int {
	switch {
	case errors.Is(err, errShareUploadSize):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, errShareChunkTooLarge):
		return http.StatusBadRequest
	case errors.Is(err, state.ErrShareUnavailable):
		return http.StatusForbidden
	case errors.Is(err, errShareChunkConflict), errors.Is(err, state.ErrFinderMutationBusy), errors.Is(err, os.ErrExist):
		return http.StatusConflict
	default:
		return ErrToStatus(err)
	}
}

// Each request locks its target while comparing or appending the acknowledged prefix.
// The lease and quota reservation persist across requests; the mutex does not.
var shareUploadSegmentLocks [64]sync.Mutex

func shareUploadSessionKey(hash, realPath, session string) string {
	mac := hmac.New(sha256.New, []byte(settings.Config.Auth.Key))
	mac.Write([]byte(hash + "\x00" + realPath + "\x00" + session))
	return hex.EncodeToString(mac.Sum(nil))
}

func openShareUploadSegment(tempPath string, offset, total int64) (*os.File, error) {
	totalPath := tempPath + ".size"
	totalBytes, err := os.ReadFile(totalPath)
	if errors.Is(err, os.ErrNotExist) && offset == 0 {
		if err = os.WriteFile(totalPath, []byte(strconv.FormatInt(total, 10)), 0600); err != nil {
			return nil, err
		}
		totalBytes = []byte(strconv.FormatInt(total, 10))
	} else if errors.Is(err, os.ErrNotExist) {
		return nil, errShareChunkConflict
	} else if err != nil {
		return nil, err
	}
	if string(totalBytes) != strconv.FormatInt(total, 10) {
		return nil, errShareChunkConflict
	}
	flags := os.O_RDWR
	if offset == 0 {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(tempPath, flags, fileutils.PermFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errShareChunkConflict
	}
	return f, err
}

func appendShareUploadSegment(file *os.File, body io.Reader, contentLength, offset, total int64) (assembled, received int64, err error) {
	info, err := file.Stat()
	if err != nil {
		return 0, 0, err
	}
	current := info.Size()
	if offset > current || current > total {
		return current, 0, errShareChunkConflict
	}
	if offset < current {
		incoming := sha256.New()
		size, err := copyShareUpload(incoming, body, current-offset, errShareChunkConflict)
		if err != nil {
			return current, 0, err
		}
		if err = validateReceivedBytes(size, 0, false, contentLength); err != nil {
			return current, 0, err
		}
		existing := sha256.New()
		if _, err = io.Copy(existing, io.NewSectionReader(file, offset, size)); err != nil {
			return current, 0, err
		}
		if size == 0 || !hmac.Equal(incoming.Sum(nil), existing.Sum(nil)) {
			return current, 0, errShareChunkConflict
		}
		return current, size, nil
	}
	if _, err = file.Seek(offset, io.SeekStart); err != nil {
		return current, 0, err
	}
	n, err := copyShareUpload(file, body, total-offset, errShareChunkTooLarge)
	if err == nil {
		err = validateReceivedBytes(n, 0, false, contentLength)
	}
	if err == nil {
		err = file.Sync()
	}
	if err != nil {
		rollbackChunkForResume(file, file.Name(), offset)
		return current, 0, err
	}
	return current + n, n, nil
}

func shareChunkUpload(w http.ResponseWriter, r *http.Request, d *Context, source, path, fullIndexPath, realPath string) (int, error) {
	digest := sha256.Sum256([]byte(realPath))
	mu := &shareUploadSegmentLocks[int(digest[0])%len(shareUploadSegmentLocks)]
	mu.Lock()
	defer mu.Unlock()

	clientSession, sessionErr := parseUploadSession(r)
	receiptID := shareUploadReceiptID(d, source, fullIndexPath, clientSession)
	_, targetErr := os.Lstat(realPath)
	if receiptID != "" {
		receipt, found, err := state.GetShareUploadReceipt(receiptID)
		if found {
			return replayShareUploadReceipt(w, r, d, source, fullIndexPath, realPath, receipt)
		}
		if err != nil && targetErr != nil {
			return http.StatusInternalServerError, fmt.Errorf("upload receipt storage is unavailable")
		}
	}
	if targetErr == nil {
		abortConflictingUpload(w, r)
		return http.StatusConflict, errShareChunkConflict
	}
	if !errors.Is(targetErr, os.ErrNotExist) {
		return shareUploadErrorStatus(targetErr), fmt.Errorf("upload destination is unavailable")
	}

	offset, err := strconv.ParseInt(r.Header.Get("X-File-Chunk-Offset"), 10, 64)
	if err != nil {
		return http.StatusBadRequest, fmt.Errorf("invalid chunk offset")
	}
	total, known, err := parseUploadTotalSize(r)
	if err != nil || !known {
		return http.StatusBadRequest, fmt.Errorf("a valid X-File-Total-Size is required")
	}
	if err := checkShareUploadSize(d.Share, total, r.ContentLength); err != nil {
		return shareUploadErrorStatus(err), err
	}
	if err := validateChunkBounds(offset, r.ContentLength, total); err != nil {
		return http.StatusBadRequest, err
	}
	if sessionErr != nil {
		return http.StatusBadRequest, sessionErr
	}
	// Scope client-provided upload session IDs to this share and destination.
	session := shareUploadSessionKey(d.Share.Hash, realPath, "chunk:"+clientSession)
	if err := activeUploadSessions.acquire(realPath, session); err != nil {
		abortConflictingUpload(w, r)
		return http.StatusConflict, errShareChunkConflict
	}
	tempPath := uploadTempPath(realPath, session)
	retain := false
	defer func() {
		if !retain {
			activeUploadSessions.release(realPath, session)
			releaseUploadQuota(session)
		}
	}()
	quotaCtx := uploadQuotaContext(d, source, fullIndexPath, realPath, r, session, total, true)
	file, err := openShareUploadSegment(tempPath, offset, total)
	if err != nil {
		_, statErr := os.Stat(tempPath)
		retain = statErr == nil
		return shareUploadErrorStatus(err), err
	}
	defer file.Close()
	if err := checkUploadQuota(quotaCtx); err != nil {
		if info, statErr := file.Stat(); statErr == nil && info.Size() > 0 {
			retain = true
		} else {
			_ = file.Close()
			_ = os.Remove(tempPath)
			_ = os.Remove(tempPath + ".size")
		}
		return renderQuotaError(w, r, err)
	}
	retain = true
	chunkHash := sha256.New()
	var body io.Reader = r.Body
	if receiptID != "" {
		body = io.TeeReader(body, chunkHash)
	}
	assembled, received, err := appendShareUploadSegment(file, body, r.ContentLength, offset, total)
	if err != nil {
		if _, paused := publicPauseCache.Get(publicPauseUploadCacheKey(d.Share.Hash, source, path)); paused {
			publicPauseCache.Delete(publicPauseUploadCacheKey(d.Share.Hash, source, path))
			return 499, nil
		}
		return shareUploadErrorStatus(err), err
	}
	if assembled == total {
		if received != total-offset {
			return http.StatusConflict, errShareChunkConflict
		}
		var staged os.FileInfo
		if receiptID != "" {
			staged, err = file.Stat()
			if err != nil {
				return http.StatusInternalServerError, err
			}
		}
		if err := file.Close(); err != nil {
			return http.StatusInternalServerError, err
		}
		var version string
		err = withCurrentShareUpload(d, r, source, fullIndexPath, realPath, assembled, false, func() error {
			if err := files.MoveResource(false, source, source, tempPath, realPath); err != nil {
				return err
			}
			version = publishedShareUploadVersion(realPath, staged)
			return nil
		})
		if err != nil {
			if errors.Is(err, state.ErrShareUnavailable) || errors.Is(err, errShareUploadSize) || errors.Is(err, os.ErrExist) {
				_ = os.Remove(tempPath)
				_ = os.Remove(tempPath + ".size")
				retain = false
			}
			return shareUploadErrorStatus(err), err
		}
		_ = os.Remove(tempPath + ".size")
		retain = false
		reconcileSharesAfterMove(false, source, source, tempPath, realPath)
		if err := commitUploadQuotaAfterMove(quotaCtx); err != nil {
			retain = true
			activeUploadSessions.release(realPath, session)
			return renderQuotaError(w, r, err)
		}
		activity.RecordUpload(r, toActor(d), source, path, false)
		if version != "" {
			receipt := state.ShareUploadReceipt{
				Target: shareUploadReceiptTarget(realPath), Version: version,
				Offset: offset, Total: total, FinalChunkHash: chunkHash.Sum(nil),
			}
			// A lost HTTP response must not cancel recording a committed upload.
			if err := state.SaveShareUploadReceipt(receiptID, receipt); err != nil {
				logger.Warningf("could not persist completed share upload receipt")
			}
		}
	}
	return http.StatusOK, writeChunkUploadResponse(w, assembled, total, assembled == total)
}

func shareUploadExpired(link share.Share) bool {
	return link.Expire > 0 && link.Expire <= time.Now().Unix()
}

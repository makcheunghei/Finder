package web

import (
	"crypto/hmac"
	"crypto/sha256"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
)

// Legacy session strings still support staging and resume, but only a
// per-upload UUID may identify a completed upload.
func shareUploadReceiptID(d *Context, source, indexPath, session string) string {
	id, err := uuid.Parse(session)
	if err != nil || id.String() != session || id.Variant() != uuid.RFC4122 ||
		(id.Version() != 4 && id.Version() != 7) || d.User == nil {
		return ""
	}
	target := strings.Join([]string{source, indexPath}, "\x00")
	viewer := strconv.FormatUint(d.User.ID, 10) + ":" + d.User.Username
	return shareUploadSessionKey(d.Share.Hash, target, "receipt:"+viewer+"\x00"+session)
}

func shareUploadReceiptTarget(realPath string) string {
	return shareUploadSessionKey("", realPath, "receipt-target")
}

// The destination must be the staged inode that this request just published.
// The generation is derived after rename, which can itself change ctime.
func publishedShareUploadVersion(realPath string, staged os.FileInfo) string {
	if staged == nil {
		return ""
	}
	info, err := os.Lstat(realPath)
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(staged, info) ||
		info.Size() != staged.Size() || !info.ModTime().Equal(staged.ModTime()) {
		return ""
	}
	generation, err := finderMCPFileGeneration(info)
	if err != nil {
		return ""
	}
	return generation
}

func replayShareUploadReceipt(w http.ResponseWriter, r *http.Request, d *Context, source, indexPath, realPath string, receipt state.ShareUploadReceipt) (int, error) {
	conflict := func() (int, error) {
		abortConflictingUpload(w, r)
		return http.StatusConflict, errShareChunkConflict
	}
	offset, offsetErr := strconv.ParseInt(r.Header.Get("X-File-Chunk-Offset"), 10, 64)
	total, known, totalErr := parseUploadTotalSize(r)
	if offsetErr != nil || totalErr != nil || !known || offset != receipt.Offset || total != receipt.Total ||
		!hmac.Equal([]byte(receipt.Target), []byte(shareUploadReceiptTarget(realPath))) {
		return conflict()
	}
	expectedSize := total - offset
	if expectedSize < 0 || (r.ContentLength >= 0 && r.ContentLength != expectedSize) {
		return conflict()
	}
	digest := sha256.New()
	written, err := copyShareUpload(digest, r.Body, expectedSize, errShareChunkConflict)
	if err != nil || written != expectedSize || !hmac.Equal(digest.Sum(nil), receipt.FinalChunkHash) {
		return conflict()
	}
	err = withCurrentShareUpload(d, r, source, indexPath, realPath, total, false, func() error {
		info, err := os.Lstat(realPath)
		if err != nil || !info.Mode().IsRegular() {
			return errShareChunkConflict
		}
		current, err := finderMCPFileGeneration(info)
		if err != nil || current != receipt.Version {
			return errShareChunkConflict
		}
		return nil
	})
	if err != nil {
		return conflict()
	}
	return http.StatusOK, writeChunkUploadResponse(w, total, total, true)
}

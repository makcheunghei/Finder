package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sync"
	"time"
)

const (
	finderMCPDefaultFileScanBytes = 10 << 20
	finderMCPMaxFileScanBytes     = 64 << 20
	finderMCPFileIOTimeout        = 5 * time.Second
)

var (
	errMCPFileLimit       = errors.New("file I/O limit exceeded")
	errMCPFileChanged     = errors.New("file changed during operation")
	errMCPFileUnsupported = errors.New("unsupported file type or filesystem operation")
)

type finderMCPFileSnapshot struct {
	info os.FileInfo
	hash string
	data []byte
}

type finderMCPFileMemo struct {
	hash  *string
	lines *int
}

var finderMCPFileMemoCache = struct {
	sync.Mutex
	entries map[string]finderMCPFileMemo
}{entries: make(map[string]finderMCPFileMemo)}

func finderMCPFileMemoAt(version string) finderMCPFileMemo {
	finderMCPFileMemoCache.Lock()
	defer finderMCPFileMemoCache.Unlock()
	return finderMCPFileMemoCache.entries[version]
}

func finderMCPRememberFile(version string, hash *string, lines *int) {
	finderMCPFileMemoCache.Lock()
	defer finderMCPFileMemoCache.Unlock()
	entries := finderMCPFileMemoCache.entries
	entry, known := entries[version]
	if !known && len(entries) >= 256 {
		clear(entries)
	}
	if hash != nil {
		entry.hash = hash
	}
	if lines != nil {
		entry.lines = lines
	}
	entries[version] = entry
}

func finderMCPFileGeneration(info fs.FileInfo) (string, error) {
	device, inode, ctimeSec, ctimeNsec, ok := finderMCPFileIdentity(info)
	if !ok {
		return "", errMCPFileUnsupported
	}
	stamp := fmt.Sprintf("%d:%d:%d:%d:%d:%d:%d", device, inode, ctimeSec, ctimeNsec,
		info.ModTime().Unix(), info.ModTime().Nanosecond(), info.Size())
	digest := sha256.Sum256([]byte(stamp))
	return "fstat:" + hex.EncodeToString(digest[:]), nil
}

func finderMCPFileWantsScan(size int64, include *bool) bool {
	if include != nil {
		return *include
	}
	return size <= finderMCPDefaultFileScanBytes
}

// finderMCPFileVersion reads from the caller's authorized descriptor without
// changing its offset. Hash visibility is separate from strong version identity.
func finderMCPFileVersion(ctx context.Context, file *os.File, includeHash *bool) (string, *string, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	before, err := file.Stat()
	if err != nil {
		return "", nil, err
	}
	if !before.Mode().IsRegular() {
		return "", nil, errMCPFileUnsupported
	}
	version, err := finderMCPFileGeneration(before)
	if err != nil || !finderMCPFileWantsScan(before.Size(), includeHash) {
		return version, nil, err
	}
	if memo := finderMCPFileMemoAt(version); memo.hash != nil {
		return version, memo.hash, nil
	}
	snapshot, err := finderMCPScanFile(ctx, file, finderMCPMaxFileScanBytes, false)
	if err != nil {
		return "", nil, err
	}
	if !finderMCPFileStatMatches(before, snapshot.info) {
		return "", nil, errMCPFileChanged
	}
	finderMCPRememberFile(version, &snapshot.hash, nil)
	return version, &snapshot.hash, nil
}

func finderMCPScanFile(ctx context.Context, file *os.File, limit int64, retain bool) (finderMCPFileSnapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, finderMCPFileIOTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return finderMCPFileSnapshot{}, err
	}
	before, err := file.Stat()
	if err != nil {
		return finderMCPFileSnapshot{}, err
	}
	if !before.Mode().IsRegular() {
		return finderMCPFileSnapshot{}, errMCPFileUnsupported
	}
	if before.Size() < 0 || before.Size() > limit {
		return finderMCPFileSnapshot{}, errMCPFileLimit
	}

	snapshot := finderMCPFileSnapshot{info: before}
	if retain {
		snapshot.data = make([]byte, 0, before.Size())
	}
	digest := sha256.New()
	reader := io.NewSectionReader(file, 0, before.Size())
	buffer := make([]byte, 64<<10)
	var scanned int64
	for {
		if err := ctx.Err(); err != nil {
			return finderMCPFileSnapshot{}, err
		}
		n, readErr := reader.Read(buffer)
		if n > 0 {
			_, _ = digest.Write(buffer[:n])
			scanned += int64(n)
			if retain {
				snapshot.data = append(snapshot.data, buffer[:n]...)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return finderMCPFileSnapshot{}, readErr
		}
	}

	after, err := file.Stat()
	if err != nil {
		return finderMCPFileSnapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return finderMCPFileSnapshot{}, err
	}
	if scanned != before.Size() || !finderMCPFileStatMatches(before, after) {
		return finderMCPFileSnapshot{}, errMCPFileChanged
	}
	snapshot.hash = hex.EncodeToString(digest.Sum(nil))
	return snapshot, nil
}

func finderMCPFileStatMatches(before, after fs.FileInfo) bool {
	first, firstErr := finderMCPFileGeneration(before)
	second, secondErr := finderMCPFileGeneration(after)
	return firstErr == nil && secondErr == nil && first == second && before.Mode() == after.Mode()
}

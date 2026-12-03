package indexing

import (
	"context"
	"errors"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	dbsql "github.com/gtsteffaniak/filebrowser/backend/internal/database/sql"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing/iteminfo"
)

var ErrFinderIndexDisabled = errors.New("source indexing is disabled")

// FinderIndexRevision returns the current search revision and last explicit
// reindex. The revision lives with the index and includes ordinary index writes.
func (idx *Index) FinderIndexRevision(ctx context.Context) (dbsql.FinderIndexRevision, error) {
	if idx.Config.ResolvedRules.IndexingDisabled || idx.db == nil {
		return dbsql.FinderIndexRevision{}, ErrFinderIndexDisabled
	}
	return idx.db.FinderRevision(ctx, idx.Name)
}

func VisitFinderSearch(ctx context.Context, q dbsql.FinderIndexQuery, start func(dbsql.FinderIndexSearchSnapshot) bool, visit func(string, iteminfo.FileInfo) bool) error {
	if len(q.Sources) == 0 {
		start(dbsql.FinderIndexSearchSnapshot{})
		return nil
	}
	first := GetIndex(q.Sources[0].Name)
	if first == nil || first.db == nil || first.Config.ResolvedRules.IndexingDisabled {
		return ErrFinderIndexDisabled
	}
	return first.db.VisitFinderSearch(ctx, q, start, visit)
}

// FinderMIME uses a bounded read on an already contained file. It applies
// Finder's format overrides before using extensions and HTTP sniffing.
func FinderMIME(name string, file *os.File) string {
	ext := strings.ToLower(filepath.Ext(name))
	if value := iteminfo.RawImageMimeType(ext); value != "" {
		return value
	}
	if value := iteminfo.Model3DMimeType(ext); value != "" {
		return value
	}
	switch ext {
	case ".md":
		return "text/markdown"
	case ".heic", ".heif":
		return "image/heic"
	case ".kmz":
		return "application/vnd.google-earth.kmz"
	}
	value := strings.SplitN(mime.TypeByExtension(ext), ";", 2)[0]
	if value == "" {
		value = iteminfo.ExtendedMimeTypeCheck(ext)
	}
	if file != nil && (value == "" || value == "blob" || ext == ".ts" || ext == ".xcf") {
		var header [512]byte
		if n, _ := file.ReadAt(header[:], 0); n > 0 {
			value = strings.SplitN(http.DetectContentType(header[:n]), ";", 2)[0]
		}
	}
	if value == "" || value == "blob" {
		return "application/octet-stream"
	}
	return value
}

// A source has one manual publisher at a time. A queued worker can still be
// cancelled or paused while waiting for a prior scan to finish.
var finderReindexScans sync.Map

func (idx *Index) FinderReindexRunning() bool {
	_, active := finderReindexScans.Load(idx)
	return active
}

func (idx *Index) beginFinderReindex(ctx context.Context) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		done := make(chan struct{})
		if active, queued := finderReindexScans.LoadOrStore(idx, done); queued {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-active.(chan struct{}):
			}
			continue
		}
		return func() {
			finderReindexScans.Delete(idx)
			close(done)
		}, nil
	}
}

// ReindexFinderScope scans the requested logical directory through an anchored
// filesystem handle. Stale rows disappear only after the complete scan and a
// fresh authorization check. Symlinks are excluded like regular Finder scans.
func (idx *Index) ReindexFinderScope(ctx context.Context, root *os.Root, target string, authorize func(string) error, publish func() error) error {
	if idx.Config.ResolvedRules.IndexingDisabled || idx.db == nil {
		return ErrFinderIndexDisabled
	}
	finish, err := idx.beginFinderReindex(ctx)
	if err != nil {
		return err
	}
	defer finish()
	target = path.Clean("/" + target)
	items := make([]iteminfo.FileInfo, 0)
	folderSizes := make(map[string]uint64)
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		indexPath := target
		if name != "." {
			indexPath = path.Join(target, filepath.ToSlash(name))
		}
		if entry.IsDir() && indexPath != "/" {
			indexPath += "/"
		}
		hidden := IsHidden(indexPath)
		if (entry.Type()&fs.ModeSymlink != 0 || omitList[entry.Name()] ||
			idx.ShouldSkip(entry.IsDir(), indexPath, hidden, false, false)) && name != "." {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if err := authorize(indexPath); err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return nil
		}
		item := iteminfo.FileInfo{
			Path: indexPath, IsDir: info.IsDir(),
			ItemInfo: iteminfo.ItemInfo{
				Name: path.Base(indexPath), Hidden: hidden, ModTime: info.ModTime(),
				Created: getCreatedTime(info, filepath.Join(root.Name(), filepath.FromSlash(name))),
			},
		}
		if info.IsDir() {
			item.Type = "directory"
			folderSizes[indexPath] = 0
		} else {
			item.Size = idx.getFileSizeForDisplay(info)
			item.Type = FinderMIME(item.Name, nil)
			if !strings.HasPrefix(item.Type, "audio/") {
				setFilePreviewFlags(&item.ItemInfo, "")
			}
		}
		items = append(items, item)
		return nil
	})
	if err != nil {
		return err
	}
	// Parents precede children in WalkDir. Walk backwards once to aggregate
	// sizes and direct-child preview availability from the bottom up.
	previews := make(map[string]bool)
	for i := len(items) - 1; i >= 0; i-- {
		item := &items[i]
		parent := strings.TrimSuffix(path.Dir(strings.TrimSuffix(item.Path, "/")), "/") + "/"
		if item.IsDir {
			size := folderSizes[item.Path]
			if !idx.Config.UseLogicalSize && size < 4096 {
				size = 4096
			}
			folderSizes[item.Path] = size
			item.Size = int64(size)
			item.HasPreview = previews[item.Path]
		} else if item.HasPreview {
			previews[parent] = true
		}
		if item.Path != strings.TrimSuffix(target, "/")+"/" {
			folderSizes[parent] += uint64(item.Size)
		}
	}
	if err := idx.db.ReplaceFinderSubtree(ctx, idx.Name, target, items, publish); err != nil {
		return err
	}

	// Revise the previous rollup for the target and its ancestors without
	// adding each descendant a second time.
	prefix := strings.TrimSuffix(target, "/") + "/"
	idx.folderSizesMu.Lock()
	defer idx.folderSizesMu.Unlock()
	if idx.folderSizes == nil {
		idx.folderSizes = make(map[string]uint64)
	}
	if idx.folderSizesUnsynced == nil {
		idx.folderSizesUnsynced = make(map[string]struct{})
	}
	previous := idx.folderSizes[prefix]
	for key := range idx.folderSizes {
		if strings.HasPrefix(key, prefix) {
			delete(idx.folderSizes, key)
			delete(idx.folderSizesUnsynced, key)
		}
	}
	for key, size := range folderSizes {
		idx.folderSizes[key] = size
	}
	idx.updateFolderSizeAndParentsLocked(prefix, folderSizes[prefix], previous, false)
	return nil
}

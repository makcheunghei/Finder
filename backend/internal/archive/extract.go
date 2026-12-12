package archive

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

	"finder.local/backend/internal/source"
)

type ExtractOptions struct {
	Authorize  func(string) error
	Checkpoint Checkpoint
	Budget     uint64
}

type entry struct {
	name      string
	directory bool
	stream    bool
	size      int64
	mode      fs.FileMode
	modified  time.Time
}

type directory struct {
	explicit bool
	entry
}

type extractor struct {
	ctx           context.Context
	root          *source.WriteDir
	options       ExtractOptions
	paths         map[string]Entry
	pathBytes     int
	dirs          map[string]directory
	copied, total int64
	known         bool
	buffer        []byte
}

func (x *extractor) declare(e *entry) error {
	name, err := MemberPath(e.name, e.directory)
	if err != nil {
		return err
	}
	e.name = name
	if e.directory && (e.size != 0 || name != "." && e.mode.Perm()&0500 != 0500) {
		return ErrInvalid
	}
	if e.size < 0 || e.size > maxInt64()-x.total || uint64(x.total+e.size) > x.options.Budget {
		return ErrLimit
	}
	if err := x.tick(e.name, 0); err != nil {
		return err
	}
	if dir, exists := x.paths[e.name]; exists && (!dir.Directory || !e.directory || x.dirs[e.name].explicit) {
		return ErrInvalid
	}
	for parent := path.Dir(e.name); parent != "."; parent = path.Dir(parent) {
		if dir, exists := x.paths[parent]; exists {
			if !dir.Directory {
				return ErrInvalid
			}
			continue
		}
		x.paths[parent] = Entry{Path: parent, Directory: true}
		x.pathBytes += len(parent)
		x.dirs[parent] = directory{entry: entry{name: parent, directory: true, mode: 0755}}
		if len(x.paths) >= maxEntries {
			return ErrLimit
		}
	}
	if _, exists := x.paths[e.name]; !exists {
		x.pathBytes += len(e.name)
	}
	x.paths[e.name] = Entry{Path: e.name, Directory: e.directory, Size: e.size}
	if e.directory {
		x.dirs[e.name] = directory{explicit: true, entry: *e}
	}
	if len(x.paths) > maxEntries || x.pathBytes > maxMetadata {
		return ErrLimit
	}
	x.total += e.size
	return nil
}

func maxInt64() int64 { return int64(^uint64(0) >> 1) }

func (x *extractor) addDirectory(e entry) error {
	if x.root == nil {
		return nil
	}
	dir, close, err := x.openDir(e.name)
	if err != nil {
		return err
	}
	defer close()
	return dir.Sync()
}

func (x *extractor) writeFile(e entry, reader io.Reader) error {
	if x.root == nil {
		return x.copyBody(io.Discard, e, reader)
	}
	if err := x.allow(e.name); err != nil {
		return err
	}
	dir, close, err := x.openDir(path.Dir(e.name))
	if err != nil {
		return err
	}
	defer close()
	file, err := dir.Create(path.Base(e.name), 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := x.copyBody(file, e, reader); err != nil {
		return err
	}
	mode := e.mode.Perm()
	if !e.modified.IsZero() {
		if err := source.SetFileWriteMetadata(file, mode, e.modified); err != nil {
			return err
		}
	} else if err := file.Chmod(mode); err != nil {
		return err
	}
	return errors.Join(file.Sync(), dir.Sync())
}

func (x *extractor) openDir(name string) (*source.WriteDir, func(), error) {
	dir := x.root
	if name == "." {
		if err := x.allow(name); err != nil {
			return nil, nil, err
		}
		return dir, func() {}, nil
	}
	full := ""
	for child := range strings.SplitSeq(name, "/") {
		full = path.Join(full, child)
		if err := x.allow(full); err != nil {
			if dir != x.root {
				dir.Close()
			}
			return nil, nil, err
		}
		next, err := dir.OpenDir(child)
		if errors.Is(err, fs.ErrNotExist) {
			err = dir.Mkdir(child, 0700)
			if err == nil {
				next, err = dir.OpenDir(child)
			}
		}
		if dir != x.root {
			dir.Close()
		}
		if err != nil {
			return nil, nil, err
		}
		dir = next
	}
	return dir, func() { _ = dir.Close() }, nil
}

func (x *extractor) finalizeDirectories() error {
	names := make([]string, 0, len(x.dirs))
	for name := range x.dirs {
		if name != "." {
			names = append(names, name)
		}
	}
	// Set parent metadata last, after all child names are in place.
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	for _, name := range names {
		if err := x.tick(name, 0); err != nil {
			return err
		}
		dir, close, err := x.openDir(name)
		if err != nil {
			return err
		}
		info := x.dirs[name].entry
		mode := info.mode.Perm()
		if info.modified.IsZero() {
			now, err := dir.Self()
			if err != nil {
				close()
				return err
			}
			info.modified = now.Modified
		}
		err = errors.Join(dir.SetMetadata(mode, info.modified), dir.Sync())
		close()
		if err != nil {
			return err
		}
	}
	info, err := x.root.Self()
	if err != nil {
		return err
	}
	return errors.Join(x.root.SetMetadata(0755, info.Modified), x.root.Sync())
}

func (x *extractor) allow(name string) error {
	if x.options.Authorize != nil {
		return x.options.Authorize(name)
	}
	return nil
}

func (x *extractor) tick(name string, n int) error {
	if err := x.ctx.Err(); err != nil {
		return err
	}
	x.copied += int64(n)
	if x.options.Checkpoint != nil {
		return x.options.Checkpoint(name, x.copied, x.total, x.known)
	}
	return nil
}

func defaultMode(dir bool) fs.FileMode {
	if dir {
		return 0755
	}
	return 0644
}

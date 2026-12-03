package web

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing"
)

type finderArchiveSource struct {
	ctx    context.Context
	user   *users.User
	index  *indexing.Index
	source string
	scope  string
}

func (s finderArchiveSource) authorize(relative string) error {
	if err := state.AuthorizeFinderJobPath(s.ctx, "read", s.source, relative); err != nil {
		return err
	}
	full := utils.JoinScopedIndexPath(s.scope, relative)
	real, err := s.index.GetRealPathForRemoval(s.scope, full)
	if err != nil {
		return state.ErrFinderPermission
	}
	if !state.AccessPermitted(s.index.Path, utils.IndexPathFromNormalized(full, true), s.user.Username) ||
		!state.AccessPermittedAtRealPath(s.index, s.user.Username, real, false) {
		return state.ErrFinderPermission
	}
	return nil
}

// openFinderArchiveChild pins an ordinary file or directory. A link swap after
// Lstat cannot turn an authorized entry into a read of a different inode.
func openFinderArchiveChild(root *os.Root, name string, info fs.FileInfo) (*os.File, error) {
	if !info.IsDir() && !info.Mode().IsRegular() {
		return nil, errFinderArchiveUnsafe
	}
	file, err := root.OpenFile(name, os.O_RDONLY|finderArchiveReadFlags, 0)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		_ = file.Close()
		return nil, errFinderArchiveUnsafe
	}
	return file, nil
}

func openFinderArchiveDir(root *os.Root, name string, info fs.FileInfo) (*os.Root, error) {
	if !info.IsDir() {
		return nil, errFinderArchiveUnsafe
	}
	child, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := child.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		_ = child.Close()
		return nil, errFinderArchiveUnsafe
	}
	return child, nil
}

func (s finderArchiveSource) withParent(relative string, visit func(*os.Root, string, fs.FileInfo) error) error {
	if err := s.authorize(relative); err != nil {
		return err
	}
	bound, err := s.index.GetRealPathForMutation(s.scope, s.scope)
	if err != nil {
		return state.ErrFinderPermission
	}
	root, err := os.OpenRoot(bound)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	elements := strings.Split(strings.TrimPrefix(relative, "/"), "/")
	for _, directory := range elements[:len(elements)-1] {
		info, err := root.Lstat(directory)
		if err != nil {
			return err
		}
		child, err := openFinderArchiveDir(root, directory, info)
		if err != nil {
			return err
		}
		_ = root.Close()
		root = child
	}
	name := elements[len(elements)-1]
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	return visit(root, name, info)
}

type finderArchiveCompression struct {
	source    finderArchiveSource
	zip       *zip.Writer
	tar       *tar.Writer
	remaining int64
	seen      map[string]bool
}

func (c *finderArchiveCompression) add(root *os.Root, name, relative, archivePath string, info fs.FileInfo) error {
	if err := c.source.authorize(relative); err != nil {
		return err
	}
	clean, err := finderArchiveRelativePath(archivePath)
	if err != nil {
		return err
	}
	if archivePath != clean || c.seen[archivePath] || !info.IsDir() && !info.Mode().IsRegular() {
		return errFinderArchiveUnsafe
	}
	if len(c.seen) == finderArchiveEntryLimit {
		return errFinderArchiveLimit
	}
	c.seen[archivePath] = true
	if info.IsDir() {
		child, err := openFinderArchiveDir(root, name, info)
		if err != nil {
			return err
		}
		defer child.Close()
		if _, err := c.header(archivePath+"/", info); err != nil {
			return err
		}
		return c.addDirectory(child, relative, archivePath)
	}
	file, err := openFinderArchiveChild(root, name, info)
	if err != nil {
		return err
	}
	defer file.Close()
	if info.Size() < 0 || info.Size() > c.remaining {
		return errFinderArchiveLimit
	}
	w, err := c.header(archivePath, info)
	if err != nil {
		return err
	}
	input := &finderArchiveStream{ctx: c.source.ctx, reader: file, remaining: info.Size()}
	written, err := io.Copy(w, input)
	c.remaining -= written
	if err == nil && written != info.Size() {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (c *finderArchiveCompression) addDirectory(root *os.Root, relative, archivePath string) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	for {
		entries, err := dir.ReadDir(128)
		for _, entry := range entries {
			name := entry.Name()
			info, err := root.Lstat(name)
			if err != nil {
				return err
			}
			if err := c.add(root, name, path.Join(relative, name), path.Join(archivePath, name), info); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (c *finderArchiveCompression) header(name string, info fs.FileInfo) (io.Writer, error) {
	if c.tar != nil {
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return nil, err
		}
		header.Name = name
		return c.tar, c.tar.WriteHeader(header)
	}
	header, err := zip.FileInfoHeader(info)
	if err != nil {
		return nil, err
	}
	header.Name = name
	if info.Mode().IsRegular() {
		header.Method = zip.Deflate
	}
	return c.zip.CreateHeader(header)
}

func writeFinderMCPArchive(source finderArchiveSource, output io.Writer, format string, paths []string, limit int64) error {
	c := finderArchiveCompression{source: source, remaining: limit, seen: make(map[string]bool)}
	var gz *gzip.Writer
	if format == "tar.gz" {
		gz = gzip.NewWriter(output)
		c.tar = tar.NewWriter(gz)
	} else {
		c.zip = zip.NewWriter(output)
	}
	for _, relative := range paths {
		if err := source.withParent(relative, func(root *os.Root, name string, info fs.FileInfo) error {
			return c.add(root, name, relative, name, info)
		}); err != nil {
			return err
		}
	}
	if c.tar != nil {
		return errors.Join(c.tar.Close(), gz.Close())
	}
	return c.zip.Close()
}

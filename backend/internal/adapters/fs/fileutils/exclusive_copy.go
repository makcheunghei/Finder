package fileutils

import (
	"bytes"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

var ErrCopyAttributes = errors.New("無法保存延伸屬性")

// CopyExclusive publishes a completed copy atomically. Other writers never
// observe a partial destination or lose a file created during this copy.
func CopyExclusive(source, destination string) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if info.IsDir() {
		root, pathErr := filepath.EvalSymlinks(source)
		if pathErr != nil {
			return pathErr
		}
		parent, pathErr := filepath.EvalSymlinks(filepath.Dir(destination))
		if pathErr != nil {
			return pathErr
		}
		relative, pathErr := filepath.Rel(root, parent)
		if pathErr != nil {
			return pathErr
		}
		if relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return errors.New("cannot copy a folder into itself")
		}
	}
	if _, statErr := os.Lstat(destination); statErr == nil {
		return fs.ErrExist
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return statErr
	}
	staging, err := os.MkdirTemp(filepath.Dir(destination), ".finder-copy-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	payload := filepath.Join(staging, "item")
	if err = CopyFile(source, payload); err != nil {
		return err
	}
	if err = treeCopyAttributes(source, payload, false); err != nil {
		return err
	}
	return RenameExclusive(payload, destination)
}

func MoveExclusive(source, destination string) error {
	err := RenameExclusive(source, destination)
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	before, err := sourceTree(source)
	if err != nil {
		return err
	}
	if err = CopyExclusive(source, destination); err != nil {
		return err
	}
	after, err := sourceTree(source)
	if err != nil {
		return err
	}
	if len(before) != len(after) {
		return errSourceChanged
	}
	for name, first := range before {
		last := after[name]
		if last == nil || !os.SameFile(first, last) || !first.ModTime().Equal(last.ModTime()) ||
			first.Size() != last.Size() || first.Mode() != last.Mode() {
			return errSourceChanged
		}
	}
	if err = treeCopyAttributes(source, destination, true); err != nil {
		return err
	}
	return os.RemoveAll(source)
}

// Cross-device moves use this same exclusive staging path before removing their source.
func treeCopyAttributes(source, destination string, verify bool) error {
	from, err := os.OpenRoot(filepath.Dir(source))
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := os.OpenRoot(filepath.Dir(destination))
	if err != nil {
		return err
	}
	defer to.Close()
	return filepath.WalkDir(source, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, p)
		if err != nil {
			return err
		}
		src, dst := filepath.Join(filepath.Base(source), rel), filepath.Join(filepath.Base(destination), rel)
		attrs, err := ReadCopyAttributes(from, src)
		if err != nil {
			return err
		}
		got, err := ReadCopyAttributes(to, dst)
		if err != nil {
			return err
		}
		if maps.EqualFunc(attrs, got, bytes.Equal) {
			return nil
		}
		if verify {
			return errSourceChanged
		}
		fi, err := to.Lstat(dst)
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink == 0 && fi.Mode().Perm()&0200 == 0 {
			if err = to.Chmod(dst, fi.Mode().Perm()|0200); err != nil {
				return err
			}
			return errors.Join(WriteCopyAttributes(to, dst, attrs), to.Chmod(dst, fi.Mode().Perm()))
		}
		return WriteCopyAttributes(to, dst, attrs)
	})
}

var errSourceChanged = errors.New("source changed during copy, both entries retained")

func sourceTree(root string) (map[string]fs.FileInfo, error) {
	entries := make(map[string]fs.FileInfo)
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		entries[name] = info
		return nil
	})
	return entries, err
}

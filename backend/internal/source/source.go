//go:build linux || darwin

// Package source opens and validates a configured filesystem source.
package source

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"finder.local/backend/internal/fscheck"
)

// Source is a files directory with optional private sibling directories.
// Root grants filesystem access to the files tree. Callers must enforce
// ReadOnly and path authorization before using it.
type Source struct {
	Name      string
	FilesPath string
	TrashPath string
	StagePath string
	ParkPath  string
	ReadOnly  bool
	Root      *os.Root

	device uint64
}

// Open pins the files directory and verifies the private roots for a writable
// source. A read-only source does not open or modify any private directory.
func Open(name, files, trash string, readOnly bool) (_ *Source, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("open source %q: %w", name, err)
		}
	}()
	if name == "" || files == "" {
		return nil, fmt.Errorf("name and files path are required: %w", fs.ErrInvalid)
	}
	files, err = filepath.Abs(files)
	if err != nil {
		return nil, err
	}
	parentPath := filepath.Dir(files)
	if parentPath == files {
		return nil, fmt.Errorf("files must have a parent directory: %w", fs.ErrInvalid)
	}
	s := &Source{Name: name, FilesPath: files, ReadOnly: readOnly}
	if trash != "" {
		s.TrashPath, err = filepath.Abs(trash)
		if err != nil {
			return nil, err
		}
	}
	if !readOnly {
		s.StagePath = filepath.Join(parentPath, "stage")
		s.ParkPath = filepath.Join(parentPath, "park")
		if s.TrashPath == "" || filepath.Dir(s.TrashPath) != parentPath {
			return nil, fmt.Errorf("trash must be a sibling of files: %w", fs.ErrInvalid)
		}
		if files == s.TrashPath || files == s.StagePath || files == s.ParkPath ||
			s.TrashPath == s.StagePath || s.TrashPath == s.ParkPath {
			return nil, fmt.Errorf("files, trash, stage and park must be distinct: %w", fs.ErrInvalid)
		}
	}

	parent, err := os.OpenRoot(parentPath)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	filesName := filepath.Base(files)
	info, err := parent.Lstat(filesName)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("files %q must be a directory entry: %w", files, unix.ENOTDIR)
	}
	s.Root, err = parent.OpenRoot(filesName)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			s.Root.Close()
		}
	}()
	filesDir, err := s.Root.Open(".")
	if err != nil {
		return nil, err
	}
	defer filesDir.Close()
	openedInfo, err := filesDir.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, openedInfo) {
		return nil, fmt.Errorf("files %q changed during open: %w", files, unix.ESTALE)
	}
	filesFD := int(filesDir.Fd())
	var filesStat unix.Stat_t
	if err := unix.Fstat(filesFD, &filesStat); err != nil {
		return nil, fmt.Errorf("stat files %q: %w", files, err)
	}
	s.device = uint64(filesStat.Dev)
	if !readOnly {
		paths := []string{s.TrashPath, s.StagePath, s.ParkPath}
		if err := verifyPrivateRoots(parent, filesFD, files, filesStat, paths); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// RequireReadOnlyMount checks the mount pinned by the source handle.
func (s *Source) RequireReadOnlyMount() error {
	dir, err := s.Root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return fscheck.RequireReadOnly(dir)
}

// Close releases the rooted files handle.
func (s *Source) Close() error {
	return s.Root.Close()
}

// Capacity returns filesystem capacity and allocated space in bytes.
func (s *Source) Capacity() (total, used uint64, err error) {
	dir, err := s.Root.Open(".")
	if err != nil {
		return 0, 0, err
	}
	defer dir.Close()
	var stats unix.Statfs_t
	if err := unix.Fstatfs(int(dir.Fd()), &stats); err != nil {
		return 0, 0, fmt.Errorf("statfs source %q: %w", s.Name, err)
	}
	blockSize := capacityBlockSize(&stats)
	if blockSize == 0 || stats.Bfree > stats.Blocks || stats.Blocks > math.MaxUint64/blockSize {
		return 0, 0, fmt.Errorf("invalid statfs capacity for source %q: %w", s.Name, unix.EOVERFLOW)
	}
	return stats.Blocks * blockSize, (stats.Blocks - stats.Bfree) * blockSize, nil
}

// Check validates an existing, clean relative path (or "." for the root).
// Symlinks and filesystem device changes are rejected at every component.
// It does not detect same-device bind mounts or authorize a later operation.
// Callers must enforce the required boundaries during the operation itself.
func (s *Source) Check(relative string) error {
	pathError := func(err error) error {
		return &fs.PathError{Op: "check", Path: relative, Err: err}
	}
	if !filepath.IsLocal(relative) || filepath.Clean(relative) != relative || strings.ContainsRune(relative, 0) {
		return pathError(fs.ErrInvalid)
	}
	root, err := s.Root.Open(".")
	if err != nil {
		return pathError(err)
	}
	defer root.Close()
	if relative == "." {
		return nil
	}
	rootFD := int(root.Fd())
	parentFD := rootFD
	defer func() {
		if parentFD != rootFD {
			unix.Close(parentFD)
		}
	}()
	remaining := relative
	for {
		part, tail, more := strings.Cut(remaining, "/")
		var stat unix.Stat_t
		if more {
			fd, err := unix.Openat(parentFD, part, directorySearchFlags, 0)
			if err != nil {
				return pathError(err)
			}
			if parentFD != rootFD {
				unix.Close(parentFD)
			}
			parentFD = fd
			if err := unix.Fstat(parentFD, &stat); err != nil {
				return pathError(err)
			}
		} else {
			if err := unix.Fstatat(parentFD, part, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return pathError(err)
			}
			if stat.Mode&unix.S_IFMT == unix.S_IFLNK {
				return pathError(unix.ELOOP)
			}
		}
		if uint64(stat.Dev) != s.device {
			return pathError(unix.EXDEV)
		}
		if !more {
			return nil
		}
		remaining = tail
	}
}

func verifyPrivateRoots(parent *os.Root, filesFD int, filesPath string, filesStat unix.Stat_t, paths []string) error {
	parentDir, err := parent.Open(".")
	if err != nil {
		return err
	}
	defer parentDir.Close()
	parentFD := int(parentDir.Fd())
	var parentStat unix.Stat_t
	if err := unix.Fstat(parentFD, &parentStat); err != nil {
		return err
	}
	if sameDirectory(parentStat, filesStat) {
		return fmt.Errorf("files aliases its parent: %w", fs.ErrInvalid)
	}
	seen := []unix.Stat_t{parentStat, filesStat}
	for _, path := range paths {
		base := filepath.Base(path)
		if err := unix.Mkdirat(parentFD, base, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("create private directory %q: %w", path, err)
		}
		fd, err := unix.Openat(parentFD, base, directorySearchFlags, 0)
		if err != nil {
			return fmt.Errorf("open private directory %q: %w", path, err)
		}
		defer unix.Close(fd)
		var stat unix.Stat_t
		if err := unix.Fstat(fd, &stat); err != nil {
			return fmt.Errorf("stat private directory %q: %w", path, err)
		}
		for _, other := range seen {
			if sameDirectory(stat, other) {
				return fmt.Errorf("private directory %q aliases another root: %w", path, fs.ErrInvalid)
			}
		}
		seen = append(seen, stat)
		if stat.Mode&0o7777 != 0o700 || stat.Uid != uint32(os.Geteuid()) {
			return fmt.Errorf("private directory %q must have mode 0700 and be owned by uid %d: %w", path, os.Geteuid(), fs.ErrPermission)
		}
		if err := probeRename(filesFD, filesPath, fd, path); err != nil {
			return err
		}
	}
	return nil
}

func sameDirectory(a, b unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino
}

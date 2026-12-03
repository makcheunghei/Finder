//go:build darwin || linux

package web

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func finderMCPFileOpenDirectory(path string) (*os.File, error) {
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	rel := strings.TrimPrefix(filepath.Clean(path), "/")
	if rel != "" {
		for component := range strings.SplitSeq(rel, "/") {
			next, openErr := unix.Openat(fd, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			_ = unix.Close(fd)
			if openErr != nil {
				return nil, openErr
			}
			fd = next
		}
	}
	return os.NewFile(uintptr(fd), path), nil
}

func finderMCPFileOpenRegular(parent *os.File, name string) (*os.File, error) {
	var before unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), name, &before, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, err
	}
	if before.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, errMCPFileUnsupported
	}
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil {
		file.Close()
		return nil, err
	}
	if after.Mode&unix.S_IFMT != unix.S_IFREG || before.Dev != after.Dev || before.Ino != after.Ino {
		file.Close()
		return nil, errMCPFileChanged
	}
	return file, nil
}

func finderMCPFileCreateStage(parent *os.File, name string) (*os.File, error) {
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_RDWR|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func finderMCPFileRemoveStage(parent *os.File, name string) {
	_ = unix.Unlinkat(int(parent.Fd()), name, 0)
}

func finderMCPFileRequireAbsent(parent *os.File, name string) error {
	var info unix.Stat_t
	err := unix.Fstatat(int(parent.Fd()), name, &info, unix.AT_SYMLINK_NOFOLLOW)
	if err == unix.ENOENT {
		return nil
	}
	if err == nil {
		return fs.ErrExist
	}
	return err
}

func finderMCPFileReplace(source *os.File, staged string, target *os.File, dest string) error {
	return unix.Renameat(int(source.Fd()), staged, int(target.Fd()), dest)
}

func finderMCPFilePreserveMetadata(old, staged *os.File, oldInfo fs.FileInfo) error {
	owner := oldInfo.Sys().(*syscall.Stat_t)
	stagedInfo, err := staged.Stat()
	if err != nil {
		return err
	}
	current := stagedInfo.Sys().(*syscall.Stat_t)
	if owner.Uid != current.Uid || owner.Gid != current.Gid {
		if err := staged.Chown(int(owner.Uid), int(owner.Gid)); err != nil {
			return err
		}
	}
	if err := staged.Chmod(oldInfo.Mode()); err != nil {
		return err
	}
	if err := finderMCPFileCopyXattrs(int(old.Fd()), int(staged.Fd())); err != nil {
		return err
	}
	stagedInfo, err = staged.Stat()
	if err != nil {
		return err
	}
	if stagedInfo.Mode() != oldInfo.Mode() {
		return errMCPFileUnsupported
	}
	return nil
}

func finderMCPFileCopyXattrs(oldFD, stagedFD int) error {
	names, err := finderMCPReadXattr(func(b []byte) (int, error) { return unix.Flistxattr(oldFD, b) })
	if errors.Is(err, unix.ENOTSUP) {
		return nil
	}
	if err != nil {
		return err
	}
	stagedNames, err := finderMCPReadXattr(func(b []byte) (int, error) { return unix.Flistxattr(stagedFD, b) })
	if err != nil {
		return err
	}
	existing := make(map[string]bool)
	remaining := finderMCPDefaultFileScanBytes
	for name := range strings.SplitSeq(string(names), "\x00") {
		if name == "" {
			continue
		}
		existing[name] = true
		value, err := finderMCPReadXattr(func(b []byte) (int, error) { return unix.Fgetxattr(oldFD, name, b) })
		if err != nil {
			return err
		}
		remaining -= len(value)
		if remaining < 0 {
			return errMCPFileLimit
		}
		if err := unix.Fsetxattr(stagedFD, name, value, 0); err != nil {
			return err
		}
	}
	for name := range strings.SplitSeq(string(stagedNames), "\x00") {
		if name != "" && !existing[name] {
			if err := unix.Fremovexattr(stagedFD, name); err != nil {
				return err
			}
		}
	}
	return nil
}

func finderMCPReadXattr(read func([]byte) (int, error)) ([]byte, error) {
	length, err := read(nil)
	if err != nil || length == 0 {
		return nil, err
	}
	if length < 0 || length > finderMCPDefaultFileScanBytes {
		return nil, errMCPFileLimit
	}
	value := make([]byte, length)
	n, err := read(value)
	if errors.Is(err, unix.ERANGE) || n > length {
		return nil, errMCPFileChanged
	}
	if err != nil {
		return nil, err
	}
	return value[:n], nil
}

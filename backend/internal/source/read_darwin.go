package source

import (
	"path"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func openReadAt(root int, name string, device uint64, content bool) (int, error) {
	requested := name
	parent := root
	defer func() {
		if parent != root {
			_ = unix.Close(parent)
		}
	}()
	for {
		part, rest, more := strings.Cut(name, "/")
		flags := directorySearchFlags
		var before unix.Stat_t
		if err := unix.Fstatat(parent, part, &before, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return -1, err
		}
		mode, err := readMode(before.Mode)
		if err != nil {
			return -1, err
		}
		if uint64(before.Dev) != device {
			return -1, unix.EXDEV
		}
		if more && !mode.IsDir() {
			return -1, unix.ENOTDIR
		}
		if !more {
			flags = unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK | unix.O_EVTONLY
			if content {
				flags &^= unix.O_EVTONLY
			}
			if mode.IsDir() {
				flags |= unix.O_DIRECTORY
			}
		}
		fd, err := unix.Openat(parent, part, flags, 0)
		if err != nil {
			return -1, err
		}
		var after unix.Stat_t
		err = unix.Fstat(fd, &after)
		if err == nil && uint64(after.Dev) != device {
			err = unix.EXDEV
		}
		if err == nil && (!sameDirectory(before, after) || before.Mode&unix.S_IFMT != after.Mode&unix.S_IFMT) {
			err = unix.ESTALE
		}
		if err == nil && part != "." {
			err = matchDarwinName(fd, part)
		}
		if err == nil && !more {
			err = matchReadPath(root, fd, requested)
		}
		if err != nil {
			_ = unix.Close(fd)
			return -1, err
		}
		if !more {
			return fd, nil
		}
		if parent != root {
			_ = unix.Close(parent)
		}
		parent, name = fd, rest
	}
}

func matchDarwinName(fd int, expected string) error {
	// APFS can resolve case and normalization aliases. Use the kernel's
	// spelling for the opened component before trusting pathname ACLs.
	actual, err := darwinReadPath(fd)
	if err != nil {
		return err
	}
	if path.Base(actual) != expected {
		return unix.EACCES
	}
	return nil
}

func matchReadPath(root, fd int, name string) error {
	if name == "." {
		return nil
	}
	rootPath, err := darwinReadPath(root)
	if err != nil {
		return err
	}
	actual, err := darwinReadPath(fd)
	if err != nil {
		return err
	}
	if actual != rootPath+"/"+name {
		return unix.EACCES
	}
	return nil
}

func darwinReadPath(fd int) (string, error) {
	var buffer [unix.PathMax]byte
	_, _, errno := unix.Syscall(unix.SYS_FCNTL, uintptr(fd), unix.F_GETPATH, uintptr(unsafe.Pointer(&buffer[0])))
	if errno != 0 {
		return "", errno
	}
	return unix.ByteSliceToString(buffer[:]), nil
}

func statReadFD(fd int, name string) (Metadata, uint64, error) {
	var stat unix.Stat_t
	var err error
	if name == "" {
		err = unix.Fstat(fd, &stat)
	} else {
		err = unix.Fstatat(fd, name, &stat, unix.AT_SYMLINK_NOFOLLOW)
	}
	if err != nil {
		return Metadata{}, 0, err
	}
	mode, err := readMode(stat.Mode)
	if err != nil {
		return Metadata{}, 0, err
	}
	id := Identity{Device: uint64(stat.Dev), Inode: stat.Ino, Generation: uint64(stat.Gen)}
	if stat.Btim.Sec != 0 || stat.Btim.Nsec != 0 {
		id.BirthTime = time.Unix(stat.Btim.Sec, stat.Btim.Nsec)
	}
	return Metadata{
		Identity: id, Mode: mode, Size: stat.Size,
		Modified: time.Unix(stat.Mtim.Sec, stat.Mtim.Nsec),
		Changed:  time.Unix(stat.Ctim.Sec, stat.Ctim.Nsec),
	}, 0, nil
}

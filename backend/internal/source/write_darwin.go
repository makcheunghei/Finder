package source

import (
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func writeStat(fd int, name string) (WriteInfo, uint64, uint32, error) {
	var stat unix.Stat_t
	var err error
	if name == "" {
		err = unix.Fstat(fd, &stat)
	} else {
		err = unix.Fstatat(fd, name, &stat, unix.AT_SYMLINK_NOFOLLOW)
	}
	if err != nil {
		return WriteInfo{}, 0, 0, err
	}
	mode, err := writeMode(stat.Mode)
	if err != nil {
		return WriteInfo{}, 0, 0, err
	}
	id := Identity{Device: uint64(stat.Dev), Inode: stat.Ino, Generation: uint64(stat.Gen)}
	if stat.Btim.Sec != 0 || stat.Btim.Nsec != 0 {
		id.BirthTime = time.Unix(stat.Btim.Sec, stat.Btim.Nsec)
	}
	return WriteInfo{Identity: id, Mode: mode, Size: stat.Size, Links: uint64(stat.Nlink),
		Modified: time.Unix(stat.Mtim.Sec, stat.Mtim.Nsec),
		Changed:  time.Unix(stat.Ctim.Sec, stat.Ctim.Nsec),
	}, 0, stat.Uid, nil
}

func openWriteSymlink(dir *WriteDir, name string) (*os.File, error) {
	before, err := dir.Stat(name)
	if err != nil {
		return nil, err
	}
	// O_SYMLINK opens the link itself. With O_NOFOLLOW Darwin instead
	// rejects the link with ELOOP.
	fd, err := unix.Openat(dir.fd(), name, unix.O_RDONLY|unix.O_SYMLINK|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	info, err := WriteFileInfo(file)
	if err == nil && (!before.SameObject(info) || info.Mode&os.ModeSymlink == 0) {
		err = unix.ESTALE
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func readLinkUserAttributes(dir *WriteDir, name string) ([]UserAttribute, error) {
	file, err := openWriteSymlink(dir, name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return FileUserAttributes(file)
}

func writeLinkUserAttributes(dir *WriteDir, name string, attrs []UserAttribute) error {
	file, err := openWriteSymlink(dir, name)
	if err != nil {
		return err
	}
	defer file.Close()
	return SetFileUserAttributes(file, attrs)
}

func setWriteTime(fd int, mtime time.Time) error {
	// fsetattrlist addresses the pinned object and preserves nanoseconds.
	attrs := unix.Attrlist{Bitmapcount: 5, Commonattr: unix.ATTR_CMN_MODTIME | unix.ATTR_CMN_ACCTIME}
	t := unix.NsecToTimespec(mtime.UnixNano())
	times := []unix.Timespec{t, t}
	if mtime.Unix() == 0 && t.Nsec == 0 {
		// APFS can rewind birth time to an older mtime. At the Unix epoch
		// that produces the same all-zero birth fields as an unknown identity.
		// Set the existing creation time in the same operation.
		var stat unix.Stat_t
		if err := unix.Fstat(fd, &stat); err != nil {
			return err
		}
		if stat.Btim.Sec != 0 || stat.Btim.Nsec != 0 {
			attrs.Commonattr |= unix.ATTR_CMN_CRTIME
			times = []unix.Timespec{stat.Btim, t, t}
		}
	}
	_, _, errno := unix.Syscall6(unix.SYS_FSETATTRLIST, uintptr(fd), uintptr(unsafe.Pointer(&attrs)),
		uintptr(unsafe.Pointer(&times[0])), uintptr(len(times))*unsafe.Sizeof(times[0]), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

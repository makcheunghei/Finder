package source

import (
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

func openReadAt(root int, name string, device uint64, content bool) (int, error) {
	fd, err := unix.Openat2(root, name, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return -1, err
	}
	if err := validateReadFD(fd, device); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	if err := matchReadPath(root, fd, name); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	if !content {
		return fd, nil
	}
	// Reopen the verified inode, even if its public name was replaced after
	// the confined lookup. The O_PATH lookup itself cannot open a device or
	// block on a FIFO. This magic link is constructed only from our own FD.
	defer unix.Close(fd)
	return unix.Open(procFD(fd), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
}

func procFD(fd int) string {
	return "/proc/self/fd/" + strconv.Itoa(fd)
}

func validateReadFD(fd int, device uint64) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}
	if _, err := readMode(uint16(stat.Mode)); err != nil {
		return err
	}
	if stat.Dev != device {
		return unix.EXDEV
	}
	return nil
}

func matchReadPath(root, fd int, name string) error {
	if name == "." {
		return nil
	}
	// Case-folded mounts can resolve a differently spelled path. Compare the
	// resolved names before applying the caller's case-sensitive ACL result.
	rootName, err := os.Readlink(procFD(root))
	if err != nil {
		return err
	}
	fileName, err := os.Readlink(procFD(fd))
	if err != nil {
		return err
	}
	if fileName != rootName+"/"+name {
		return unix.EACCES
	}
	return nil
}

func statReadFD(fd int, name string) (Metadata, uint64, error) {
	var stat unix.Statx_t
	const flags = unix.AT_EMPTY_PATH | unix.AT_SYMLINK_NOFOLLOW | unix.AT_NO_AUTOMOUNT
	const needed = unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_INO | unix.STATX_SIZE | unix.STATX_MTIME | unix.STATX_CTIME | unix.STATX_MNT_ID
	if err := unix.Statx(fd, name, flags, needed|unix.STATX_BTIME, &stat); err != nil {
		return Metadata{}, 0, err
	}
	if stat.Mask&needed != needed {
		return Metadata{}, 0, unix.ENOTSUP
	}
	mode, err := readMode(stat.Mode)
	if err != nil {
		return Metadata{}, 0, err
	}
	id := Identity{Device: unix.Mkdev(stat.Dev_major, stat.Dev_minor), Inode: stat.Ino}
	if stat.Mask&unix.STATX_BTIME != 0 {
		id.BirthTime = time.Unix(stat.Btime.Sec, int64(stat.Btime.Nsec))
	}
	return Metadata{
		Identity: id, Mode: mode, Size: int64(stat.Size),
		Modified: time.Unix(stat.Mtime.Sec, int64(stat.Mtime.Nsec)),
		Changed:  time.Unix(stat.Ctime.Sec, int64(stat.Ctime.Nsec)),
	}, stat.Mnt_id, nil
}

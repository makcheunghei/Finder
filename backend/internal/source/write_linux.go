package source

import (
	"time"

	"golang.org/x/sys/unix"
)

// A filesystem may omit unrequested metadata such as access time. Require
// only the fields used to identify the object, its mount and its revision.
const writeStatFields = unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_NLINK | unix.STATX_UID |
	unix.STATX_INO | unix.STATX_SIZE | unix.STATX_MTIME | unix.STATX_CTIME | unix.STATX_MNT_ID

func writeStat(fd int, name string) (WriteInfo, uint64, uint32, error) {
	var stat unix.Statx_t
	const flags = unix.AT_EMPTY_PATH | unix.AT_SYMLINK_NOFOLLOW | unix.AT_NO_AUTOMOUNT
	if err := unix.Statx(fd, name, flags, writeStatFields|unix.STATX_BTIME, &stat); err != nil {
		return WriteInfo{}, 0, 0, err
	}
	return writeStatResult(stat)
}

func writeStatResult(stat unix.Statx_t) (WriteInfo, uint64, uint32, error) {
	if stat.Mask&writeStatFields != writeStatFields {
		return WriteInfo{}, 0, 0, unix.ENOTSUP
	}
	mode, err := writeMode(stat.Mode)
	if err != nil {
		return WriteInfo{}, 0, 0, err
	}
	id := Identity{Device: unix.Mkdev(stat.Dev_major, stat.Dev_minor), Inode: stat.Ino}
	if stat.Mask&unix.STATX_BTIME != 0 {
		id.BirthTime = time.Unix(stat.Btime.Sec, int64(stat.Btime.Nsec))
	}
	return WriteInfo{Identity: id, Mode: mode, Size: int64(stat.Size), Links: uint64(stat.Nlink),
		Modified: time.Unix(stat.Mtime.Sec, int64(stat.Mtime.Nsec)),
		Changed:  time.Unix(stat.Ctime.Sec, int64(stat.Ctime.Nsec)),
	}, stat.Mnt_id, stat.Uid, nil
}

func readLinkUserAttributes(dir *WriteDir, name string) ([]UserAttribute, error) {
	link := procFD(dir.fd()) + "/" + name
	return readUserAttributes(func(buf []byte) (int, error) { return unix.Llistxattr(link, buf) },
		func(attr string, buf []byte) (int, error) { return unix.Lgetxattr(link, attr, buf) })
}

func writeLinkUserAttributes(dir *WriteDir, name string, attrs []UserAttribute) error {
	link := procFD(dir.fd()) + "/" + name
	for _, attr := range attrs {
		if err := unix.Lsetxattr(link, attr.Name, attr.Value, 0); err != nil {
			return err
		}
	}
	return nil
}

func setWriteTime(fd int, mtime time.Time) error {
	t := unix.NsecToTimespec(mtime.UnixNano())
	return unix.UtimesNanoAt(fd, "", []unix.Timespec{t, t}, unix.AT_EMPTY_PATH)
}

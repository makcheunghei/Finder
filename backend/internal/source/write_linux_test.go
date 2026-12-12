package source

import (
	"errors"
	"io/fs"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestWriteStatAllowsMissingAtime(t *testing.T) {
	// Observed on a production ZFS directory: every reported field except
	// STATX_ATIME is present, including optional STATX_BTIME.
	stat := unix.Statx_t{
		Mask: 0x1fdf, Mode: unix.S_IFDIR | 0o700, Uid: 1000, Mnt_id: 37,
		Ino: 153, Nlink: 2, Size: 4096, Dev_minor: 19,
		Btime: unix.StatxTimestamp{Sec: 100, Nsec: 1},
		Mtime: unix.StatxTimestamp{Sec: 200, Nsec: 2},
		Ctime: unix.StatxTimestamp{Sec: 300, Nsec: 3},
	}
	info, mount, uid, err := writeStatResult(stat)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode != fs.ModeDir|0o700 || mount != 37 || uid != 1000 ||
		info.Links != 2 || info.Size != 4096 || info.Identity.Inode != 153 ||
		info.Identity.Device != unix.Mkdev(0, 19) || !info.Identity.BirthTime.Equal(time.Unix(100, 1)) ||
		!info.Modified.Equal(time.Unix(200, 2)) || !info.Changed.Equal(time.Unix(300, 3)) {
		t.Fatalf("incorrect write metadata: %+v mount=%d uid=%d", info, mount, uid)
	}

	// Neither the inode incarnation nor the same-mount policy may be
	// fabricated when the filesystem omits the underlying metadata.
	for _, field := range []uint32{unix.STATX_TYPE, unix.STATX_MODE, unix.STATX_NLINK, unix.STATX_UID,
		unix.STATX_INO, unix.STATX_SIZE, unix.STATX_MTIME, unix.STATX_CTIME, unix.STATX_MNT_ID} {
		incomplete := stat
		incomplete.Mask &^= field
		if _, _, _, err := writeStatResult(incomplete); !errors.Is(err, unix.ENOTSUP) {
			t.Errorf("missing statx field %#x: %v, want ENOTSUP", field, err)
		}
	}
	stat.Mask &^= unix.STATX_BTIME
	info, _, _, err = writeStatResult(stat)
	if err != nil || info.Identity.Known() {
		t.Fatalf("optional birth time was fabricated or rejected: known=%t err=%v", info.Identity.Known(), err)
	}
}

package web

import (
	"io/fs"
	"syscall"
)

func finderMCPFileIdentity(info fs.FileInfo) (device, inode uint64, ctimeSec, ctimeNsec int64, supported bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Ctimespec.Sec == 0 && stat.Ctimespec.Nsec == 0 {
		return 0, 0, 0, 0, false
	}
	return uint64(stat.Dev), stat.Ino, stat.Ctimespec.Sec, stat.Ctimespec.Nsec, true
}

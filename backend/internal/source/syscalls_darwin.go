package source

import "golang.org/x/sys/unix"

const directorySearchFlags = unix.O_SEARCH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

func renameNoReplace(fromFD int, from string, toFD int, to string) error {
	return unix.RenameatxNp(fromFD, from, toFD, to, unix.RENAME_EXCL)
}

func capacityBlockSize(stats *unix.Statfs_t) uint64 {
	return uint64(stats.Bsize)
}

package fileutils

import "golang.org/x/sys/unix"

func RenameExclusive(oldPath, newPath string) error {
	return RenameExclusiveAt(unix.AT_FDCWD, oldPath, unix.AT_FDCWD, newPath)
}

func RenameExclusiveAt(from int, oldPath string, to int, newPath string) error {
	return unix.RenameatxNp(from, oldPath, to, newPath, unix.RENAME_EXCL)
}

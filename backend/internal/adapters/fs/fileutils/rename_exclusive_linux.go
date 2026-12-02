package fileutils

import "golang.org/x/sys/unix"

// RenameExclusive renames a directory entry atomically without replacing a destination.
func RenameExclusive(oldPath, newPath string) error {
	return RenameExclusiveAt(unix.AT_FDCWD, oldPath, unix.AT_FDCWD, newPath)
}

// RenameExclusiveAt publishes into the directory already checked by the caller.
func RenameExclusiveAt(from int, oldPath string, to int, newPath string) error {
	return unix.Renameat2(from, oldPath, to, newPath, unix.RENAME_NOREPLACE)
}

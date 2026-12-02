//go:build !linux && !darwin

package fileutils

import "errors"

func RenameExclusiveAt(from int, oldPath string, to int, newPath string) error {
	return errors.New("atomic exclusive rename unavailable on this platform")
}

func RenameExclusive(oldPath, newPath string) error {
	return errors.New("atomic exclusive rename unavailable on this platform")
}

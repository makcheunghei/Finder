package fscheck

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// RequireReadOnly checks the mount of an open handle without a write probe.
func RequireReadOnly(file *os.File) error {
	var stat unix.Statfs_t
	if err := unix.Fstatfs(int(file.Fd()), &stat); err != nil {
		return err
	}
	if stat.Flags&readOnlyFlag == 0 {
		return fmt.Errorf("%q must be on a read-only mount", file.Name())
	}
	return nil
}

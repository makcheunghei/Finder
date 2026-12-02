//go:build darwin || linux

package state

import (
	"fmt"
	"os"
	"syscall"
)

func finderIdentity(fi os.FileInfo) (string, string, error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return "", "", ErrFinderOffline
	}
	return fmt.Sprint(st.Dev), fmt.Sprint(st.Ino), nil
}

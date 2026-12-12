//go:build linux || darwin

package source

import (
	"crypto/rand"
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// An exclusive, randomly named empty directory makes each probe independent
// across processes. A published probe must return to private storage before
// removal: a name in files could have been replaced by an external writer.
func probeRename(filesFD int, filesPath string, privateFD int, privatePath string) (err error) {
	name := ".finder-rename-probe-" + rand.Text()
	if err := unix.Mkdirat(privateFD, name, 0o700); err != nil {
		return fmt.Errorf("create rename probe in %q: %w", privatePath, err)
	}
	probeFD, err := unix.Openat(privateFD, name, directorySearchFlags, 0)
	if err != nil {
		return fmt.Errorf("open rename probe in %q: %w", privatePath, err)
	}
	defer unix.Close(probeFD)
	var probeStat unix.Stat_t
	if err := unix.Fstat(probeFD, &probeStat); err != nil {
		return fmt.Errorf("stat rename probe in %q: %w", privatePath, err)
	}
	inPrivate := true
	defer func() {
		if !inPrivate {
			return
		}
		if cleanupErr := removePrivateProbe(privateFD, name, probeStat); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove rename probe %q in %q: %w", name, privatePath, cleanupErr))
		}
	}()
	if err := renameNoReplace(privateFD, name, filesFD, name); err != nil {
		return fmt.Errorf("no-replace rename probe from %q to %q: %w", privatePath, filesPath, err)
	}
	inPrivate = false
	if err := checkProbe(filesFD, name, probeStat); err != nil {
		return fmt.Errorf("verify published rename probe %q in %q: %w", name, filesPath, err)
	}
	if err := renameNoReplace(filesFD, name, privateFD, name); err != nil {
		return fmt.Errorf("return rename probe %q from %q to %q: %w", name, filesPath, privatePath, err)
	}
	inPrivate = true
	if err := checkProbe(privateFD, name, probeStat); err != nil {
		// A replacement could win the race between the public check and rename.
		// Put it back only if the public name is still vacant.
		inPrivate = false
		restoreErr := renameNoReplace(privateFD, name, filesFD, name)
		if restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore replacement in %q: %w", filesPath, restoreErr))
		}
		return fmt.Errorf("rename probe %q changed while returning to %q: %w", name, privatePath, err)
	}
	return nil
}

func checkProbe(dirFD int, name string, expected unix.Stat_t) error {
	var actual unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &actual, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if actual.Mode&unix.S_IFMT != unix.S_IFDIR || !sameDirectory(actual, expected) {
		return unix.ESTALE
	}
	return nil
}

func removePrivateProbe(dirFD int, name string, expected unix.Stat_t) error {
	if err := checkProbe(dirFD, name, expected); err != nil {
		return err
	}
	return unix.Unlinkat(dirFD, name, unix.AT_REMOVEDIR)
}

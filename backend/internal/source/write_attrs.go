//go:build linux || darwin

package source

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type UserAttribute struct {
	Name  string
	Value []byte
}

func FileUserAttributes(file *os.File) ([]UserAttribute, error) {
	fd := int(file.Fd())
	return readUserAttributes(func(buf []byte) (int, error) { return unix.Flistxattr(fd, buf) },
		func(name string, buf []byte) (int, error) { return unix.Fgetxattr(fd, name, buf) })
}

func SetFileUserAttributes(file *os.File, attrs []UserAttribute) error {
	fd := int(file.Fd())
	for _, attr := range attrs {
		if err := unix.Fsetxattr(fd, attr.Name, attr.Value, 0); err != nil {
			return err
		}
	}
	return nil
}

func (d *WriteDir) UserAttributes() ([]UserAttribute, error) { return FileUserAttributes(d.file) }
func (d *WriteDir) SetUserAttributes(attrs []UserAttribute) error {
	if !d.private || !d.writable {
		return fs.ErrPermission
	}
	return SetFileUserAttributes(d.file, attrs)
}

func (d *WriteDir) LinkUserAttributes(name string) ([]UserAttribute, error) {
	if !validWriteName(name) {
		return nil, fs.ErrInvalid
	}
	return readLinkUserAttributes(d, name)
}

func (d *WriteDir) SetLinkUserAttributes(name string, attrs []UserAttribute) error {
	if !d.private || !d.writable {
		return fs.ErrPermission
	}
	if !validWriteName(name) {
		return fs.ErrInvalid
	}
	if len(attrs) == 0 {
		return nil
	}
	return writeLinkUserAttributes(d, name, attrs)
}

func readUserAttributes(list func([]byte) (int, error), get func(string, []byte) (int, error)) ([]UserAttribute, error) {
	n, err := list(nil)
	if errors.Is(err, unix.ENOTSUP) {
		return nil, nil
	}
	if err != nil || n == 0 {
		return nil, err
	}
	names := make([]byte, n)
	n, err = list(names)
	if err != nil {
		return nil, err
	}
	var attrs []UserAttribute
	for _, raw := range bytes.Split(names[:n], []byte{0}) {
		name := string(raw)
		if !strings.HasPrefix(name, "user.") {
			continue
		}
		size, err := get(name, nil)
		if err != nil {
			return nil, err
		}
		value := make([]byte, max(size, 1))
		size, err = get(name, value)
		if err != nil {
			return nil, err
		}
		attrs = append(attrs, UserAttribute{Name: name, Value: value[:size]})
	}
	sort.Slice(attrs, func(i, j int) bool { return attrs[i].Name < attrs[j].Name })
	return attrs, nil
}

func SetFileWriteMetadata(file *os.File, mode fs.FileMode, mtime time.Time) error {
	if err := file.Chmod(mode); err != nil {
		return err
	}
	return setWriteTime(int(file.Fd()), mtime)
}

func (d *WriteDir) SetMetadata(mode fs.FileMode, mtime time.Time) error {
	if !d.private || !d.writable {
		return fs.ErrPermission
	}
	return SetFileWriteMetadata(d.file, mode, mtime)
}

func (d *WriteDir) SetLinkTime(name string, mtime time.Time) error {
	if !d.private || !d.writable {
		return fs.ErrPermission
	}
	if !validWriteName(name) {
		return fs.ErrInvalid
	}
	t := unix.NsecToTimespec(mtime.UnixNano())
	return unix.UtimesNanoAt(d.fd(), name, []unix.Timespec{t, t}, unix.AT_SYMLINK_NOFOLLOW)
}

func (d *WriteDir) CheckRemoval() error {
	if !d.private || !d.writable {
		return fs.ErrPermission
	}
	return unix.Faccessat(d.fd(), ".", unix.W_OK|unix.X_OK, unix.AT_EACCESS)
}

// Lock provides a process-scoped, kernel-released lock on a private journal
// directory. The caller owns the directory handle and releases by closing it.
func (d *WriteDir) Lock() error {
	if !d.private || !d.writable {
		return fs.ErrPermission
	}
	return unix.Flock(d.fd(), unix.LOCK_EX|unix.LOCK_NB)
}

package fileutils

import (
	"strings"

	"golang.org/x/sys/unix"
)

func copyableAttribute(name string) bool {
	return !strings.HasPrefix(name, "com.apple.system.") && name != "com.apple.macl" && name != "com.apple.rootless"
}
func (a *attributeFile) open() error {
	fd, err := unix.Openat(int(a.parent.Fd()), a.name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err == unix.ELOOP {
		fd, err = unix.Openat(int(a.parent.Fd()), a.name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_SYMLINK, 0)
	}
	a.fd = fd
	return err
}
func (a attributeFile) list(b []byte) (int, error)          { return unix.Flistxattr(a.fd, b) }
func (a attributeFile) get(n string, b []byte) (int, error) { return unix.Fgetxattr(a.fd, n, b) }
func (a attributeFile) set(n string, b []byte) error        { return unix.Fsetxattr(a.fd, n, b, 0) }
func (a attributeFile) remove(n string) error               { return unix.Fremovexattr(a.fd, n) }

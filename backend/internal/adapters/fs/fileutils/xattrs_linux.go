package fileutils

import (
	"fmt"
	"strings"

	"golang.org/x/sys/unix"
)

// Linux stores user data (including Samba streams) in user.*. Security labels,
// capabilities and ACLs belong to the destination's security policy.
func copyableAttribute(name string) bool { return strings.HasPrefix(name, "user.") }
func (a *attributeFile) open() error     { return nil }
func (a attributeFile) path() string {
	return fmt.Sprintf("/proc/self/fd/%d/%s", a.parent.Fd(), a.name)
}
func (a attributeFile) list(b []byte) (int, error)          { return unix.Llistxattr(a.path(), b) }
func (a attributeFile) get(n string, b []byte) (int, error) { return unix.Lgetxattr(a.path(), n, b) }
func (a attributeFile) set(n string, b []byte) error        { return unix.Lsetxattr(a.path(), n, b, 0) }
func (a attributeFile) remove(n string) error               { return unix.Lremovexattr(a.path(), n) }

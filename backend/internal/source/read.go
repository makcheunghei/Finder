//go:build linux || darwin

package source

import (
	"io/fs"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Identity describes an inode incarnation. Compare identities only within a
// configured source; mount/device numbers can change between runs.
type Identity struct {
	Device     uint64
	Inode      uint64
	BirthTime  time.Time
	Generation uint64
}

func (id Identity) Known() bool {
	return id.Inode != 0 && (!id.BirthTime.IsZero() || id.Generation != 0)
}

func (id Identity) Same(other Identity) bool {
	return id.Known() && other.Known() && id.Inode == other.Inode &&
		id.BirthTime.Equal(other.BirthTime) && id.Generation == other.Generation
}

type Metadata struct {
	Identity Identity
	Mode     fs.FileMode
	Size     int64
	Modified time.Time
	Changed  time.Time
}

// OpenRead opens a regular file or directory under the source. Callers use the
// returned handle for all further reads and close it when finished.
func (s *Source) OpenRead(relative string) (*os.File, error) {
	return s.openRead(relative, true)
}

// StatRead reads metadata through a confined handle without opening content.
func (s *Source) StatRead(relative string) (Metadata, error) {
	f, err := s.openRead(relative, false)
	if err != nil {
		return Metadata{}, err
	}
	defer f.Close()
	return ReadMetadata(f)
}

func (s *Source) openRead(relative string, content bool) (*os.File, error) {
	if !fs.ValidPath(relative) || strings.ContainsAny(relative, "\\\x00") {
		return nil, &fs.PathError{Op: "open read", Path: relative, Err: fs.ErrInvalid}
	}
	root, err := s.Root.Open(".")
	if err != nil {
		return nil, err
	}
	defer root.Close()
	fd, err := openReadAt(int(root.Fd()), relative, s.device, content)
	if err != nil {
		return nil, &fs.PathError{Op: "open read", Path: relative, Err: err}
	}
	return os.NewFile(uintptr(fd), relative), nil
}

// ReadMetadata reads metadata for the inode pinned by file.
func ReadMetadata(file *os.File) (Metadata, error) {
	info, _, err := statReadFD(int(file.Fd()), "")
	return info, err
}

// Directory enumerates and inspects children of an already opened directory.
// The caller owns the underlying file and keeps it open while using Directory.
type Directory struct {
	file   *os.File
	device uint64
	mount  uint64
}

func OpenDirectory(file *os.File) (*Directory, error) {
	info, mount, err := statReadFD(int(file.Fd()), "")
	if err != nil {
		return nil, err
	}
	if !info.Mode.IsDir() {
		return nil, unix.ENOTDIR
	}
	return &Directory{file: file, device: info.Identity.Device, mount: mount}, nil
}

func (d *Directory) ReadDir(n int) ([]os.DirEntry, error) {
	return d.file.ReadDir(n)
}

// Stat looks up the exact basename obtained from ReadDir. The kernel resolves
// only the final name, without following symlinks or triggering automounts.
func (d *Directory) Stat(name string) (Metadata, error) {
	if name == "." || !fs.ValidPath(name) || strings.ContainsAny(name, "/\\\x00") {
		return Metadata{}, fs.ErrInvalid
	}
	info, mount, err := statReadFD(int(d.file.Fd()), name)
	if err != nil {
		return Metadata{}, err
	}
	if info.Identity.Device != d.device || mount != d.mount {
		return Metadata{}, unix.EXDEV
	}
	return info, nil
}

func readMode(mode uint16) (fs.FileMode, error) {
	result := fs.FileMode(mode & 0o777)
	switch mode & unix.S_IFMT {
	case unix.S_IFREG:
		return result, nil
	case unix.S_IFDIR:
		return result | fs.ModeDir, nil
	case unix.S_IFLNK:
		return 0, unix.ELOOP
	default:
		return 0, unix.EACCES
	}
}

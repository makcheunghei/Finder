//go:build linux || darwin

package source

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type WriteArea uint8

const (
	FilesArea WriteArea = iota
	StageArea
	ParkArea
	TrashArea
)

type WriteInfo struct {
	Identity          Identity
	Mode              fs.FileMode
	Size              int64
	Modified, Changed time.Time
	Links             uint64
}

// SameObject is for observations in the same running mount. A persistent
// receipt should additionally compare its recorded incarnation or revision.
func (i WriteInfo) SameObject(other WriteInfo) bool {
	return i.Identity.Inode != 0 && i.Identity.Inode == other.Identity.Inode &&
		i.Identity.Device == other.Identity.Device && i.Mode.Type() == other.Mode.Type() &&
		(!i.Identity.Known() && !other.Identity.Known() || i.Identity.Same(other.Identity))
}

func (i WriteInfo) SameRevision(other WriteInfo) bool {
	return i.SameObject(other) && i.Mode == other.Mode && i.Size == other.Size && i.Links == other.Links &&
		i.Modified.Equal(other.Modified) && i.Changed.Equal(other.Changed)
}

// WriteDir pins an exact directory. Mutating methods operate on a single
// validated name, and Remove is available only in configured private storage.
type WriteDir struct {
	file     *os.File
	device   uint64
	mount    uint64
	private  bool
	writable bool
}

func (s *Source) OpenWriteDir(area WriteArea, relative string) (*WriteDir, error) {
	if !fs.ValidPath(relative) || strings.ContainsAny(relative, "\\\x00") {
		return nil, fs.ErrInvalid
	}
	if area == FilesArea {
		file, err := s.OpenRead(relative)
		if err != nil {
			return nil, err
		}
		return newWriteDir(file, false, !s.ReadOnly)
	}
	if s.ReadOnly {
		return nil, fs.ErrPermission
	}
	var privatePath string
	switch area {
	case StageArea:
		privatePath = s.StagePath
	case ParkArea:
		privatePath = s.ParkPath
	case TrashArea:
		privatePath = s.TrashPath
	default:
		return nil, fs.ErrInvalid
	}
	if privatePath == "" {
		return nil, fs.ErrInvalid
	}
	parent, err := os.Open(filepath.Dir(privatePath))
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	files, err := s.Root.Open(".")
	if err != nil {
		return nil, err
	}
	defer files.Close()
	rootInfo, rootMount, _, err := writeStat(int(files.Fd()), "")
	if err != nil {
		return nil, err
	}
	sibling, siblingMount, _, err := writeStat(int(parent.Fd()), filepath.Base(s.FilesPath))
	if err != nil {
		return nil, err
	}
	if !rootInfo.SameObject(sibling) || rootMount != siblingMount {
		return nil, unix.ESTALE
	}
	base := filepath.Base(privatePath)
	fd, err := unix.Openat(int(parent.Fd()), base, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	private := os.NewFile(uintptr(fd), base)
	defer private.Close()
	info, mount, uid, err := writeStat(fd, "")
	if err != nil {
		return nil, err
	}
	if info.Identity.Device != rootInfo.Identity.Device || mount != rootMount {
		return nil, unix.EXDEV
	}
	if info.SameObject(rootInfo) || info.Mode != fs.ModeDir|0700 || uid != uint32(os.Geteuid()) {
		return nil, fs.ErrPermission
	}
	childFD, err := openReadAt(fd, relative, s.device, true)
	if err != nil {
		return nil, err
	}
	return newWriteDir(os.NewFile(uintptr(childFD), relative), true, true)
}

func newWriteDir(file *os.File, private, writable bool) (*WriteDir, error) {
	info, mount, _, err := writeStat(int(file.Fd()), "")
	if err == nil && !info.Mode.IsDir() {
		err = unix.ENOTDIR
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return &WriteDir{file: file, device: info.Identity.Device, mount: mount, private: private, writable: writable}, nil
}

func (d *WriteDir) fd() int      { return int(d.file.Fd()) }
func (d *WriteDir) Close() error { return d.file.Close() }
func (d *WriteDir) Sync() error  { return d.file.Sync() }

func validWriteName(name string) bool {
	return name != "." && fs.ValidPath(name) && !strings.ContainsAny(name, "/\\\x00")
}

func WriteFileInfo(file *os.File) (WriteInfo, error) {
	info, _, _, err := writeStat(int(file.Fd()), "")
	return info, err
}

func (d *WriteDir) Self() (WriteInfo, error) { return WriteFileInfo(d.file) }

func (d *WriteDir) SameMount(other *WriteDir) bool {
	return d.device == other.device && d.mount == other.mount
}

func (d *WriteDir) Stat(name string) (WriteInfo, error) {
	if !validWriteName(name) {
		return WriteInfo{}, fs.ErrInvalid
	}
	info, mount, _, err := writeStat(d.fd(), name)
	if err != nil {
		return WriteInfo{}, err
	}
	if info.Identity.Device != d.device || mount != d.mount {
		return WriteInfo{}, unix.EXDEV
	}
	return info, nil
}

func (d *WriteDir) open(name string, directory bool) (*os.File, error) {
	before, err := d.Stat(name)
	if err != nil {
		return nil, err
	}
	if directory && !before.Mode.IsDir() || !directory && !before.Mode.IsRegular() {
		return nil, fs.ErrInvalid
	}
	fd, err := openReadAt(d.fd(), name, d.device, true)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	info, err := WriteFileInfo(file)
	if err == nil && !before.SameObject(info) {
		err = unix.ESTALE
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func (d *WriteDir) Open(name string) (*os.File, error) { return d.open(name, false) }

func (d *WriteDir) OpenDir(name string) (*WriteDir, error) {
	file, err := d.open(name, true)
	if err != nil {
		return nil, err
	}
	return newWriteDir(file, d.private, d.writable)
}

func (d *WriteDir) ReadNames() ([]string, error) {
	fd, err := unix.Openat(d.fd(), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), ".")
	defer file.Close()
	names, err := file.Readdirnames(-1)
	sort.Strings(names)
	return names, err
}

func (d *WriteDir) Create(name string, mode fs.FileMode) (*os.File, error) {
	if !d.writable {
		return nil, fs.ErrPermission
	}
	if !validWriteName(name) {
		return nil, fs.ErrInvalid
	}
	fd, err := unix.Openat(d.fd(), name, unix.O_CREAT|unix.O_EXCL|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(mode.Perm()))
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func (d *WriteDir) OpenStaged(name string) (*os.File, error) {
	if !d.writable || !d.private {
		return nil, fs.ErrPermission
	}
	before, err := d.Stat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode.IsRegular() {
		return nil, fs.ErrInvalid
	}
	fd, err := unix.Openat(d.fd(), name, unix.O_RDWR|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	after, err := WriteFileInfo(file)
	if err == nil && !before.SameObject(after) {
		err = unix.ESTALE
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func (d *WriteDir) Mkdir(name string, mode fs.FileMode) error {
	if !d.writable {
		return fs.ErrPermission
	}
	if !validWriteName(name) {
		return fs.ErrInvalid
	}
	return unix.Mkdirat(d.fd(), name, uint32(mode.Perm()))
}

func (d *WriteDir) Readlink(name string) (string, error) {
	if !validWriteName(name) {
		return "", fs.ErrInvalid
	}
	for size := 1024; size <= 65536; size *= 2 {
		buf := make([]byte, size)
		n, err := unix.Readlinkat(d.fd(), name, buf)
		if err != nil {
			return "", err
		}
		if n < size {
			return string(buf[:n]), nil
		}
	}
	return "", unix.ENAMETOOLONG
}

func (d *WriteDir) Symlink(target, name string) error {
	if !d.writable {
		return fs.ErrPermission
	}
	if !validWriteName(name) {
		return fs.ErrInvalid
	}
	return unix.Symlinkat(target, d.fd(), name)
}

func (d *WriteDir) RenameNoReplace(name string, dst *WriteDir, newName string) error {
	if !d.writable || !dst.writable {
		return fs.ErrPermission
	}
	if !validWriteName(name) || !validWriteName(newName) {
		return fs.ErrInvalid
	}
	if !d.SameMount(dst) {
		return unix.EXDEV
	}
	return renameNoReplace(d.fd(), name, dst.fd(), newName)
}

func (d *WriteDir) Remove(name string, expected WriteInfo) error {
	if !d.writable || !d.private {
		return fs.ErrPermission
	}
	actual, err := d.Stat(name)
	if err != nil {
		return err
	}
	if !actual.SameObject(expected) {
		return unix.ESTALE
	}
	flags := 0
	if actual.Mode.IsDir() {
		flags = unix.AT_REMOVEDIR
	}
	return unix.Unlinkat(d.fd(), name, flags)
}

func writeMode(raw uint16) (fs.FileMode, error) {
	var mode fs.FileMode
	var err error
	if raw&unix.S_IFMT == unix.S_IFLNK {
		mode = fs.ModeSymlink | fs.FileMode(raw&0777)
	} else {
		mode, err = readMode(raw)
	}
	if raw&unix.S_ISUID != 0 {
		mode |= fs.ModeSetuid
	}
	if raw&unix.S_ISGID != 0 {
		mode |= fs.ModeSetgid
	}
	if raw&unix.S_ISVTX != 0 {
		mode |= fs.ModeSticky
	}
	return mode, err
}

package source

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// The fixture has an externally mounted files/nested. Use kind "bind" for a
// separate mount of the same device, or "tmpfs" for a different device.
func TestLinuxReadMountBoundary(t *testing.T) {
	root := os.Getenv("FINDER_SOURCE_READ_MOUNT_ROOT")
	kind := os.Getenv("FINDER_SOURCE_READ_MOUNT_KIND")
	if root == "" && kind == "" {
		t.Skip("set FINDER_SOURCE_READ_MOUNT_ROOT and FINDER_SOURCE_READ_MOUNT_KIND for the real mount test")
	}
	if !filepath.IsAbs(root) || (kind != "bind" && kind != "tmpfs") {
		t.Fatalf("invalid read mount fixture %q (%s)", root, kind)
	}
	files := filepath.Join(root, "files")
	var parent, child unix.Stat_t
	if err := unix.Stat(files, &parent); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(filepath.Join(files, "nested"), &child); err != nil {
		t.Fatal(err)
	}
	if sameDevice := parent.Dev == child.Dev; sameDevice != (kind == "bind") {
		t.Fatalf("unexpected device IDs for %s: files=%d nested=%d", kind, parent.Dev, child.Dev)
	}
	s, err := Open("Fixture", files, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	file, err := s.OpenRead(".")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	openDir, err := OpenDirectory(file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openDir.Stat("nested"); !errors.Is(err, unix.EXDEV) {
		t.Errorf("listing stat traversed nested mount: %v", err)
	}
	for _, name := range []string{"nested", "nested/any-child"} {
		if _, err := s.StatRead(name); !errors.Is(err, unix.EXDEV) {
			t.Errorf("StatRead(%q) = %v, want EXDEV", name, err)
		}
		opened, err := s.OpenRead(name)
		if opened != nil {
			_ = opened.Close()
		}
		if !errors.Is(err, unix.EXDEV) {
			t.Errorf("OpenRead(%q) = %v, want EXDEV", name, err)
		}
	}
}

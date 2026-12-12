package source

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestLinuxMountFixture tests externally mounted scratch directories. Set
// FINDER_SOURCE_MOUNT_ROOT to the fixture parent and FINDER_SOURCE_MOUNT_CASE
// to single, split, nested, or readonly. The test never mounts a filesystem.
func TestLinuxMountFixture(t *testing.T) {
	parent := os.Getenv("FINDER_SOURCE_MOUNT_ROOT")
	mode := os.Getenv("FINDER_SOURCE_MOUNT_CASE")
	if parent == "" && mode == "" {
		t.Skip("set FINDER_SOURCE_MOUNT_ROOT and FINDER_SOURCE_MOUNT_CASE for real mount acceptance")
	}
	if !filepath.IsAbs(parent) || filepath.Clean(parent) == "/" {
		t.Fatalf("invalid fixture parent %q", parent)
	}
	files, trash := filepath.Join(parent, "files"), filepath.Join(parent, "trash")
	if mode == "split" {
		var filesStat, trashStat unix.Stat_t
		if err := unix.Stat(files, &filesStat); err != nil {
			t.Fatal(err)
		}
		if err := unix.Stat(trash, &trashStat); err != nil {
			t.Fatal(err)
		}
		if filesStat.Dev != trashStat.Dev {
			t.Fatalf("split fixture must use two mounts of the same device, got %d and %d", filesStat.Dev, trashStat.Dev)
		}
		assertOpenError(t, files, trash, false, unix.EXDEV)
		assertNoProbes(t, files)
		assertNoProbes(t, trash)
		return
	}
	if mode != "single" && mode != "nested" && mode != "readonly" {
		t.Fatalf("unknown mount fixture case %q", mode)
	}
	readOnly := mode == "readonly"
	if readOnly {
		var info unix.Statfs_t
		if err := unix.Statfs(files, &info); err != nil {
			t.Fatal(err)
		}
		if info.Flags&unix.ST_RDONLY == 0 {
			t.Fatal("readonly fixture must mount files read-only")
		}
	}
	s, err := Open("Fixture", files, trash, readOnly)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Check("."); err != nil {
		t.Fatal(err)
	}
	if total, used, err := s.Capacity(); err != nil || total == 0 || used > total {
		t.Fatalf("Capacity() = (%d, %d, %v)", total, used, err)
	}
	if mode == "nested" {
		for _, path := range []string{"nested", "nested/child"} {
			if err := s.Check(path); !errors.Is(err, unix.EXDEV) {
				t.Errorf("Check(%q) = %v, want EXDEV", path, err)
			}
		}
	}
	assertNoProbes(t, files)
	for _, name := range []string{"trash", "stage", "park"} {
		path := filepath.Join(parent, name)
		if readOnly {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("read-only fixture should have no %q directory: %v", path, err)
			}
		} else {
			assertPrivate(t, path)
			assertNoProbes(t, path)
		}
	}
}

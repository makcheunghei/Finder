//go:build linux || darwin

package source

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestOpenWritable(t *testing.T) {
	parent, files, trash := fixture(t)
	s, err := Open("Demo", files, trash, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if s.Name != "Demo" || s.ReadOnly || s.FilesPath != files || s.TrashPath != trash ||
		s.StagePath != filepath.Join(parent, "stage") || s.ParkPath != filepath.Join(parent, "park") {
		t.Fatalf("wrong source metadata: %+v", s)
	}
	for _, path := range []string{s.TrashPath, s.StagePath, s.ParkPath} {
		assertPrivate(t, path)
		assertNoProbes(t, path)
	}
	assertNoProbes(t, files)
	if total, used, err := s.Capacity(); err != nil || total == 0 || used > total {
		t.Fatalf("Capacity() = (%d, %d, %v)", total, used, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Check("."); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("Check after Close = %v, want ErrClosed", err)
	}
	if _, _, err := s.Capacity(); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("Capacity after Close = %v, want ErrClosed", err)
	}
}

func TestOpenReadOnly(t *testing.T) {
	parent, files, trash := fixture(t)
	for _, trashPath := range []string{"", trash} {
		s, err := Open("Archive", files, trashPath, true)
		if err != nil {
			t.Fatal(err)
		}
		if !s.ReadOnly || s.TrashPath != trashPath || s.StagePath != "" || s.ParkPath != "" {
			t.Fatalf("wrong read-only metadata: %+v", s)
		}
		if err := s.Check("."); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) != 1 || entries[0].Name() != "files" {
		t.Fatalf("read-only open changed parent: %v (%v)", entries, err)
	}
	assertNoProbes(t, files)
}

func TestOpenRejectsInvalidPrivateRoots(t *testing.T) {
	for _, name := range []string{"trash", "stage", "park"} {
		t.Run(name+"-symlink", func(t *testing.T) {
			parent, files, trash := fixture(t)
			outside := t.TempDir()
			if err := os.Symlink(outside, filepath.Join(parent, name)); err != nil {
				t.Fatal(err)
			}
			assertOpenError(t, files, trash, false, nil)
			entries, err := os.ReadDir(outside)
			if err != nil || len(entries) != 0 {
				t.Fatalf("private symlink target changed: %v (%v)", entries, err)
			}
		})
		t.Run(name+"-permissions", func(t *testing.T) {
			parent, files, trash := fixture(t)
			path := filepath.Join(parent, name)
			mkdir(t, path)
			if err := os.Chmod(path, 0o755); err != nil {
				t.Fatal(err)
			}
			assertOpenError(t, files, trash, false, fs.ErrPermission)
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o755 {
				t.Fatalf("existing permissions modified: %v (%v)", info, err)
			}
		})
	}
}

func TestOpenRejectsOverlappingPathsAndFilesSymlink(t *testing.T) {
	parent, files, trash := fixture(t)
	for _, invalidTrash := range []string{"", files, filepath.Join(files, "child"), parent, filepath.Join(parent, "stage"), filepath.Join(parent, "park")} {
		assertOpenError(t, files, invalidTrash, false, fs.ErrInvalid)
	}
	link := filepath.Join(parent, "link")
	if err := os.Symlink("files", link); err != nil {
		t.Fatal(err)
	}
	assertOpenError(t, link, trash, true, unix.ENOTDIR)
	assertOpenError(t, link, trash, false, unix.ENOTDIR)
}

func TestCheckPaths(t *testing.T) {
	parent, files, trash := fixture(t)
	mkdir(t, filepath.Join(files, "allowed"))
	mkdir(t, filepath.Join(files, "sibling"))
	mkdir(t, trash)
	if err := os.WriteFile(filepath.Join(files, "allowed", "report"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	for path, target := range map[string]string{
		"allowed/peer": "../sibling", "absolute": parent,
		"private": "../trash", "leaf": "allowed/report", "broken": "missing",
	} {
		if err := os.Symlink(target, filepath.Join(files, path)); err != nil {
			t.Fatal(err)
		}
	}
	s, err := Open("Demo", files, trash, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for _, path := range []string{".", "allowed", "allowed/report", "sibling"} {
		if err := s.Check(path); err != nil {
			t.Errorf("Check(%q) = %v", path, err)
		}
	}
	for _, path := range []string{"", "..", "../trash", "/allowed", "allowed/../sibling", "./allowed", "allowed//report", "allowed/", "allowed\x00"} {
		if err := s.Check(path); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("Check(%q) = %v, want ErrInvalid", path, err)
		}
	}
	for _, path := range []string{"allowed/peer", "allowed/peer/child", "absolute", "private", "leaf", "broken"} {
		if err := s.Check(path); err == nil {
			t.Errorf("Check(%q) accepted a symlink", path)
		}
	}
	if err := s.Check("allowed/missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Check missing path = %v, want ErrNotExist", err)
	}
	if _, err := s.Root.Open("private"); err == nil {
		t.Error("Root opened the private sibling through a symlink")
	}
	if _, err := s.Root.Open("../trash"); err == nil {
		t.Error("Root opened the private sibling through parent traversal")
	}
}

func TestRootRemainsPinnedAfterRename(t *testing.T) {
	parent, files, _ := fixture(t)
	mkdir(t, filepath.Join(files, "original"))
	s, err := Open("Demo", files, "", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := os.Rename(files, filepath.Join(parent, "original-files")); err != nil {
		t.Fatal(err)
	}
	mkdir(t, files)
	mkdir(t, filepath.Join(files, "replacement"))
	if err := s.Check("original"); err != nil {
		t.Fatalf("Check lost original root: %v", err)
	}
	if err := s.Check("replacement"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Check used the replacement root: %v", err)
	}
}

func TestConcurrentOpenAcrossProcesses(t *testing.T) {
	const fixtureEnv = "FINDER_SOURCE_CONCURRENT_FIXTURE"
	if parent := os.Getenv(fixtureEnv); parent != "" {
		s, err := Open("Worker", filepath.Join(parent, "files"), filepath.Join(parent, "trash"), false)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		return
	}
	parent, _, _ := fixture(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, name := range []string{"files", "trash", "stage", "park"} {
			assertNoProbes(t, filepath.Join(parent, name))
		}
	})
	for i := 0; i < 8; i++ {
		t.Run("worker", func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(executable, "-test.run=^TestConcurrentOpenAcrossProcesses$")
			cmd.Env = append(os.Environ(), fixtureEnv+"="+parent)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("worker: %v\n%s", err, output)
			}
		})
	}
}

func TestNoReplaceAndCleanupPreserveExistingDirectories(t *testing.T) {
	parent, files, trash := fixture(t)
	mkdir(t, trash)
	name := ".finder-rename-probe-fixture"
	mkdir(t, filepath.Join(files, name))
	mkdir(t, filepath.Join(trash, name))
	filesDir, err := os.Open(files)
	if err != nil {
		t.Fatal(err)
	}
	defer filesDir.Close()
	trashDir, err := os.Open(trash)
	if err != nil {
		t.Fatal(err)
	}
	defer trashDir.Close()
	filesFD, trashFD := int(filesDir.Fd()), int(trashDir.Fd())
	var original unix.Stat_t
	if err := unix.Fstatat(trashFD, name, &original, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
	if err := renameNoReplace(trashFD, name, filesFD, name); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("rename collision = %v, want ErrExist", err)
	}
	if err := checkProbe(trashFD, name, original); err != nil {
		t.Fatalf("rename collision removed the original: %v", err)
	}
	if err := os.Rename(filepath.Join(trash, name), filepath.Join(parent, "moved")); err != nil {
		t.Fatal(err)
	}
	mkdir(t, filepath.Join(trash, name))
	if err := removePrivateProbe(trashFD, name, original); !errors.Is(err, unix.ESTALE) {
		t.Fatalf("cleanup of replaced probe = %v, want ESTALE", err)
	}
	if _, err := os.Stat(filepath.Join(trash, name)); err != nil {
		t.Fatalf("cleanup removed the replacement: %v", err)
	}
}

func fixture(t *testing.T) (parent, files, trash string) {
	t.Helper()
	parent = t.TempDir()
	files = filepath.Join(parent, "files")
	mkdir(t, files)
	return parent, files, filepath.Join(parent, "trash")
}

func mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func assertPrivate(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("%s mode = %s, want directory with mode 0700", path, info.Mode())
	}
}

func assertNoProbes(t *testing.T, path string) {
	t.Helper()
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Error(err)
		return
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".finder-rename-probe-") {
			t.Errorf("probe was left in %s: %s", path, entry.Name())
		}
	}
}

func assertOpenError(t *testing.T, files, trash string, readOnly bool, want error) {
	t.Helper()
	s, err := Open("Demo", files, trash, readOnly)
	if err == nil {
		_ = s.Close()
		t.Fatalf("Open(%q, %q, %t) succeeded", files, trash, readOnly)
	}
	if want != nil && !errors.Is(err, want) {
		t.Fatalf("Open(%q, %q, %t) = %v, want %v", files, trash, readOnly, err, want)
	}
}

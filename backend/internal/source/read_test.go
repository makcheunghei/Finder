//go:build linux || darwin

package source

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestReadHandleSurvivesRenameAndDetectsReplacement(t *testing.T) {
	_, files, _ := fixture(t)
	mkdir(t, filepath.Join(files, "team"))
	name := filepath.Join(files, "team", "note.txt")
	if err := os.WriteFile(name, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(1700000000, 123456789)
	if err := os.Chtimes(name, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	s, err := Open("Team", files, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	file, err := s.OpenRead("team/note.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	before, err := ReadMetadata(file)
	if err != nil || before.Size != 3 || !before.Mode.IsRegular() || !before.Modified.Equal(stamp) {
		t.Fatalf("opened metadata = %+v, err = %v", before, err)
	}
	if err := os.Rename(name, filepath.Join(files, "team", "held.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(name, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if data, err := io.ReadAll(file); err != nil || string(data) != "old" {
		t.Fatalf("opened handle read = %q, %v", data, err)
	}
	replacement, err := s.StatRead("team/note.txt")
	if err != nil || before.Identity.Same(replacement.Identity) || replacement.Identity.Inode == before.Identity.Inode ||
		!replacement.Modified.Equal(before.Modified) || replacement.Size != before.Size {
		t.Fatalf("replacement metadata = %+v, err = %v", replacement, err)
	}
}

func TestReadHandleAndDirectoryStatRejectUnsafePaths(t *testing.T) {
	parent, files, _ := fixture(t)
	mkdir(t, filepath.Join(parent, "private"))
	mkdir(t, filepath.Join(files, "Visible"))
	if err := os.Symlink("../private", filepath.Join(files, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("Visible", filepath.Join(files, "internal")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(files, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open("Demo", files, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, name := range []string{"../private", "Visible/../internal", "link", "link/child", "internal", "visible", "pipe"} {
		if file, err := s.OpenRead(name); err == nil {
			_ = file.Close()
			t.Errorf("opened unsafe path %q", name)
		}
	}
	file, err := s.OpenRead(".")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	directory, err := OpenDirectory(file)
	if err != nil {
		t.Fatal(err)
	}
	if meta, err := directory.Stat("Visible"); err != nil || !meta.Mode.IsDir() {
		t.Fatalf("visible directory stat = %+v %v", meta, err)
	}
	for _, name := range []string{"link", "internal", "pipe", "../private", "."} {
		if _, err := directory.Stat(name); err == nil {
			t.Errorf("unsafe directory stat %q succeeded", name)
		}
	}
	if _, err := directory.Stat("missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("directory stat of missing entry = %v", err)
	}
}

func TestIdentityRequiresIncarnationAndIgnoresDeviceDrift(t *testing.T) {
	unknown := Identity{Device: 1, Inode: 2}
	if unknown.Known() || unknown.Same(unknown) {
		t.Fatal("inode alone must not match")
	}
	before := Identity{Device: 1, Inode: 2, BirthTime: time.Unix(10, 10), Generation: 3}
	after := before
	after.Device++
	if !before.Same(after) {
		t.Fatal("device drift changed the persistent identity")
	}
	after.BirthTime = after.BirthTime.Add(time.Nanosecond)
	if before.Same(after) {
		t.Fatal("different incarnations matched")
	}
}

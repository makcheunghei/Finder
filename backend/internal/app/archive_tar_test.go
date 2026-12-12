package app

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"finder.local/backend/internal/jobs"
)

func TestArchiveExtractTarWithDefaultHeaderTime(t *testing.T) {
	f := newUploadFixture(t)
	body := []byte("Finder P3b tar.gz sample.\n")
	// Match the frozen Web fixture: Python TarInfo defaults to 0644 and a
	// zero header mtime. The Web menu strips .tar.gz from the output name.
	epoch := time.Unix(0, 0)
	writeArchiveTestTar(t, filepath.Join(f.files, "first", "seed-tar.tar.gz"),
		tar.Header{Name: "sample.txt", Mode: 0644, ModTime: epoch}, body)
	request := archiveTestExtract("/seed-tar.tar.gz", "/seed-tar")
	request.AutoName = true
	done := f.done("first", f.submit("first", request).ID, "completed")
	if done.Completed != 1 || done.Undoable == nil || !*done.Undoable {
		t.Fatalf("extract failed to record its publication: %+v", done)
	}
	f.assertFile("first/seed-tar/sample.txt", body)
	assertArchiveModTime(t, filepath.Join(f.files, "first", "seed-tar", "sample.txt"), epoch)
}

func TestArchiveExtractTarPreservesHistoricalMetadata(t *testing.T) {
	f := newUploadFixture(t)
	for _, fixture := range []struct {
		name    string
		modTime time.Time
	}{
		{"epoch", time.Unix(0, 0)},
		{"historical", time.Unix(1234567890, 0)},
	} {
		body := []byte("archived bytes\n")
		input := fixture.name + ".tar.gz"
		writeArchiveTestTar(t, filepath.Join(f.files, "first", input),
			tar.Header{Name: "folder/note.txt", Mode: 0644, ModTime: fixture.modTime}, body,
			tar.Header{Name: "folder/", Typeflag: tar.TypeDir, Mode: 0755, ModTime: fixture.modTime})
		f.done("first", f.submit("first", archiveTestExtract("/"+input, "/"+fixture.name)).ID, "completed")
		f.assertFile("first/"+fixture.name+"/folder/note.txt", body)
		folder := filepath.Join(f.files, "first", fixture.name, "folder")
		assertArchiveModTime(t, folder, fixture.modTime)
		assertArchiveModTime(t, filepath.Join(folder, "note.txt"), fixture.modTime)
	}
}

func archiveTestExtract(from, to string) jobs.Request {
	directory := true
	return jobs.Request{Kind: "extract", Items: []jobs.Item{{FromSource: "Demo", FromPath: from,
		ToSource: "Demo", ToPath: to, Options: jobs.Options{Directory: &directory}}}}
}

func writeArchiveTestTar(t *testing.T, filename string, header tar.Header, body []byte, dirs ...tar.Header) {
	t.Helper()
	file, err := os.Create(filename)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(file)
	archive := tar.NewWriter(gz)
	for _, dir := range dirs {
		if err := archive.WriteHeader(&dir); err != nil {
			t.Fatal(err)
		}
	}
	header.Size, header.Format = int64(len(body)), tar.FormatUSTAR
	if err := archive.WriteHeader(&header); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(archive.Close(), gz.Close(), file.Close()); err != nil {
		t.Fatal(err)
	}
}

func assertArchiveModTime(t *testing.T, filename string, want time.Time) {
	t.Helper()
	info, err := os.Stat(filename)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(want) {
		t.Fatalf("%s mtime %s, want %s", filename, info.ModTime(), want)
	}
}

package archive

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"finder.local/backend/internal/source"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	check(t, err)
	return b
}

func inputFile(t *testing.T, b []byte) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "input")
	check(t, err)
	t.Cleanup(func() { f.Close() })
	_, err = f.Write(b)
	check(t, err)
	return f // intentionally at EOF
}

func stage(t *testing.T) (*source.Source, *source.WriteDir) {
	t.Helper()
	base := t.TempDir()
	files := filepath.Join(base, "files")
	check(t, os.Mkdir(files, 0700))
	s, err := source.Open("local", files, filepath.Join(base, "trash"), false)
	check(t, err)
	t.Cleanup(func() { s.Close() })
	dir, err := s.OpenWriteDir(source.StageArea, ".")
	check(t, err)
	t.Cleanup(func() { dir.Close() })
	return s, dir
}

func TestFormatAndListingJSON(t *testing.T) {
	for name, want := range map[string]string{"a.ZiP": "zip", "x.TAR.GZ": "tar.gz", "x.tGz": "tar.gz", "x.Tar": "tar", "a.RAR": "rar", "b.7Z": "7z", "r.rar.001": "", "x.gz": ""} {
		if got := Format(name); got != want {
			t.Errorf("Format(%q) = %q", name, got)
		}
	}
	b, err := json.Marshal(Listing{RAR, []Entry{{"d", true, 0}}, 0})
	check(t, err)
	if string(b) != `{"format":"rar","entries":[{"path":"d","directory":true,"size":0}],"totalSize":0}` {
		t.Fatal(string(b))
	}
}

func TestListAndExtract(t *testing.T) {
	for _, name := range []string{"stored.rar", "solid.7z", "copy.7z", "pack.zip", "pack.tar", "pack.tgz"} {
		t.Run(name, func(t *testing.T) {
			disk, root := stage(t)
			format := Format(name)
			var b []byte
			body := "hello\n"
			if format == SevenZip {
				body = strings.Repeat(body, 512)
			}
			if strings.HasPrefix(name, "pack.") {
				check(t, os.WriteFile(filepath.Join(disk.FilesPath, "a.txt"), []byte(body), 0644))
				var buf bytes.Buffer
				_, _, err := Pack(t.Context(), disk, &buf, format, []Selection{{"/a.txt", "docs/a.txt"}}, PackOptions{})
				check(t, err)
				b = buf.Bytes()
			} else {
				b = fixture(t, name)
			}
			f := inputFile(t, b)
			size := int64(len(b))
			got, err := List(t.Context(), f, size, format)
			check(t, err)
			want := []Entry{{"docs", true, 0}, {"docs/a.txt", false, int64(len(body))}}
			total := int64(len(body))
			if name == "solid.7z" {
				want = append(want, Entry{"docs/香港.txt", false, 3072}, Entry{"empty", true, 0}, Entry{"zero", false, 0})
				total += 3072
			}
			if got.Format != format || got.TotalSize != total || !slices.Equal(got.Entries, want) {
				t.Fatalf("listing %+v, want %v (%d)", got, want, total)
			}
			pos, err := f.Seek(0, io.SeekCurrent)
			check(t, err)
			if pos != size {
				t.Fatal("preview moved input position")
			}
			_, small := stage(t)
			if _, err := Extract(t.Context(), f, size, small, format, ExtractOptions{Budget: uint64(total - 1)}); !errors.Is(err, ErrLimit) {
				t.Fatalf("budget: %v", err)
			}
			var last int64
			n, err := Extract(t.Context(), f, size, root, format, ExtractOptions{Budget: uint64(total), Checkpoint: func(name string, copied, estimate int64, known bool) error {
				if name == "" || copied < last || copied > total || known && estimate != total {
					t.Fatalf("invalid progress %q %d/%d (%t)", name, copied, estimate, known)
				}
				last = copied
				return nil
			}})
			check(t, err)
			if n != total || last != total {
				t.Fatalf("copied %d, reported %d", n, last)
			}
			for _, e := range want {
				p := filepath.Join(disk.StagePath, e.Path)
				s, err := os.Stat(p)
				check(t, err)
				if s.IsDir() != e.Directory {
					t.Fatal(e.Path)
				}
				if !e.Directory {
					data, err := os.ReadFile(p)
					check(t, err)
					expected := body
					if e.Path == "zero" {
						expected = ""
					}
					if e.Path == "docs/香港.txt" {
						expected = strings.Repeat("world\n", 512)
					}
					if string(data) != expected {
						t.Fatalf("contents of %q", e.Path)
					}
				}
			}
		})
	}
}

func makeZip(t *testing.T, mode fs.FileMode, names ...string) []byte {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for _, name := range names {
		h := &zip.FileHeader{Name: name, Method: zip.Store}
		h.SetMode(mode)
		w, err := z.CreateHeader(h)
		check(t, err)
		if !mode.IsDir() {
			_, err = w.Write([]byte("payload"))
			check(t, err)
		}
	}
	check(t, z.Close())
	return buf.Bytes()
}

func makeTar(t *testing.T, compressed bool, headers ...tar.Header) []byte {
	var buf bytes.Buffer
	var out io.Writer = &buf
	if compressed {
		out = gzip.NewWriter(&buf)
	}
	w := tar.NewWriter(out)
	for _, hdr := range headers {
		check(t, w.WriteHeader(&hdr))
		_, err := w.Write(bytes.Repeat([]byte{'a'}, int(hdr.Size)))
		check(t, err)
	}
	check(t, w.Close())
	if compressed {
		check(t, out.(*gzip.Writer).Close())
	}
	return buf.Bytes()
}

func reject(t *testing.T, format string, b []byte, want error) {
	t.Helper()
	f := inputFile(t, b)
	size := int64(len(b))
	if _, err := List(t.Context(), f, size, format); !errors.Is(err, want) {
		t.Fatalf("list: %v, want %v", err, want)
	}
	_, root := stage(t)
	if _, err := Extract(t.Context(), f, size, root, format, ExtractOptions{Budget: 1 << 30}); !errors.Is(err, want) {
		t.Fatalf("extract: %v, want %v", err, want)
	}
}

func TestMetadataOnlyPreviewAndPayloadCRC(t *testing.T) {
	for _, name := range []string{"stored.zip", "copy.7z", "solid.7z", "stored.rar"} {
		t.Run(name, func(t *testing.T) {
			var data []byte
			if name == "stored.zip" {
				data = makeZip(t, 0644, "note")
				data[bytes.Index(data, []byte("payload"))] ^= 1
			} else if name == "stored.rar" {
				data = fixture(t, name)
				data[bytes.Index(data, []byte("hello"))] ^= 1
			} else {
				data = fixture(t, name)
				data[32] ^= 1
			}
			f := inputFile(t, data)
			size := int64(len(data))
			_, err := List(t.Context(), f, size, Format(name))
			check(t, err)
			_, root := stage(t)
			if _, err = Extract(t.Context(), f, size, root, Format(name), ExtractOptions{Budget: 1 << 20}); !errors.Is(err, ErrInvalid) {
				t.Fatalf("payload: %v", err)
			}
		})
	}
}

func TestInvalidArchives(t *testing.T) {
	for _, format := range []string{ZIP, TAR, TGZ, RAR, SevenZip, "other"} {
		t.Run(format, func(t *testing.T) { reject(t, format, []byte("invalid"), ErrInvalid) })
	}
	for _, name := range []string{"/absolute", "./../escape", "./C:/windows", "x\\y", "dir//file", "..", "a/./b"} {
		reject(t, ZIP, makeZip(t, 0644, name), ErrInvalid)
	}
	reject(t, ZIP, makeZip(t, 0644, "d/a", "d"), ErrInvalid)
	reject(t, ZIP, makeZip(t, 0644, "d", "d/a"), ErrInvalid)
	reject(t, ZIP, makeZip(t, 0644, "a", "./a"), ErrInvalid)
	reject(t, ZIP, makeZip(t, fs.ModeDir|0755, "d/", "d/"), ErrInvalid)
	reject(t, ZIP, makeZip(t, fs.ModeSymlink|0777, "link"), ErrInvalid)
	enc := makeZip(t, 0644, "private")
	enc[bytes.Index(enc, []byte("PK\x01\x02"))+8] |= 1
	reject(t, ZIP, enc, ErrInvalid)
	for _, typ := range []byte{tar.TypeLink, tar.TypeSymlink, tar.TypeFifo} {
		reject(t, TAR, makeTar(t, false, tar.Header{Name: "link", Linkname: "x", Typeflag: typ}), ErrInvalid)
	}
	gz := makeTar(t, true, tar.Header{Name: "d/a", Size: 3, Mode: 0644})
	gz[len(gz)-8] ^= 1
	reject(t, TGZ, gz, ErrInvalid)
	reject(t, TAR, makeTar(t, false, tar.Header{Name: "a", Mode: 0644})[:512], ErrInvalid)
	reject(t, TAR, append(makeTar(t, false), 1), ErrInvalid)
	reject(t, SevenZip, fixture(t, "link.7z"), ErrInvalid)
	reject(t, SevenZip, fixture(t, "encrypted.7z"), ErrInvalid)
	bad := fixture(t, "solid.7z")
	bad[len(bad)-1] ^= 1
	reject(t, SevenZip, bad, ErrInvalid)
	vol := fixture(t, "stored.rar")
	vol[15] = 1
	binary.LittleEndian.PutUint32(vol[8:], crc32.ChecksumIEEE(vol[12:16]))
	reject(t, RAR, vol, ErrInvalid)
}

func TestCancellationAndLimit(t *testing.T) {
	b := fixture(t, "solid.7z")
	f := inputFile(t, b)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := List(ctx, f, int64(len(b)), SevenZip); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	{
		format := TGZ
		if _, err := List(t.Context(), f, 1<<30, format); !errors.Is(err, ErrLimit) {
			t.Fatal(err)
		}
	}
	_, root := stage(t)
	_, err := Extract(t.Context(), f, int64(len(b)), root, SevenZip, ExtractOptions{Budget: 1 << 20, Authorize: func(string) error { return fs.ErrPermission }})
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatal(err)
	}
}

func TestSevenZipLimits(t *testing.T) {
	// Plausible headers with CRCs but impossible file counts or dictionaries.
	for _, header := range [][]byte{
		{1, 5, 0xff, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0, 0, 0},
		{1, 4, 6, 0, 1, 9, 0, 0, 7, 11, 1, 0, 1, 0x21, 0x21, 1, 40, 12, 0, 0, 0, 0},
	} {
		b := make([]byte, 32)
		copy(b, "7z\xbc\xaf\x27\x1c\x00\x04")
		binary.LittleEndian.PutUint64(b[20:], uint64(len(header)))
		binary.LittleEndian.PutUint32(b[28:], crc32.ChecksumIEEE(header))
		binary.LittleEndian.PutUint32(b[8:], crc32.ChecksumIEEE(b[12:]))
		reject(t, SevenZip, append(b, header...), ErrLimit)
	}
}

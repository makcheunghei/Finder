package web

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/gtsteffaniak/filebrowser/backend/internal/adapters/fs/fileutils"
	"github.com/gtsteffaniak/filebrowser/backend/internal/archiveencoding"
)

const (
	finderArchiveEntryLimit = 10_000
	finderArchivePathLimit  = 4096
	finderArchiveDepthLimit = 128
	finderZIPMetadataLimit  = 4 << 20
	finderTARMetadataLimit  = 32 << 20
)

var (
	errFinderArchiveUnsafe = errors.New("archive contains unsafe or invalid entries")
	errFinderArchiveLimit  = errors.New("archive exceeds the server processing limit")
)

// Archive paths must be relative even when produced by a Windows ZIP writer.
func finderArchiveRelativePath(name string) (string, error) {
	name = strings.ReplaceAll(name, `\`, "/")
	if len(name) > finderArchivePathLimit || strings.Count(name, "/") > finderArchiveDepthLimit {
		return "", errFinderArchiveLimit
	}
	if !utf8.ValidString(name) || strings.ContainsAny(name, "\x00:") || strings.HasPrefix(name, "/") {
		return "", errFinderArchiveUnsafe
	}
	for element := range strings.SplitSeq(name, "/") {
		if element == ".." {
			return "", errFinderArchiveUnsafe
		}
	}
	clean := path.Clean(name)
	if clean == "." || !filepath.IsLocal(filepath.FromSlash(clean)) {
		return "", errFinderArchiveUnsafe
	}
	return clean, nil
}

type finderArchiveStream struct {
	ctx       context.Context
	reader    io.Reader
	remaining int64
}

func (r *finderArchiveStream) Read(buf []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.remaining < int64(len(buf)) {
		buf = buf[:r.remaining+1]
	}
	n, err := r.reader.Read(buf)
	if int64(n) > r.remaining {
		return 0, errFinderArchiveLimit
	}
	r.remaining -= int64(n)
	return n, err
}

type finderArchiveZIPMetadata struct {
	ctx       context.Context
	reader    io.ReaderAt
	remaining int
	limited   bool
}

func (r *finderArchiveZIPMetadata) ReadAt(buf []byte, off int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if len(buf) > r.remaining {
		r.limited = true
		return 0, errFinderArchiveLimit
	}
	n, err := r.reader.ReadAt(buf, off)
	r.remaining -= n
	return n, err
}

type finderArchiveEntry struct {
	directory bool
	explicit  bool
}

type finderArchiveExtraction struct {
	ctx       context.Context
	stage     string
	remaining int64
	entries   map[string]finderArchiveEntry
	count     int
	authorize func(string) error
	reserve   func(string, int64) error
}

func (x *finderArchiveExtraction) add(name string, directory bool, size int64, input io.Reader) error {
	if err := x.ctx.Err(); err != nil {
		return err
	}
	x.count++
	if x.count > finderArchiveEntryLimit {
		return errFinderArchiveLimit
	}
	if directory && size == 0 && (name == "." || name == "./" || name == `.\`) {
		// Standard tar -C dir . includes a root header. Its attributes do not
		// apply to the staging or destination root.
		return nil
	}
	rel, err := finderArchiveRelativePath(name)
	if err != nil {
		return err
	}
	if err := x.register(rel, finderArchiveEntry{directory: directory, explicit: true}); err != nil {
		return err
	}
	location := filepath.Join(x.stage, filepath.FromSlash(rel))
	if directory {
		if size != 0 {
			return errFinderArchiveUnsafe
		}
		return nil
	}
	if size < 0 || size > x.remaining {
		return errFinderArchiveLimit
	}
	if err := x.reserve(rel, size); err != nil {
		return err
	}
	out, err := os.OpenFile(location, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileutils.EffectiveFilePerm())
	if errors.Is(err, fs.ErrExist) {
		// The filesystem can alias names that were lexically distinct in the archive.
		return errFinderArchiveUnsafe
	}
	if err != nil {
		return err
	}
	reader := &finderArchiveStream{ctx: x.ctx, reader: input, remaining: size}
	written, err := io.Copy(out, reader)
	x.remaining -= written
	if err == nil && written != size {
		err = errFinderArchiveUnsafe
	}
	if err == nil {
		err = out.Sync()
	}
	return errors.Join(err, out.Close())
}

func (x *finderArchiveExtraction) register(rel string, entry finderArchiveEntry) error {
	if old, exists := x.entries[rel]; exists {
		if !old.directory || !entry.directory || old.explicit && entry.explicit {
			return errFinderArchiveUnsafe
		}
		if entry.explicit {
			x.entries[rel] = entry
		}
		return nil
	}
	if parent := path.Dir(rel); parent != "." {
		if err := x.register(parent, finderArchiveEntry{directory: true}); err != nil {
			return err
		}
	}
	if len(x.entries) >= finderArchiveEntryLimit {
		return errFinderArchiveLimit
	}
	if err := x.authorize(rel); err != nil {
		return err
	}
	if entry.directory {
		err := os.Mkdir(filepath.Join(x.stage, filepath.FromSlash(rel)), fileutils.EffectiveDirPerm())
		if errors.Is(err, fs.ErrExist) {
			return errFinderArchiveUnsafe
		}
		if err != nil {
			return err
		}
	}
	x.entries[rel] = entry
	return nil
}

func (x *finderArchiveExtraction) zip(src io.ReaderAt, size int64) error {
	metadata := &finderArchiveZIPMetadata{ctx: x.ctx, reader: src, remaining: finderZIPMetadataLimit}
	reader, err := zip.NewReader(metadata, size)
	if x.ctx.Err() != nil {
		return x.ctx.Err()
	}
	if metadata.limited {
		return errFinderArchiveLimit
	}
	if err != nil {
		return err
	}
	if len(reader.File) > finderArchiveEntryLimit {
		return errFinderArchiveLimit
	}
	metadata.remaining = math.MaxInt
	names, err := archiveencoding.DecodeNames(reader.File, "")
	if err != nil {
		return err
	}
	for i, file := range reader.File {
		mode := file.Mode()
		if mode.Type() != 0 && mode.Type() != fs.ModeDir {
			return errFinderArchiveUnsafe
		}
		dir := mode.IsDir() || strings.HasSuffix(names[i], `\`)
		if file.UncompressedSize64 > uint64(x.remaining) {
			return errFinderArchiveLimit
		}
		size := int64(file.UncompressedSize64)
		if dir {
			if err := x.add(names[i], true, size, nil); err != nil {
				return err
			}
			continue
		}
		input, err := file.Open()
		if err != nil {
			return err
		}
		if err := errors.Join(x.add(names[i], false, size, input), input.Close()); err != nil {
			return err
		}
	}
	return nil
}

func (x *finderArchiveExtraction) tarGz(src io.Reader, compressedSize int64) error {
	compressed := &finderArchiveStream{ctx: x.ctx, reader: src, remaining: compressedSize}
	gz, err := gzip.NewReader(compressed)
	if errors.Is(err, io.EOF) {
		return errFinderArchiveUnsafe
	}
	if err != nil {
		return err
	}
	defer gz.Close()
	// TAR headers and block padding are bounded separately from file contents.
	envelope := int64(math.MaxInt64)
	if x.remaining < math.MaxInt64-finderTARMetadataLimit {
		envelope = x.remaining + finderTARMetadataLimit
	}
	stream := &finderArchiveStream{ctx: x.ctx, reader: gz, remaining: envelope}
	reader := tar.NewReader(stream)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			if stream.remaining == envelope {
				return errFinderArchiveUnsafe
			}
			break
		}
		if err != nil {
			return err
		}
		switch header.Typeflag {
		case tar.TypeDir, tar.TypeReg:
			if err := x.add(header.Name, header.Typeflag == tar.TypeDir, header.Size, reader); err != nil {
				return err
			}
		default:
			return errFinderArchiveUnsafe
		}
	}
	// Read through the gzip checksum and allow only TAR zero padding after its terminator.
	var buffer [8192]byte
	for {
		n, err := stream.Read(buffer[:])
		for _, value := range buffer[:n] {
			if value != 0 {
				return errFinderArchiveUnsafe
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

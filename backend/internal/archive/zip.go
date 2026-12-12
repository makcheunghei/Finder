package archive

import (
	"archive/zip"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"io/fs"
)

// Limit central directory reads while archive/zip builds its in-memory index.
// ZIP64 also has a 64-bit record count used for preallocation before the
// first directory read. Bound that count even for large sparse inputs.
type zipInput struct {
	*io.SectionReader
	indexing bool
	left     int
}

func (r *zipInput) ReadAt(p []byte, off int64) (int, error) {
	if !r.indexing {
		return r.SectionReader.ReadAt(p, off)
	}
	r.left -= len(p)
	if r.left < 0 {
		return 0, ErrLimit
	}
	n, err := r.SectionReader.ReadAt(p, off)
	if n >= 56 && string(p[:4]) == "PK\x06\x06" && binary.LittleEndian.Uint64(p[32:40]) > maxEntries {
		return 0, ErrLimit
	}
	return n, err
}

func (x *extractor) zip(src *io.SectionReader) error {
	input := &zipInput{src, true, maxMetadata}
	z, err := zip.NewReader(input, src.Size())
	input.indexing = false
	if errors.Is(err, ErrLimit) {
		return ErrLimit
	}
	if err != nil {
		return errors.Join(ErrInvalid, err)
	}
	if len(z.File) > maxEntries {
		return ErrLimit
	}
	names, err := zipNames(z.File)
	if err != nil {
		return err
	}
	entries := make([]entry, len(names))
	for i, f := range z.File {
		mode := f.Mode()
		dir := mode.IsDir()
		if !mode.IsRegular() && mode.Type() != fs.ModeDir ||
			(f.CreatorVersion>>8 == 3 || f.CreatorVersion>>8 == 19) && !ordinaryType(f.ExternalAttrs>>16, dir) ||
			f.ExternalAttrs&0x400 != 0 ||
			f.Flags&(1|1<<6|1<<13) != 0 || dir && f.CRC32 != 0 ||
			f.Method != zip.Store && f.Method != zip.Deflate {
			return ErrInvalid
		}
		if f.UncompressedSize64 > uint64(maxInt64()) || f.CompressedSize64 > uint64(src.Size()) {
			return ErrLimit
		}
		if f.CreatorVersion>>8 == 0 {
			mode = defaultMode(dir)
		}
		entries[i] = entry{name: names[i], directory: dir, size: int64(f.UncompressedSize64), mode: mode, modified: f.Modified}
		if err := x.declare(&entries[i]); err != nil {
			return err
		}
	}
	if x.root == nil {
		return nil
	}
	x.known = true
	for i, e := range entries {
		if e.directory {
			if err := x.addDirectory(e); err != nil {
				return err
			}
			continue
		}
		body, err := z.File[i].Open()
		if err != nil {
			return errors.Join(ErrInvalid, err)
		}
		// archive/zip may treat a zero checksum as absent.
		check := crc32.NewIEEE()
		err = x.writeFile(e, io.TeeReader(body, check))
		if err = errors.Join(err, body.Close()); err != nil {
			return err
		}
		if check.Sum32() != z.File[i].CRC32 {
			return ErrInvalid
		}
	}
	return nil
}

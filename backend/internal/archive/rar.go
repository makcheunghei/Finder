package archive

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"

	"github.com/nwaples/rardecode/v2"
)

// Reject a volume flag even if the
// supplied part happens to contain only complete entries. rardecode checks
// CRC32 but ignores RAR5's optional BLAKE2sp hash, so require CRC32 for
// nonempty files instead of silently accepting an unverified payload.
func singleRAR(src *io.SectionReader) error {
	var prefix [80]byte
	n, _ := src.ReadAt(prefix[:], 0)
	if n < 14 || string(prefix[:6]) != "Rar!\x1a\x07" {
		return ErrInvalid
	}
	if prefix[6] == 0 {
		if prefix[9] != 0x73 || prefix[10]&1 != 0 {
			return ErrInvalid
		}
		return nil
	}
	if prefix[6] != 1 || prefix[7] != 0 {
		return ErrInvalid
	}
	remaining := uint64(maxMetadata)
	for pos := int64(8); pos < src.Size(); {
		n, _ := src.ReadAt(prefix[:], pos)
		if n < 7 {
			return ErrInvalid
		}
		b := bytes.NewReader(prefix[4:n])
		length, err := binary.ReadUvarint(b)
		if err != nil || length < 2 {
			return ErrInvalid
		}
		if length > remaining {
			return ErrLimit
		}
		remaining -= length
		headerSize := uint64(n-b.Len()) + length
		kind, err := binary.ReadUvarint(b)
		if err != nil || (pos == 8) != (kind == 1) {
			return ErrInvalid
		}
		flags, err := binary.ReadUvarint(b)
		if err != nil || flags&0x18 != 0 {
			return ErrInvalid
		} // split before/after
		if flags&1 != 0 {
			if _, err := binary.ReadUvarint(b); err != nil {
				return ErrInvalid
			}
		}
		var packed uint64
		if flags&2 != 0 {
			packed, err = binary.ReadUvarint(b)
			if err != nil {
				return ErrInvalid
			}
		}
		if headerSize > uint64(src.Size()-pos) || packed > uint64(src.Size()-pos)-headerSize {
			return ErrInvalid
		}
		switch kind {
		case 1, 5: // main or end of archive
			options, err := binary.ReadUvarint(b)
			if err != nil || options&3 != 0 {
				return ErrInvalid
			}
			if kind == 5 {
				return nil
			}
		case 2:
			options, err := binary.ReadUvarint(b)
			size, sizeErr := binary.ReadUvarint(b)
			if err != nil || sizeErr != nil || size != 0 && options&4 == 0 {
				return ErrInvalid
			}
		case 3: // service block
		default:
			return ErrInvalid
		}
		pos += int64(headerSize + packed)
	}
	return ErrInvalid
}

// Listing must not decode solid payloads or open a neighbouring volume.
// Give the decoder one seekable file with a synthetic name and a bounded
// read budget. Seeking past compressed payloads does not consume this budget.
type rarIndex struct {
	*io.SectionReader
	remaining int64
}

func (r *rarIndex) Open(name string) (fs.File, error) {
	if name != "input.rar" {
		return nil, fs.ErrNotExist
	}
	return r, nil
}

func (r *rarIndex) Stat() (fs.FileInfo, error) { return nil, fs.ErrInvalid }
func (r *rarIndex) Close() error               { return nil }
func (r *rarIndex) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, ErrLimit
	}
	n, err := r.SectionReader.Read(p[:min(int64(len(p)), r.remaining)])
	r.remaining -= int64(n)
	return n, err
}

func (x *extractor) rarEntry(src *io.SectionReader, h *rardecode.FileHeader) (entry, error) {
	if h.Encrypted || h.HeaderEncrypted || h.UnKnownSize || h.LinkType != rardecode.LinkTypeNone ||
		h.LinkTarget != "" || h.PackedSize < 0 || h.PackedSize > src.Size() || h.IsDir && h.PackedSize != 0 {
		return entry{}, ErrInvalid
	}
	mode := defaultMode(h.IsDir)
	if h.HostOS == rardecode.HostOSUnix {
		if !ordinaryType(uint32(h.Attributes), h.IsDir) {
			return entry{}, ErrInvalid
		}
		mode = h.Mode().Perm()
	} else if h.Attributes&0x400 != 0 { // Windows reparse point
		return entry{}, ErrInvalid
	}
	e := entry{name: h.Name, directory: h.IsDir, size: h.UnPackedSize, mode: mode, modified: h.ModificationTime}
	if err := x.declare(&e); err != nil {
		return entry{}, err
	}

	return e, nil
}

func (x *extractor) rar(src *io.SectionReader) error {
	if err := singleRAR(src); err != nil {
		return err
	}
	if x.root == nil {
		index := &rarIndex{src, maxMetadata}
		files, err := rardecode.List("input.rar", rardecode.FileSystem(index), rardecode.BufferSize(256))
		if err != nil {
			return errors.Join(ErrInvalid, err)
		}
		if len(files) > maxEntries {
			return ErrLimit
		}
		for _, file := range files {
			if _, err = x.rarEntry(src, &file.FileHeader); err != nil {
				return err
			}
		}
		return nil
	}
	reader, err := rardecode.NewReader(src, rardecode.MaxDictionarySize(maxDictionary))
	if err != nil {
		return errors.Join(ErrInvalid, err)
	}
	for {
		if err := x.ctx.Err(); err != nil {
			return err
		}
		h, err := reader.Next()
		if err == io.EOF {
			return nil
		}
		if errors.Is(err, rardecode.ErrDictionaryTooLarge) {
			return ErrLimit
		}
		if err != nil {
			return errors.Join(ErrInvalid, err)
		}
		e, err := x.rarEntry(src, h)
		if err != nil {
			return err
		}
		if e.directory {
			if err = x.copyBody(io.Discard, e, reader); err == nil {
				err = x.addDirectory(e)
			}
		} else {
			err = x.writeFile(e, reader)
		}
		if err != nil {
			return err
		}
	}
}

// The portable fs.FileMode conversion can drop Unix special file types.
func ordinaryType(mode uint32, directory bool) bool {
	kind := mode & 0170000
	return kind == 0 || directory && kind == 0040000 || !directory && kind == 0100000
}

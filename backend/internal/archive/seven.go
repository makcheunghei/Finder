package archive

import (
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/flate"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"

	"github.com/ulikunitz/xz/lzma"
)

func (x *extractor) sevenZip(src *io.SectionReader) error {
	var start [32]byte
	le := binary.LittleEndian
	if _, err := src.ReadAt(start[:], 0); err != nil || string(start[:7]) != "7z\xbc\xaf\x27\x1c\x00" ||
		crc32.ChecksumIEEE(start[12:]) != le.Uint32(start[8:]) {
		return ErrInvalid
	}
	offset, size := le.Uint64(start[12:]), le.Uint64(start[20:])
	if offset > uint64(src.Size()-32) || size != uint64(src.Size()-32)-offset {
		return ErrInvalid
	}
	if size > maxMetadata {
		return ErrLimit
	}
	end := 32 + int64(offset)
	raw := make([]byte, size)
	if _, err := src.ReadAt(raw, end); err != nil && size != 0 || crc32.ChecksumIEEE(raw) != le.Uint32(start[28:]) {
		return ErrInvalid
	}
	if size == 0 && offset == 0 {
		return nil
	}
	h := sevenHeader{data: raw}
	if h.accept(0x17) {
		folders := h.streams(end, 1)
		if err := h.done(); err != nil {
			return err
		}
		f := folders[0]
		if f.size > maxMetadata || f.packed > maxMetadata {
			return ErrLimit
		}
		end = f.offset
		var decoded bytes.Buffer
		decoded.Grow(int(f.size))
		err := f.decode(src, func(_ int, r io.Reader) error {
			n, err := io.Copy(&decoded, r)
			if err != nil || n != f.size {
				return errors.Join(ErrInvalid, err)
			}
			return nil
		})
		if err != nil {
			return err
		}
		h = sevenHeader{data: decoded.Bytes()}
	}
	h.expect(1)
	var folders []sevenFolder
	if h.accept(4) {
		folders = h.streams(end, maxEntries)
	}
	if h.err != nil {
		return h.err
	}
	if len(folders) == 0 && h.accept(0) {
		return h.done()
	}
	files, err := h.files(folders)
	if err != nil {
		return err
	}
	for i := range files {
		e := &files[i]
		if err := x.declare(e); err != nil {
			return err
		}
	}
	if x.root == nil {
		return nil
	}
	x.known = true
	streams := files[:0]
	for _, e := range files {
		if e.stream {
			streams = append(streams, e)
			continue
		}
		if e.directory {
			err = x.addDirectory(e)
		} else {
			err = x.writeFile(e, bytes.NewReader(nil))
		}
		if err != nil {
			return err
		}
	}
	for _, f := range folders {
		err := f.decode(src, func(i int, r io.Reader) error {
			return x.writeFile(streams[i], r)
		})
		if err != nil {
			return err
		}
		streams = streams[len(f.parts):]
	}
	return nil
}

func (f sevenFolder) decode(src io.ReaderAt, visit func(int, io.Reader) error) error {
	raw := io.NewSectionReader(src, f.offset, f.packed)
	if f.packedCRC != nil {
		sum := crc32.NewIEEE()
		if n, err := io.Copy(sum, raw); err != nil || n != f.packed || sum.Sum32() != *f.packedCRC {
			return errors.Join(ErrInvalid, err)
		}
		raw = io.NewSectionReader(src, f.offset, f.packed)
	}
	input := bufio.NewReader(raw)
	var r io.Reader
	var err error
	switch f.method {
	case sevenCopy:
		r = input
	case sevenLZMA:
		var header [13]byte
		copy(header[:], f.props)
		binary.LittleEndian.PutUint64(header[5:], uint64(f.size))
		r, err = lzma.ReaderConfig{DictCap: maxDictionary}.NewReader(io.MultiReader(bytes.NewReader(header[:]), input))
	case sevenLZMA2:
		dict := min(int64(f.dict), max(lzma.MinDictCap, f.size))
		r, err = lzma.Reader2Config{DictCap: int(dict)}.NewReader2(input)
	case sevenBZip2:
		r = bzip2.NewReader(input)
	case sevenDeflate:
		rc := flate.NewReader(input)
		defer rc.Close()
		r = rc
	default:
		return ErrInvalid
	}
	if err != nil {
		return errors.Join(ErrInvalid, err)
	}
	sum := crc32.NewIEEE()
	if f.crc != nil {
		r = io.TeeReader(r, sum)
	}
	for i, part := range f.parts {
		body := io.LimitReader(r, part.size)
		check := crc32.NewIEEE()
		if part.crc != nil {
			body = io.TeeReader(body, check)
		}
		if err := visit(i, body); err != nil {
			return err
		}
		if part.crc != nil && check.Sum32() != *part.crc {
			return ErrInvalid
		}
	}
	var extra [1]byte
	if n, err := r.Read(extra[:]); n != 0 || err != io.EOF || f.crc != nil && sum.Sum32() != *f.crc {
		return ErrInvalid
	}
	return nil
}

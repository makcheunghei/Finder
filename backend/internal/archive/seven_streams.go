package archive

import "encoding/binary"

// 7z's variable-length counts precede allocations (including for encoded
// headers). Restrict the grammar to one simple coder per folder, so neither
// the decoder graph nor dictionary allocation can grow without a bound.
// See 7-Zip DOC/7zFormat.txt, StreamsInfo and FilesInfo.
type sevenHeader struct {
	data []byte
	err  error
}

func (h *sevenHeader) fail(err error) {
	if h.err == nil {
		h.err = err
	}
}

func (h *sevenHeader) take(n int64) []byte {
	if h.err != nil || n < 0 || n > int64(len(h.data)) {
		h.fail(ErrInvalid)
		return nil
	}
	b := h.data[:n]
	h.data = h.data[n:]
	return b
}

func (h *sevenHeader) next() byte {
	if b := h.take(1); b != nil {
		return b[0]
	}
	return 0
}

func (h *sevenHeader) accept(id byte) bool {
	if h.err == nil && len(h.data) > 0 && h.data[0] == id {
		h.data = h.data[1:]
		return true
	}
	return false
}

func (h *sevenHeader) expect(id byte) {
	if !h.accept(id) {
		h.fail(ErrInvalid)
	}
}

func (h *sevenHeader) done() error {
	if len(h.data) != 0 {
		h.fail(ErrInvalid)
	}
	return h.err
}

func (h *sevenHeader) number() int64 {
	first := h.next()
	var value int64
	for i, mask := 0, byte(0x80); mask != 0; i, mask = i+8, mask>>1 {
		if first&mask == 0 {
			return value | int64(first&(mask-1))<<i
		}
		value |= int64(h.next()) << i
	}
	if value < 0 {
		h.fail(ErrLimit)
		return 0
	}
	return value
}

func (h *sevenHeader) count(limit int) int {
	n := h.number()
	if n > int64(limit) {
		h.fail(ErrLimit)
		return 0
	}
	return int(n)
}

func (h *sevenHeader) bits(n int) []bool {
	flags := make([]bool, n)
	for i, b := range h.take(int64((n + 7) / 8)) {
		for j := 0; j < 8 && 8*i+j < n; j++ {
			flags[8*i+j] = b&(0x80>>j) != 0
		}
	}
	return flags
}

func (h *sevenHeader) defined(n int) []bool {
	if h.accept(1) {
		return nil // all defined
	}
	h.expect(0)
	return h.bits(n)
}

func (h *sevenHeader) digests(n int) []*uint32 {
	crcs := make([]*uint32, n)
	if h.accept(0x0a) {
		defined := h.defined(n)
		for i := range crcs {
			if defined == nil || defined[i] {
				if b := h.take(4); b != nil {
					v := binary.LittleEndian.Uint32(b)
					crcs[i] = &v
				}
			}
		}
	}
	return crcs
}

type sevenPart struct {
	size int64
	crc  *uint32
}

type sevenFolder struct {
	offset, packed, size int64
	packedCRC, crc       *uint32
	method               string
	props                []byte
	dict                 int
	parts                []sevenPart
}

const (
	sevenCopy    = "\x00"
	sevenLZMA    = "\x03\x01\x01"
	sevenLZMA2   = "\x21"
	sevenDeflate = "\x04\x01\x08"
	sevenBZip2   = "\x04\x02\x02"
)

func (h *sevenHeader) coder(f *sevenFolder) {
	if h.number() != 1 {
		h.fail(ErrInvalid) // no filter chains or AES
		return
	}
	flags := h.next()
	if flags & ^byte(0x2f) != 0 {
		h.fail(ErrInvalid)
		return
	}
	f.method = string(h.take(int64(flags & 15)))
	if flags&0x20 != 0 {
		f.props = h.take(h.number())
	}
	switch f.method {
	case sevenCopy, sevenBZip2, sevenDeflate:
		if len(f.props) != 0 {
			h.fail(ErrInvalid)
		}
	case sevenLZMA:
		if len(f.props) != 5 || f.props[0] >= 225 {
			h.fail(ErrInvalid)
			return
		}
		if binary.LittleEndian.Uint32(f.props[1:]) > maxDictionary {
			h.fail(ErrLimit)
		}
	case sevenLZMA2:
		if len(f.props) != 1 || f.props[0] > 40 {
			h.fail(ErrInvalid)
			return
		}
		p := int(f.props[0])
		dict := int64(2|p&1) << (p/2 + 11)
		if dict > maxDictionary {
			h.fail(ErrLimit)
			return
		}
		f.dict = int(dict)
	default:
		h.fail(ErrInvalid)
	}
}

// Each folder is a single compressed stream. Solid archives split its
// output across multiple files, with an optional CRC for each file.
func (h *sevenHeader) streams(end int64, limit int) []sevenFolder {
	h.expect(6) // PackInfo
	pos := h.number()
	n := h.count(limit)
	if pos > end-32 || n == 0 {
		h.fail(ErrInvalid)
		return nil
	}
	pos += 32
	h.expect(9)
	folders := make([]sevenFolder, n)
	for i := range folders {
		size := h.number()
		if size > end-pos {
			h.fail(ErrInvalid)
			return nil
		}
		folders[i] = sevenFolder{offset: pos, packed: size}
		pos += size
	}
	packedCRCs := h.digests(n)
	h.expect(0)
	h.expect(7) // UnpackInfo
	h.expect(11)
	if h.number() != int64(n) {
		h.fail(ErrInvalid)
		return nil
	}
	h.expect(0)
	for i := range folders {
		h.coder(&folders[i])
	}
	h.expect(12)
	for i := range folders {
		f := &folders[i]
		f.size = h.number()
		f.packedCRC = packedCRCs[i]
		if f.method == sevenCopy && f.size != f.packed {
			h.fail(ErrInvalid)
		}
	}
	crcs := h.digests(n)
	h.expect(0)

	sub := h.accept(8) // SubStreamsInfo
	counts := sub && h.accept(13)
	total, digestCount := 0, 0
	for i := range folders {
		num := 1
		if counts {
			num = h.count(limit - total)
		}
		if num == 0 || h.err != nil {
			h.fail(ErrInvalid)
			return nil
		}
		total += num
		f := &folders[i]
		f.crc = crcs[i]
		f.parts = make([]sevenPart, num)
		if num != 1 || f.crc == nil {
			digestCount += num
		}
	}
	if sub && h.accept(9) {
		for i := range folders {
			f := &folders[i]
			remaining := f.size
			for j := range f.parts[:len(f.parts)-1] {
				size := h.number()
				if size > remaining {
					h.fail(ErrInvalid)
					return nil
				}
				f.parts[j].size = size
				remaining -= size
			}
			f.parts[len(f.parts)-1].size = remaining
		}
	} else if total != n {
		h.fail(ErrInvalid)
		return nil
	} else {
		for i := range folders {
			folders[i].parts[0].size = folders[i].size
		}
	}
	if sub {
		digests := h.digests(digestCount)
		for _, f := range folders {
			if len(f.parts) == 1 && f.crc != nil {
				continue
			}
			for j := range f.parts {
				f.parts[j].crc = digests[0]
				digests = digests[1:]
			}
		}
		h.expect(0)
	}
	h.expect(0)
	return folders
}

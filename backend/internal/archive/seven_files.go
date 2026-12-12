package archive

import (
	"encoding/binary"
	"io/fs"
	"time"
	"unicode/utf16"
)

func (h *sevenHeader) name() string {
	var units []uint16
	for {
		b := h.take(2)
		if b == nil {
			return ""
		}
		c := binary.LittleEndian.Uint16(b)
		if c == 0 {
			break
		}
		if len(units) >= 4096 {
			h.fail(ErrInvalid)
			return ""
		}
		units = append(units, c)
	}
	for i := 0; i < len(units); i++ {
		if utf16.IsSurrogate(rune(units[i])) {
			if i+1 >= len(units) || utf16.DecodeRune(rune(units[i]), rune(units[i+1])) == 0xfffd {
				h.fail(ErrInvalid)
				return ""
			}
			i++
		}
	}
	return string(utf16.Decode(units))
}

func (h *sevenHeader) files(folders []sevenFolder) (files []entry, err error) {
	h.expect(5)
	n := h.count(maxEntries)
	files = make([]entry, n)
	attrs := make([]uint32, n)
	empty := make([]bool, n)
	var emptyFiles []bool
	var seen [256]bool
	for id := h.next(); id != 0; id = h.next() {
		if seen[id] && id != 0x19 {
			return nil, ErrInvalid
		}
		seen[id] = true
		p := sevenHeader{data: h.take(h.number())}
		if h.err != nil {
			return nil, h.err
		}
		switch id {
		case 0x0e: // EmptyStream
			empty = p.bits(n)
			count := 0
			for _, flag := range empty {
				if flag {
					count++
				}
			}
			emptyFiles = make([]bool, count)
		case 0x0f: // EmptyFile distinguishes files from directories
			if !seen[0x0e] {
				return nil, ErrInvalid
			}
			emptyFiles = p.bits(len(emptyFiles))
		case 0x11:
			p.expect(0)
			for i := range files {
				files[i].name = p.name()
			}
		case 0x12, 0x13, 0x14, 0x15: // creation/access/modification times, attributes
			defined := p.defined(n)
			p.expect(0)
			for i := range files {
				if defined != nil && !defined[i] {
					continue
				}
				if id == 0x15 {
					if b := p.take(4); b != nil {
						attrs[i] = binary.LittleEndian.Uint32(b)
					}
				} else if b := p.take(8); b != nil && id == 0x14 {
					ticks := binary.LittleEndian.Uint64(b)
					files[i].modified = time.Unix(int64(ticks/10000000)-11644473600, int64(ticks%10000000)*100)
				}
			}
		case 0x19: // alignment
			for _, v := range p.data {
				if v != 0 {
					return nil, ErrInvalid
				}
			}
			continue
		default: // including anti-items and alternate data layouts
			return nil, ErrInvalid
		}
		if err := p.done(); err != nil {
			return nil, err
		}
	}
	h.expect(0)
	if err := h.done(); err != nil {
		return nil, err
	}
	folder, part := 0, 0
	for i := range files {
		e := &files[i]
		if empty[i] {
			e.directory = !emptyFiles[0]
			emptyFiles = emptyFiles[1:]
		} else {
			if folder >= len(folders) {
				return nil, ErrInvalid
			}
			parts := folders[folder].parts
			e.size = parts[part].size
			e.stream = true
			part++
			if part == len(parts) {
				folder++
				part = 0
			}
		}
		a := attrs[i]
		if a&0x400 != 0 || a&0x10 != 0 && !e.directory || !ordinaryType(a>>16, e.directory) {
			return nil, ErrInvalid
		}
		e.mode = defaultMode(e.directory)
		if a>>16 != 0 {
			e.mode = fs.FileMode(a >> 16).Perm()
		}
	}
	if folder != len(folders) {
		return nil, ErrInvalid
	}
	return files, nil
}

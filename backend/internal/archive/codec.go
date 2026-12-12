// Package archive builds Finder archives and validates extraction in private storage.
package archive

import (
	"archive/zip"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io/fs"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
)

var (
	ErrInvalid   = errors.New("invalid or unsupported archive")
	ErrAmbiguous = errors.New("ambiguous ZIP filename encoding")
	ErrChanged   = errors.New("archive input or output changed")
	ErrLimit     = errors.New("archive exceeds the available space or entry limits")
)

const (
	ZIP           = "zip"
	TGZ           = "tar.gz"
	TAR           = "tar"
	RAR           = "rar"
	SevenZip      = "7z"
	maxEntries    = 100000
	maxDepth      = 128
	maxDictionary = 64 << 20
	maxMetadata   = 16 << 20
)

func Format(name string) string {
	switch lower := strings.ToLower(name); {
	case strings.HasSuffix(lower, ".zip"):
		return ZIP
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return TGZ
	case strings.HasSuffix(lower, ".tar"):
		return TAR
	case strings.HasSuffix(lower, ".rar"):
		return RAR
	case strings.HasSuffix(lower, ".7z"):
		return SevenZip
	default:
		return ""
	}
}

// zipNames decides a single legacy interpretation for the entire set of
// unmarked names. After explicit ZIP Unicode metadata, valid UTF-8 takes
// precedence over legacy codecs, including when an older writer omitted
// the UTF-8 flag.
func zipNames(files []*zip.File) ([]string, error) {
	names := make([]string, len(files))
	var legacy []int
	for i, file := range files {
		switch {
		case file.Flags&(1<<11) != 0:
			if !utf8.ValidString(file.Name) {
				return nil, ErrInvalid
			}
			names[i] = file.Name
		default:
			if name, ok := unicodePath(file.Name, file.Extra); ok {
				names[i] = name
			} else if utf8.ValidString(file.Name) {
				names[i] = file.Name
			} else {
				legacy = append(legacy, i)
			}
		}
	}
	if len(legacy) == 0 {
		return names, nil
	}
	var selected []string
	for _, codec := range []encoding.Encoding{traditionalchinese.Big5, simplifiedchinese.GBK} {
		candidate := make([]string, len(legacy))
		for i, index := range legacy {
			raw := files[index].Name
			decoded, err := codec.NewDecoder().String(raw)
			if err != nil || strings.ContainsRune(decoded, utf8.RuneError) {
				candidate = nil
				break
			}
			roundTrip, err := codec.NewEncoder().String(decoded)
			if err != nil || roundTrip != raw {
				candidate = nil
				break
			}
			candidate[i] = decoded
		}
		if candidate == nil {
			continue
		}
		if selected != nil && !slices.Equal(selected, candidate) {
			return nil, ErrAmbiguous
		}
		selected = candidate
	}
	if selected == nil {
		selected = make([]string, len(legacy))
		for i, index := range legacy {
			decoded, err := charmap.CodePage437.NewDecoder().String(files[index].Name)
			if err != nil {
				return nil, ErrInvalid
			}
			selected[i] = decoded
		}
	}
	for i, index := range legacy {
		names[index] = selected[i]
	}
	return names, nil
}

func unicodePath(raw string, extra []byte) (string, bool) {
	for len(extra) >= 4 {
		id := binary.LittleEndian.Uint16(extra)
		size := int(binary.LittleEndian.Uint16(extra[2:]))
		extra = extra[4:]
		if size > len(extra) {
			break
		}
		field := extra[:size]
		if id == 0x7075 && size > 5 && field[0] == 1 &&
			binary.LittleEndian.Uint32(field[1:5]) == crc32.ChecksumIEEE([]byte(raw)) && utf8.Valid(field[5:]) {
			return string(field[5:]), true
		}
		extra = extra[size:]
	}
	return "", false
}

// MemberPath returns a safe relative path. GNU/BSD tar commonly adds one
// leading "./"; the root directory entry carries no output filename.
func MemberPath(name string, directory bool) (string, error) {
	if name == "" || strings.HasPrefix(name, "/") {
		return "", ErrInvalid
	}
	name = strings.TrimPrefix(name, "./")
	if strings.HasPrefix(name, "/") {
		return "", ErrInvalid
	}
	if directory {
		name = strings.TrimSuffix(name, "/")
	}
	if name == "" || name == "." {
		if directory {
			return ".", nil
		}
		return "", ErrInvalid
	}
	if len(name) > 4096 || strings.Count(name, "/") >= maxDepth ||
		!utf8.ValidString(name) || !fs.ValidPath(name) || strings.ContainsAny(name, "\\\x00") {
		return "", ErrInvalid
	}
	for part := range strings.SplitSeq(name, "/") {
		if len(part) > 255 || len(part) >= 2 && part[1] == ':' &&
			(part[0] >= 'A' && part[0] <= 'Z' || part[0] >= 'a' && part[0] <= 'z') {
			return "", ErrInvalid
		}
	}
	return name, nil
}

package archive

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"strings"
)

func (x *extractor) tar(file *io.SectionReader, compressed bool) error {
	var src io.Reader = file
	var input *bufio.Reader
	if compressed {
		input = bufio.NewReader(src)
		gz, err := gzip.NewReader(input)
		if err != nil {
			return errors.Join(ErrInvalid, err)
		}
		defer gz.Close()
		gz.Multistream(false)
		src = gz
	}
	// Account for metadata separately from file bodies. This also bounds
	// sparse maps and extended headers processed internally by tar.Next.
	stream := &io.LimitedReader{R: src, N: maxMetadata}
	reader := tar.NewReader(stream)
	seekBodies := !compressed && x.root == nil
	if seekBodies {
		// tar.Next seeks over the previous member when given a seeker.
		// Only bytes actually read are charged to the metadata limit.
		reader = tar.NewReader(struct {
			io.Reader
			io.Seeker
		}{stream, file})
	}
	for {
		if err := x.ctx.Err(); err != nil {
			return err
		}
		before := stream.N
		h, err := reader.Next()
		if stream.N == 0 {
			return ErrLimit
		}
		if err == io.EOF {
			// archive/tar also accepts bare EOF. Require both end blocks.
			if before-stream.N < 1024 {
				return ErrInvalid
			}
			if err := validateTarEnd(src); err != nil {
				return err
			}
			if input != nil {
				if _, err := input.ReadByte(); err != io.EOF {
					return ErrInvalid
				}
			}
			return nil
		}
		if err != nil {
			return errors.Join(ErrInvalid, err)
		}
		dir := h.Typeflag == tar.TypeDir
		if !dir && h.Typeflag != tar.TypeReg || h.Linkname != "" {
			return ErrInvalid
		}
		for key := range h.PAXRecords {
			if strings.HasPrefix(key, "GNU.sparse.") {
				return ErrInvalid
			}
		}
		e := entry{name: h.Name, directory: dir, size: h.Size, mode: fs.FileMode(h.Mode).Perm(), modified: h.ModTime}
		if err := x.declare(&e); err != nil {
			return err
		}
		if seekBodies {
			if e.size > file.Size() {
				return ErrInvalid
			}
			continue
		}
		if dir {
			err = x.addDirectory(e)
		} else {
			if e.size > maxInt64()-stream.N {
				return ErrLimit
			}
			stream.N += e.size
			err = x.writeFile(e, reader)
		}
		if err != nil {
			return err
		}
	}
}

// tar reaches its EOF before gzip's checksum. Permit ordinary zero record
// padding while reading to the gzip trailer.
func validateTarEnd(reader io.Reader) error {
	var block [4096]byte
	for remaining := 1 << 20; remaining > 0; {
		n, err := reader.Read(block[:])
		for _, b := range block[:n] {
			if b != 0 {
				return ErrInvalid
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return errors.Join(ErrInvalid, err)
		}
		remaining -= n
	}
	return ErrLimit
}

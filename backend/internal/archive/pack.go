package archive

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"finder.local/backend/internal/source"
)

type Checkpoint func(name string, copied, total int64, known bool) error

type Input struct {
	Path string
	Info source.WriteInfo
}

type Selection struct {
	Path, Name string
}

type PackOptions struct {
	Authorize  func(string) error
	Checkpoint Checkpoint
}

type recordWriter func(string, source.WriteInfo) (io.Writer, error)

// Pack writes names relative to the selected roots. All filesystem reads are
// confined to pinned source directories and every input has a revision receipt.
func Pack(ctx context.Context, disk *source.Source, output io.Writer, format string, selected []Selection, options PackOptions) ([]Input, int64, error) {
	var record recordWriter
	var closeWriter func() error
	switch format {
	case ZIP:
		z := zip.NewWriter(output)
		closeWriter = z.Close
		record = func(name string, info source.WriteInfo) (io.Writer, error) {
			header := &zip.FileHeader{Name: name, Method: zip.Deflate}
			header.SetMode(info.Mode.Type() | info.Mode.Perm())
			header.SetModTime(info.Modified)
			if info.Mode.IsDir() {
				header.Name += "/"
				header.Method = zip.Store
			}
			return z.CreateHeader(header)
		}
	case TAR, TGZ:
		var gz *gzip.Writer
		if format == TGZ {
			gz = gzip.NewWriter(output)
			output = gz
		}
		t := tar.NewWriter(output)
		closeWriter = t.Close
		if gz != nil {
			closeWriter = func() error { return errors.Join(t.Close(), gz.Close()) }
		}
		record = func(name string, info source.WriteInfo) (io.Writer, error) {
			header := &tar.Header{Name: name, Mode: int64(info.Mode.Perm()), Size: info.Size,
				ModTime: info.Modified, Typeflag: tar.TypeReg, Format: tar.FormatPAX}
			if info.Mode.IsDir() {
				header.Name += "/"
				header.Typeflag, header.Size = tar.TypeDir, 0
			}
			return t, t.WriteHeader(header)
		}
	default:
		return nil, 0, ErrInvalid
	}
	p := packer{ctx: ctx, options: options, record: record, buffer: make([]byte, 128<<10)}
	for _, item := range selected {
		parent, err := disk.OpenWriteDir(source.FilesArea, relative(path.Dir(item.Path)))
		if err != nil {
			return nil, 0, err
		}
		err = p.node(parent, path.Base(item.Path), item.Path, item.Name)
		parent.Close()
		if err != nil {
			return nil, 0, err
		}
	}
	if err := closeWriter(); err != nil {
		return nil, 0, err
	}
	return p.inputs, p.copied, nil
}

type packer struct {
	ctx     context.Context
	options PackOptions
	record  recordWriter
	buffer  []byte
	inputs  []Input
	copied  int64
}

func (p *packer) node(parent *source.WriteDir, base, canonical, member string) error {
	if len(p.inputs) >= maxEntries {
		return ErrLimit
	}
	if err := p.tick(canonical, 0); err != nil {
		return err
	}
	if p.options.Authorize != nil {
		if err := p.options.Authorize(canonical); err != nil {
			return err
		}
	}
	before, err := parent.Stat(base)
	if err != nil {
		return err
	}
	if !before.Mode.IsDir() && !before.Mode.IsRegular() {
		return ErrInvalid
	}
	if _, err := MemberPath(member, before.Mode.IsDir()); err != nil {
		return err
	}
	p.inputs = append(p.inputs, Input{Path: canonical, Info: before})
	writer, err := p.record(member, before)
	if err != nil {
		return err
	}
	if before.Mode.IsDir() {
		if err := p.directory(parent, base, canonical, member, before); err != nil {
			return err
		}
	} else if err := p.file(parent, base, canonical, writer, before); err != nil {
		return err
	}
	after, err := parent.Stat(base)
	if err != nil || !before.SameRevision(after) {
		return errors.Join(ErrChanged, err)
	}
	return nil
}

func (p *packer) directory(parent *source.WriteDir, base, canonical, member string, expected source.WriteInfo) error {
	dir, err := parent.OpenDir(base)
	if err != nil {
		return err
	}
	defer dir.Close()
	info, err := dir.Self()
	if err != nil || !expected.SameRevision(info) {
		return errors.Join(ErrChanged, err)
	}
	names, err := dir.ReadNames()
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := p.node(dir, name, path.Join(canonical, name), path.Join(member, name)); err != nil {
			return err
		}
	}
	return nil
}

func (p *packer) file(parent *source.WriteDir, base, canonical string, writer io.Writer, expected source.WriteInfo) error {
	file, err := parent.Open(base)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := source.WriteFileInfo(file)
	if err != nil || !expected.SameRevision(info) {
		return errors.Join(ErrChanged, err)
	}
	return copySized(writer, file, expected.Size, p.buffer, func(n int) error { return p.tick(canonical, n) })
}

func (p *packer) tick(name string, n int) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	p.copied += int64(n)
	if p.options.Checkpoint != nil {
		return p.options.Checkpoint(name, p.copied, 0, false)
	}
	return nil
}

func copySized(dst io.Writer, src io.Reader, size int64, buffer []byte, step func(int) error) error {
	for size > 0 {
		n, err := io.ReadFull(src, buffer[:min(int64(len(buffer)), size)])
		if err != nil {
			return err
		}
		if written, err := dst.Write(buffer[:n]); err != nil {
			return err
		} else if written != n {
			return io.ErrShortWrite
		}
		size -= int64(n)
		if err := step(n); err != nil {
			return err
		}
	}
	return nil
}

func relative(canonical string) string {
	if canonical == "/" {
		return "."
	}
	return strings.TrimPrefix(canonical, "/")
}

func InspectInput(disk *source.Source, name string) (source.WriteInfo, error) {
	if name == "/" {
		return source.WriteInfo{}, fs.ErrInvalid
	}
	parent, err := disk.OpenWriteDir(source.FilesArea, relative(path.Dir(name)))
	if err != nil {
		return source.WriteInfo{}, err
	}
	defer parent.Close()
	return parent.Stat(path.Base(name))
}

func OpenInput(disk *source.Source, name string) (*os.File, source.WriteInfo, error) {
	parent, err := disk.OpenWriteDir(source.FilesArea, relative(path.Dir(name)))
	if err != nil {
		return nil, source.WriteInfo{}, err
	}
	defer parent.Close()
	file, err := parent.Open(path.Base(name))
	if err != nil {
		return nil, source.WriteInfo{}, err
	}
	info, err := source.WriteFileInfo(file)
	if err != nil {
		file.Close()
		return nil, source.WriteInfo{}, err
	}
	return file, info, nil
}

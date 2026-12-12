package archive

import (
	"context"
	"errors"
	"io"
	"os"
	"sort"

	"finder.local/backend/internal/source"
)

type Listing struct {
	Format    string  `json:"format"`
	Entries   []Entry `json:"entries"`
	TotalSize int64   `json:"totalSize"`
}

type Entry struct {
	Path      string `json:"path"`
	Directory bool   `json:"directory"`
	Size      int64  `json:"size"`
}

// List validates metadata without opening ZIP, RAR or 7z file streams.
// Sequential formats have a separate preview traversal budget.
// The root itself is omitted. Parents sort before their children.
func List(ctx context.Context, file *os.File, size int64, format string) (Listing, error) {
	x := extractor{ctx: ctx, options: ExtractOptions{Budget: ^uint64(0)}}
	const maxTraversal = 512 << 20
	if format == TGZ {
		x.options.Budget = maxTraversal
		if size > maxTraversal+maxMetadata {
			return Listing{}, ErrLimit
		}
	}
	if err := x.read(file, size, format); err != nil {
		return Listing{}, err
	}
	l := Listing{Format: format, Entries: make([]Entry, 0, len(x.paths)), TotalSize: x.total}
	for name, e := range x.paths {
		if name != "." {
			l.Entries = append(l.Entries, e)
		}
	}
	sort.Slice(l.Entries, func(i, j int) bool { return l.Entries[i].Path < l.Entries[j].Path })
	return l, ctx.Err()
}

// Extract materializes a validated tree only in the caller's private stage.
func Extract(ctx context.Context, file *os.File, size int64, root *source.WriteDir, format string, options ExtractOptions) (int64, error) {
	if root == nil {
		return 0, ErrInvalid
	}
	x := extractor{ctx: ctx, root: root, options: options}
	if err := x.read(file, size, format); err != nil {
		return 0, err
	}
	return x.copied, x.finalizeDirectories()
}

type archiveInput struct {
	ctx  context.Context
	file *os.File
}

func (a archiveInput) ReadAt(p []byte, off int64) (int, error) {
	if err := a.ctx.Err(); err != nil {
		return 0, err
	}
	return a.file.ReadAt(p, off)
}

func (x *extractor) read(file *os.File, size int64, format string) error {
	if err := x.ctx.Err(); err != nil {
		return err
	}
	if file == nil || size <= 0 {
		return ErrInvalid
	}
	x.paths = make(map[string]Entry)
	x.dirs = make(map[string]directory)
	x.buffer = make([]byte, 128<<10)
	// Do not seek the caller's file or expose its name to any decoder.
	src := io.NewSectionReader(archiveInput{x.ctx, file}, 0, size)
	switch format {
	case ZIP:
		return x.zip(src)
	case TAR, TGZ:
		return x.tar(src, format == TGZ)
	case RAR:
		return x.rar(src)
	case SevenZip:
		return x.sevenZip(src)
	default:
		return ErrInvalid
	}
}

// copyBody requires an exact length AND a clean EOF. ReadFull/CopyN can
// swallow checksum errors returned alongside the final bytes.
func (x *extractor) copyBody(dst io.Writer, e entry, src io.Reader) error {
	remaining := e.size
	for {
		n, err := src.Read(x.buffer[:min(int64(len(x.buffer)), max(remaining, 1))])
		if err != nil && err != io.EOF {
			return errors.Join(ErrInvalid, err)
		}
		if int64(n) > remaining || (n == 0 && err == nil) {
			return ErrInvalid
		}
		if n > 0 {
			if written, werr := dst.Write(x.buffer[:n]); werr != nil {
				return werr
			} else if written != n {
				return io.ErrShortWrite
			}
			remaining -= int64(n)
			if err := x.tick(e.name, n); err != nil {
				return err
			}
		}
		if err == io.EOF {
			if remaining != 0 {
				return ErrInvalid
			}
			return nil
		}
	}
}

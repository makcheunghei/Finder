package archive

import (
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"
	"path"

	"finder.local/backend/internal/source"
)

// Member identifies an actual staged filesystem object and its content.
type Member struct {
	Name   string
	Info   source.WriteInfo
	Digest [32]byte
}

func Capture(ctx context.Context, parent *source.WriteDir, name string, checkpoint func() error) ([]Member, error) {
	var out []Member
	err := walkProof(ctx, parent, name, true, func(member Member) error {
		out = append(out, member)
		if checkpoint != nil {
			return checkpoint()
		}
		return nil
	}, checkpoint)
	return out, err
}

func Verify(ctx context.Context, parent *source.WriteDir, name string, expected []Member, renamed, hash bool) error {
	var next int
	err := walkProof(ctx, parent, name, hash, func(actual Member) error {
		if next >= len(expected) {
			return ErrChanged
		}
		member := expected[next]
		next++
		old, found := member.Info, actual.Info
		if member.Name != actual.Name || !old.Identity.Same(found.Identity) ||
			old.Mode != found.Mode || old.Size != found.Size || old.Links != found.Links ||
			!old.Modified.Equal(found.Modified) ||
			!(renamed && actual.Name == ".") && !old.Changed.Equal(found.Changed) ||
			hash && member.Digest != actual.Digest {
			return ErrChanged
		}
		return nil
	}, nil)
	if err == nil && next != len(expected) {
		err = ErrChanged
	}
	return err
}

func walkProof(ctx context.Context, parent *source.WriteDir, name string, hash bool, visit func(Member) error, checkpoint func() error) error {
	var buffer []byte
	if hash {
		buffer = make([]byte, 128<<10)
	}
	var walk func(*source.WriteDir, string, string) error
	walk = func(dir *source.WriteDir, child, relative string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if checkpoint != nil {
			if err := checkpoint(); err != nil {
				return err
			}
		}
		info, err := dir.Stat(child)
		if err != nil || !info.Identity.Known() {
			return errors.Join(ErrChanged, err)
		}
		entry := Member{Name: relative, Info: info}
		switch {
		case info.Mode.IsDir():
			if err := visit(entry); err != nil {
				return err
			}
			folder, err := dir.OpenDir(child)
			if err != nil {
				return err
			}
			defer folder.Close()
			pinned, err := folder.Self()
			if err != nil || !info.SameRevision(pinned) {
				return errors.Join(ErrChanged, err)
			}
			names, err := folder.ReadNames()
			if err != nil {
				return err
			}
			for _, sub := range names {
				if err := walk(folder, sub, path.Join(relative, sub)); err != nil {
					return err
				}
			}
		case info.Mode.IsRegular():
			if hash {
				f, err := dir.Open(child)
				if err != nil {
					return err
				}
				pinned, err := source.WriteFileInfo(f)
				if err != nil || !info.SameRevision(pinned) {
					f.Close()
					return errors.Join(ErrChanged, err)
				}
				h := sha256.New()
				err = copySized(h, f, info.Size, buffer, func(int) error {
					if checkpoint != nil {
						return checkpoint()
					}
					return ctx.Err()
				})
				f.Close()
				if err != nil {
					return err
				}
				h.Sum(entry.Digest[:0])
			}
			if err := visit(entry); err != nil {
				return err
			}
		default:
			return ErrInvalid
		}
		after, err := dir.Stat(child)
		if err != nil || !info.SameRevision(after) {
			return errors.Join(ErrChanged, err)
		}
		return nil
	}
	return walk(parent, name, ".")
}

// Discard recursively removes a private output. It restores write access to
// private directories that already received their final archive modes.
func Discard(parent *source.WriteDir, name string) error {
	info, err := parent.Stat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode.IsDir() {
		dir, err := parent.OpenDir(name)
		if err != nil {
			return err
		}
		defer dir.Close()
		if err := dir.SetMetadata(0700, info.Modified); err != nil {
			return err
		}
		names, err := dir.ReadNames()
		if err != nil {
			return err
		}
		for _, child := range names {
			if err := Discard(dir, child); err != nil {
				return err
			}
		}
		if err := dir.Sync(); err != nil {
			return err
		}
	}
	return parent.Remove(name, info)
}

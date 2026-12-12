package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"sync"
	"time"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
)

var errChanged = errors.New("transfer object changed")

type point struct {
	dir  *source.WriteDir
	name string
}

type node struct {
	Path        string
	Source      source.WriteInfo
	Stage       source.WriteInfo
	ContentHash [32]byte
	AttrHash    [32]byte
}

type manifest struct {
	Nodes       []node
	Bytes       int64
	ContentHash [32]byte
	AttrHash    [32]byte
}

type copier struct {
	ctx          context.Context
	task         jobs.Task
	from, to     string
	move         bool
	workers      treeWorkers
	buffers      sync.Pool
	mu           sync.Mutex
	progress     jobs.Progress
	lastProgress time.Time
	stop         error
}

func (c *copier) tick(relative string, n int) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stop != nil {
		return c.stop
	}
	c.progress.Copied += int64(n)
	if c.task.Checkpoint == nil || time.Since(c.lastProgress) < 50*time.Millisecond {
		return nil
	}
	c.lastProgress = time.Now()
	c.progress.Current = path.Join(c.from, relative)
	c.stop = c.task.Checkpoint(c.ctx, c.progress)
	return c.stop
}

func (c *copier) copy(src, dst point, relative string) ([]node, error) {
	if err := c.tick(relative, 0); err != nil {
		return nil, err
	}
	if err := authorizeTree(c.ctx, c.task, c.from, c.to, relative, c.move); err != nil {
		return nil, err
	}
	before, err := src.dir.Stat(src.name)
	if err != nil {
		return nil, err
	}
	if before.Mode&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
		return nil, fmt.Errorf("copy of privilege-bearing mode: %w", fs.ErrPermission)
	}
	var attrs []source.UserAttribute
	var content [32]byte
	var children [][]node
	switch {
	case before.Mode.IsDir():
		children, attrs, err = c.copyDir(src, dst, relative, before)
	case before.Mode.IsRegular():
		attrs, content, err = c.copyFile(src, dst, relative, before)
	case before.Mode&fs.ModeSymlink != 0:
		attrs, content, err = copyLink(src, dst, before)
	default:
		err = fs.ErrInvalid
	}
	if err != nil {
		return nil, err
	}
	after, err := src.dir.Stat(src.name)
	if err != nil || !before.SameRevision(after) {
		return nil, errors.Join(errChanged, err)
	}
	staged, err := dst.dir.Stat(dst.name)
	if err != nil {
		return nil, err
	}
	if !samePayloadMetadata(before, staged) {
		return nil, fmt.Errorf("staged metadata did not round trip: %w", errChanged)
	}
	entry := node{Path: relative, Source: before, Stage: staged, ContentHash: content, AttrHash: hashAttrs(attrs)}
	if len(children) == 0 {
		return []node{entry}, nil
	}
	total := 1
	for _, child := range children {
		total += len(child)
	}
	nodes := make([]node, 1, total)
	nodes[0] = entry
	for _, child := range children {
		nodes = append(nodes, child...)
	}
	return nodes, nil
}

func (c *copier) copyDir(src, dst point, relative string, before source.WriteInfo) ([][]node, []source.UserAttribute, error) {
	from, err := src.dir.OpenDir(src.name)
	if err != nil {
		return nil, nil, err
	}
	defer from.Close()
	opened, err := from.Self()
	if err != nil || !opened.SameRevision(before) {
		return nil, nil, errors.Join(errChanged, err)
	}
	if err := dst.dir.Mkdir(dst.name, 0700); err != nil {
		return nil, nil, err
	}
	to, err := dst.dir.OpenDir(dst.name)
	if err != nil {
		return nil, nil, err
	}
	defer to.Close()
	names, err := from.ReadNames()
	if err != nil {
		return nil, nil, err
	}
	children := make([][]node, len(names))
	if err := c.workers.each(len(names), func(i int) error {
		name := names[i]
		var err error
		children[i], err = c.copy(point{from, name}, point{to, name}, path.Join(relative, name))
		return err
	}); err != nil {
		return nil, nil, err
	}
	attrs, err := from.UserAttributes()
	if err != nil {
		return nil, nil, err
	}
	if err := to.SetUserAttributes(attrs); err != nil {
		return nil, nil, err
	}
	if err := to.SetMetadata(before.Mode, before.Modified); err != nil {
		return nil, nil, err
	}
	return children, attrs, to.Sync()
}

func treeBuffer(pool *sync.Pool) *[]byte {
	if cached := pool.Get(); cached != nil {
		return cached.(*[]byte)
	}
	buf := make([]byte, 256<<10)
	return &buf
}

func (c *copier) copyFile(src, dst point, relative string, before source.WriteInfo) ([]source.UserAttribute, [32]byte, error) {
	var digest [32]byte
	from, err := src.dir.Open(src.name)
	if err != nil {
		return nil, digest, err
	}
	defer from.Close()
	opened, err := source.WriteFileInfo(from)
	if err != nil || !opened.SameRevision(before) {
		return nil, digest, errors.Join(errChanged, err)
	}
	to, err := dst.dir.Create(dst.name, 0600)
	if err != nil {
		return nil, digest, err
	}
	defer to.Close()
	buffer := treeBuffer(&c.buffers)
	defer c.buffers.Put(buffer)
	h := sha256.New()
	write := io.MultiWriter(to, h)
	remaining := before.Size
	for remaining > 0 {
		n, err := io.ReadFull(from, (*buffer)[:min(int64(len(*buffer)), remaining)])
		if err != nil {
			return nil, digest, errors.Join(errChanged, err)
		}
		if _, err := write.Write((*buffer)[:n]); err != nil {
			return nil, digest, err
		}
		remaining -= int64(n)
		if err := c.tick(relative, n); err != nil {
			return nil, digest, err
		}
	}
	attrs, err := source.FileUserAttributes(from)
	if err != nil {
		return nil, digest, err
	}
	if err := source.SetFileUserAttributes(to, attrs); err != nil {
		return nil, digest, err
	}
	if err := source.SetFileWriteMetadata(to, before.Mode, before.Modified); err != nil {
		return nil, digest, err
	}
	h.Sum(digest[:0])
	return attrs, digest, to.Sync()
}

func copyLink(src, dst point, before source.WriteInfo) ([]source.UserAttribute, [32]byte, error) {
	value, err := src.dir.Readlink(src.name)
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("read symlink: %w", err)
	}
	attrs, err := src.dir.LinkUserAttributes(src.name)
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("read symlink attributes: %w", err)
	}
	if err := dst.dir.Symlink(value, dst.name); err != nil {
		return nil, [32]byte{}, fmt.Errorf("create symlink: %w", err)
	}
	if err := dst.dir.SetLinkUserAttributes(dst.name, attrs); err != nil {
		return nil, [32]byte{}, fmt.Errorf("write symlink attributes: %w", err)
	}
	if err := dst.dir.SetLinkTime(dst.name, before.Modified); err != nil {
		return nil, [32]byte{}, fmt.Errorf("write symlink timestamp: %w", err)
	}
	return attrs, sha256.Sum256([]byte(value)), nil
}

func hashAttrs(attrs []source.UserAttribute) [32]byte {
	h := sha256.New()
	for _, attr := range attrs {
		writeDigestField(h, []byte(attr.Name))
		writeDigestField(h, attr.Value)
	}
	var digest [32]byte
	h.Sum(digest[:0])
	return digest
}

func writeDigestField(h hash.Hash, raw []byte) {
	var length [8]byte
	binary.LittleEndian.PutUint64(length[:], uint64(len(raw)))
	_, _ = h.Write(length[:])
	_, _ = h.Write(raw)
}

func (m *manifest) aggregate() {
	content, attributes := sha256.New(), sha256.New()
	for _, entry := range m.Nodes {
		writeDigestField(content, []byte(entry.Path))
		writeDigestField(content, entry.ContentHash[:])
		writeDigestField(attributes, []byte(entry.Path))
		writeDigestField(attributes, entry.AttrHash[:])
	}
	content.Sum(m.ContentHash[:0])
	attributes.Sum(m.AttrHash[:0])
}

func samePayloadMetadata(a, b source.WriteInfo) bool {
	return a.Mode == b.Mode && a.Modified.Equal(b.Modified) && (a.Mode.IsDir() || a.Size == b.Size)
}

// verify checks exact directory membership, inode incarnations and revisions.
// Only the transferred root can have a ctime changed by rename.
func (m manifest) verify(ctx context.Context, root point, stage, moved, hashes, removal bool) error {
	workers := newTreeWorkers()
	return m.verifier(workers).walk(ctx, root, ".", stage, moved, hashes, removal)
}

type treeVerifier struct {
	nodes   map[string]node
	counts  map[string]int
	workers treeWorkers
	buffers sync.Pool
}

func (m manifest) verifier(workers treeWorkers) *treeVerifier {
	v := &treeVerifier{nodes: m.byPath(), counts: make(map[string]int), workers: workers}
	for _, entry := range m.Nodes {
		if entry.Path != "." {
			v.counts[path.Dir(entry.Path)]++
		}
	}
	return v
}

func (v *treeVerifier) walk(ctx context.Context, p point, relative string, stage, moved, hashes, removal bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entry, exists := v.nodes[relative]
	if !exists {
		return errChanged
	}
	expected := entry.Source
	if stage {
		expected = entry.Stage
	}
	info, err := p.dir.Stat(p.name)
	if err != nil {
		return errors.Join(errChanged, err)
	}
	if !stableMoved(expected, info) || !moved && !stableRevision(expected, info) {
		return errChanged
	}
	var attrs []source.UserAttribute
	var content [32]byte
	switch {
	case info.Mode.IsDir():
		dir, err := p.dir.OpenDir(p.name)
		if err != nil {
			return errors.Join(errChanged, err)
		}
		defer dir.Close()
		opened, err := dir.Self()
		if err != nil || !info.SameRevision(opened) {
			return errors.Join(errChanged, err)
		}
		if removal {
			if err := dir.CheckRemoval(); err != nil {
				return err
			}
		}
		names, err := dir.ReadNames()
		if err != nil {
			return err
		}
		if len(names) != v.counts[relative] {
			return errChanged
		}
		if err := v.workers.each(len(names), func(i int) error {
			name := names[i]
			return v.walk(ctx, point{dir, name}, path.Join(relative, name), stage, false, hashes, removal)
		}); err != nil {
			return err
		}
		if hashes {
			attrs, err = dir.UserAttributes()
			if err != nil {
				return err
			}
		}
	case hashes && info.Mode.IsRegular():
		buffer := treeBuffer(&v.buffers)
		attrs, content, err = hashFile(ctx, p, info, *buffer)
		v.buffers.Put(buffer)
	case hashes && info.Mode&fs.ModeSymlink != 0:
		var value string
		value, err = p.dir.Readlink(p.name)
		if err == nil {
			attrs, err = p.dir.LinkUserAttributes(p.name)
		}
		content = sha256.Sum256([]byte(value))
	}
	if err != nil {
		return err
	}
	if hashes && (content != entry.ContentHash || hashAttrs(attrs) != entry.AttrHash) {
		return errChanged
	}
	after, err := p.dir.Stat(p.name)
	if err != nil || !after.SameRevision(info) {
		return errors.Join(errChanged, err)
	}
	return nil
}

func hashFile(ctx context.Context, point point, before source.WriteInfo, buffer []byte) ([]source.UserAttribute, [32]byte, error) {
	var digest [32]byte
	file, err := point.dir.Open(point.name)
	if err != nil {
		return nil, digest, err
	}
	defer file.Close()
	opened, err := source.WriteFileInfo(file)
	if err != nil || !before.SameRevision(opened) {
		return nil, digest, errors.Join(errChanged, err)
	}
	h := sha256.New()
	for remaining := before.Size; remaining > 0; {
		if err := ctx.Err(); err != nil {
			return nil, digest, err
		}
		n, err := io.ReadFull(file, buffer[:min(int64(len(buffer)), remaining)])
		if err != nil {
			return nil, digest, errors.Join(errChanged, err)
		}
		_, _ = h.Write(buffer[:n])
		remaining -= int64(n)
	}
	attrs, err := source.FileUserAttributes(file)
	h.Sum(digest[:0])
	return attrs, digest, err
}

func authorizeTree(ctx context.Context, task jobs.Task, from, to, relative string, move bool) error {
	if task.Authorize == nil {
		return nil
	}
	required := policy.View | policy.Download
	if move {
		required |= policy.Delete
	}
	if err := task.Authorize(ctx, task.Item.FromSource, path.Join(from, relative), required); err != nil {
		return err
	}
	return task.Authorize(ctx, task.Item.ToSource, path.Join(to, relative), policy.Create)
}

func wipeStage(p point) error {
	info, err := p.dir.Stat(p.name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode.IsDir() {
		dir, err := p.dir.OpenDir(p.name)
		if err != nil {
			return err
		}
		defer dir.Close()
		// This tree was created privately by the transfer and is unpublished.
		if err := dir.SetMetadata(info.Mode|0700, info.Modified); err != nil {
			return err
		}
		names, err := dir.ReadNames()
		if err != nil {
			return err
		}
		for _, name := range names {
			if err := wipeStage(point{dir, name}); err != nil {
				return err
			}
		}
	}
	return p.dir.Remove(p.name, info)
}

func openPoint(disk *source.Source, area source.WriteArea, name string) (point, error) {
	dir, err := disk.OpenWriteDir(area, relativePath(path.Dir(name)))
	if err != nil {
		return point{}, err
	}
	return point{dir, path.Base(name)}, nil
}

func relativePath(name string) string {
	if name == "/" || name == "." {
		return "."
	}
	if name[0] == '/' {
		return name[1:]
	}
	return name
}

func statExists(p point) (source.WriteInfo, bool, error) {
	info, err := p.dir.Stat(p.name)
	if errors.Is(err, os.ErrNotExist) {
		return source.WriteInfo{}, false, nil
	}
	return info, err == nil, err
}

// verifyRemainder is used only after a durable full verification. Directory
// timestamps may have changed when earlier verified children were removed.
func (m manifest) verifyRemainder(ctx context.Context, root point, relative string) error {
	index := m.byPath()
	buffer := make([]byte, 256<<10)
	var walk func(point, string) error
	walk = func(p point, name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := p.dir.Stat(p.name)
		if err != nil {
			return err
		}
		entry, known := index[name]
		if !known || !stableObject(entry.Source, info) || info.Mode != entry.Source.Mode {
			return errChanged
		}
		switch {
		case info.Mode.IsDir():
			dir, err := p.dir.OpenDir(p.name)
			if err != nil {
				return err
			}
			defer dir.Close()
			attrs, err := dir.UserAttributes()
			if err != nil || hashAttrs(attrs) != entry.AttrHash {
				return errors.Join(errChanged, err)
			}
			names, err := dir.ReadNames()
			if err != nil {
				return err
			}
			for _, child := range names {
				if err := walk(point{dir, child}, path.Join(name, child)); err != nil {
					return err
				}
			}
		case info.Mode.IsRegular():
			attrs, digest, err := hashFile(ctx, p, info, buffer)
			if err != nil || !samePayloadMetadata(entry.Source, info) || digest != entry.ContentHash || hashAttrs(attrs) != entry.AttrHash {
				return errors.Join(errChanged, err)
			}
		case info.Mode&fs.ModeSymlink != 0:
			link, err := p.dir.Readlink(p.name)
			if err != nil {
				return err
			}
			attrs, err := p.dir.LinkUserAttributes(p.name)
			if err != nil || !samePayloadMetadata(entry.Source, info) || sha256.Sum256([]byte(link)) != entry.ContentHash || hashAttrs(attrs) != entry.AttrHash {
				return errors.Join(errChanged, err)
			}
		}
		return nil
	}
	return walk(root, relative)
}

func (m manifest) byPath() map[string]node {
	index := make(map[string]node, len(m.Nodes))
	for _, entry := range m.Nodes {
		index[entry.Path] = entry
	}
	return index
}

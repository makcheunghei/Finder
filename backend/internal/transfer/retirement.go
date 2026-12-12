package transfer

import (
	"errors"
	"io/fs"
	"path"
	"strconv"
	"strings"

	"finder.local/backend/internal/source"
)

func retirementName(park point) string { return park.name + "-retire" }

// A writer may still hold an open fd for a directory inside the parked tree.
// Take each leaf into a separate private directory before unlinking it. This
// allows the inode check to happen after the untrusted pathname stops being
// writable through that dirfd.
func (o *operation) removeVerified(park point) error {
	area := retirementName(park)
	if err := park.dir.Mkdir(area, 0700); err != nil {
		return err
	}
	dir, err := park.dir.OpenDir(area)
	if err != nil {
		return err
	}
	defer dir.Close()
	index := make(map[string]int, len(o.p.Tree.Nodes))
	for i, entry := range o.p.Tree.Nodes {
		index[entry.Path] = i
	}
	var walk func(point, string) error
	walk = func(p point, name string) error {
		info, err := p.dir.Stat(p.name)
		if err != nil {
			return err
		}
		i, known := index[name]
		if !known || !stableObject(o.p.Tree.Nodes[i].Source, info) {
			return errChanged
		}
		if info.Mode.IsDir() {
			child, err := p.dir.OpenDir(p.name)
			if err != nil {
				return err
			}
			defer child.Close()
			opened, err := child.Self()
			if err != nil || !stableObject(info, opened) {
				return errors.Join(errChanged, err)
			}
			names, err := child.ReadNames()
			if err != nil {
				return err
			}
			for _, sub := range names {
				if err := walk(point{child, sub}, path.Join(name, sub)); err != nil {
					return err
				}
			}
			if err := child.Sync(); err != nil {
				return err
			}
		}
		if name == "." {
			return nil
		}
		slot := strconv.Itoa(i)
		if err := p.dir.RenameNoReplace(p.name, dir, slot); err != nil {
			return err
		}
		actual, err := dir.Stat(slot)
		if err != nil || !stableObject(info, actual) {
			return errors.Join(errChanged, err)
		}
		return dir.Remove(slot, actual)
	}
	if err := walk(park, "."); err != nil {
		return err
	}
	if err := removeRetirementDir(park, dir); err != nil {
		return err
	}
	// rmdir of the original root is the final emptiness check. Its parent
	// is private and has never been available through an open source dirfd.
	info, err := park.dir.Stat(park.name)
	if err != nil || !stableObject(o.p.Origin, info) {
		return errors.Join(errChanged, err)
	}
	return park.dir.Remove(park.name, info)
}

func (o *operation) recoverRetirement(park point) error {
	dir, err := park.dir.OpenDir(retirementName(park))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := dir.ReadNames()
	if err != nil {
		return err
	}
	for _, slot := range entries {
		i, err := strconv.Atoi(slot)
		if err != nil || i <= 0 || i >= len(o.p.Tree.Nodes) {
			return errors.New("unexpected entry in private retirement directory")
		}
		entry := o.p.Tree.Nodes[i]
		info, err := dir.Stat(slot)
		if err != nil {
			return err
		}
		parent, err := park.dir.OpenDir(park.name)
		if err != nil {
			return err
		}
		err = returnRetiredNode(point{dir, slot}, parent, entry.Path, info)
		parent.Close()
		if err != nil {
			return err
		}
	}
	return removeRetirementDir(park, dir)
}

func returnRetiredNode(from point, root *source.WriteDir, relative string, info source.WriteInfo) error {
	parent := root
	for component := range strings.SplitSeq(path.Dir(relative), "/") {
		if component == "." {
			break
		}
		next, err := parent.OpenDir(component)
		if parent != root {
			parent.Close()
		}
		if err != nil {
			// An external dirfd may have moved the original parent. Keep
			// the recovered entry in the root of the surviving source tree.
			parent = root
			break
		}
		parent = next
	}
	if parent != root {
		defer parent.Close()
	}
	_, err := restoreName(from, point{parent, path.Base(relative)}, info, "recovered ")
	return err
}

func removeRetirementDir(park point, dir *source.WriteDir) error {
	if err := dir.Sync(); err != nil {
		return err
	}
	info, err := dir.Self()
	if err != nil {
		return err
	}
	if err := park.dir.Remove(retirementName(park), info); err != nil {
		return err
	}
	return park.dir.Sync()
}

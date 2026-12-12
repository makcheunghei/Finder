package trash

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strconv"
	"strings"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
)

type cleanupNode struct {
	Path string
	Info source.WriteInfo
}

func validCleanupID(id string) bool {
	return id != "." && fs.ValidPath(id) && !strings.ContainsAny(id, "/\\\x00") &&
		!strings.HasPrefix(id, ".purge-")
}

func inventoryCleanup(ctx context.Context, parent *source.WriteDir, name, relative string, info source.WriteInfo,
	nodes *[]cleanupNode, root string, guard func(string) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validObject(info) || !info.Identity.Known() {
		return ErrCleanupChanged
	}
	*nodes = append(*nodes, cleanupNode{Path: relative, Info: info})
	if !info.Mode.IsDir() {
		return nil
	}
	dir, err := parent.OpenDir(name)
	if err != nil {
		return normalizePathErr(err)
	}
	defer dir.Close()
	opened, err := dir.Self()
	if err != nil || !sameRevision(info, opened, true) {
		return ErrCleanupChanged
	}
	names, err := dir.ReadNames()
	if err != nil {
		return err
	}
	for _, child := range names {
		rel := path.Join(relative, child)
		if guard != nil {
			if err := guard(path.Join(root, rel)); err != nil {
				return err
			}
		}
		meta, err := dir.Stat(child)
		if err != nil {
			return normalizePathErr(err)
		}
		if err := inventoryCleanup(ctx, dir, child, rel, meta, nodes, root, guard); err != nil {
			return err
		}
	}
	current, err := dir.Self()
	if err != nil || !sameRevision(opened, current, true) {
		return ErrCleanupChanged
	}
	return nil
}

func authorizeCleanup(req CleanupRequest, nodes []cleanupNode) error {
	if req.Retention {
		return nil
	}
	for _, node := range nodes {
		if err := req.Authorize(path.Join(req.Target.Path, node.Path), policy.View|policy.Delete); err != nil {
			return err
		}
	}
	return nil
}

type cleanupTree struct {
	service  Service
	vault    *source.WriteDir
	plan     cleanupPlan
	children map[string][]int
	guard    func(string) error
}

func (s Service) removeCleanup(ctx context.Context, p cleanupPlan, guard func(string) error) (CleanupResult, error) {
	result := CleanupResult{Started: true}
	if guard != nil {
		if err := guard(p.target.Path); err != nil {
			return result, err
		}
	}
	vault, err := s.cleanupVault(p)
	if err != nil {
		return result, errors.Join(ErrPending, err)
	}
	defer vault.Close()
	tree := cleanupTree{service: s, vault: vault, plan: p, children: make(map[string][]int), guard: guard}
	if len(p.nodes) == 0 || p.nodes[0].Path != "." {
		return result, s.recordCleanupReview(ctx, p, ErrCleanupChanged)
	}
	for i, node := range p.nodes[1:] {
		if node.Path == "." || !fs.ValidPath(node.Path) {
			return result, s.recordCleanupReview(ctx, p, ErrCleanupChanged)
		}
		tree.children[path.Dir(node.Path)] = append(tree.children[path.Dir(node.Path)], i+1)
	}
	_, originalPresent, err := statEntry(vault, p.target.ID)
	if err != nil {
		return result, errors.Join(ErrPending, err)
	}
	if originalPresent {
		// A writer which reused the public Trash ID after quarantine must
		// not have their new object deleted or hidden by this receipt.
		return result, s.recordCleanupReview(ctx, p, ErrCleanupChanged)
	}
	if err := tree.remove(vault, p.quarantine(), 0); err != nil {
		var denied *cleanupGuardError
		if errors.As(err, &denied) {
			return result, denied.error
		}
		if errors.Is(err, ErrCleanupChanged) {
			return result, s.recordCleanupReview(ctx, p, err)
		}
		return result, errors.Join(ErrPending, err)
	}
	if err := vault.Sync(); err != nil {
		return result, errors.Join(ErrPending, err)
	}
	if err := s.at(AfterCleanupSync); err != nil {
		return result, errors.Join(ErrPending, err)
	}
	var changed bool
	err = store.Write(ctx, s.DB.Writer, func(tx *sql.Tx) error {
		current, err := readCleanupPlan(ctx, tx, p.target.ID)
		if err != nil {
			return err
		}
		if current.key != p.key || current.state != "removing" && current.state != "done" {
			return ErrCleanupReview
		}
		if current.state == "done" {
			return nil
		}
		updated, err := tx.ExecContext(ctx, `UPDATE finder_trash SET state='purged',vault_path=NULL
WHERE id=? AND user_id=? AND source_name=? AND original_path=? AND generation=? AND deleted_ns=?
  AND state='trashed' AND vault_path=id`, p.target.ID, p.target.OwnerID, p.target.Source, p.target.Path,
			p.target.Generation, p.target.DeletedNS)
		if err != nil {
			return err
		}
		n, err := updated.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			// Account removal can cascade the row. A surviving but different
			// row needs review before the cleanup receipt can be closed.
			err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM finder_trash WHERE id=?)`,
				p.target.ID).Scan(&changed)
			if err != nil {
				return err
			}
			if changed {
				return markCleanupReview(ctx, tx, p, "trash row changed during cleanup")
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE finder_trash_cleanup SET state='done',nodes='[]' WHERE trash_id=? AND op_key=?`, p.target.ID, p.key)
		return err
	})
	if err != nil {
		return result, errors.Join(ErrPending, err)
	}
	if changed {
		return result, ErrCleanupReview
	}
	result.Removed = true
	return result, nil
}

func (s Service) recordCleanupReview(ctx context.Context, p cleanupPlan, cause error) error {
	err := store.Write(ctx, s.DB.Writer, func(tx *sql.Tx) error {
		return markCleanupReview(ctx, tx, p, cause.Error())
	})
	if err != nil {
		return errors.Join(ErrPending, err)
	}
	return ErrCleanupReview
}

type cleanupGuardError struct{ error }

func (t cleanupTree) check(i int) error {
	if t.guard != nil {
		if err := t.guard(path.Join(t.plan.target.Path, t.plan.nodes[i].Path)); err != nil {
			return &cleanupGuardError{err}
		}
	}
	return nil
}

func (t cleanupTree) remove(parent *source.WriteDir, name string, i int) error {
	if err := t.check(i); err != nil {
		return err
	}
	node := t.plan.nodes[i]
	actual, present, err := statEntry(parent, name)
	if err != nil {
		return cleanupStatError(err)
	}
	slot := t.plan.quarantine() + "-" + strconv.Itoa(i)
	var slotted source.WriteInfo
	var inSlot bool
	if i != 0 {
		slotted, inSlot, err = statEntry(t.vault, slot)
		if err != nil {
			return cleanupStatError(err)
		}
	}
	switch {
	case inSlot:
		if present || !cleanupMovedMatch(node.Info, slotted) {
			return ErrCleanupChanged
		}
		return t.unlink(t.vault, slot, slotted, i)
	case !present:
		// Absence is part of the replay protocol only after the root was
		// quarantined and its directory sync was durably acknowledged.
		return nil
	case !stableObject(node.Info, actual):
		return ErrCleanupChanged
	}
	if actual.Mode.IsDir() {
		if err := t.removeChildren(parent, name, i, actual); err != nil {
			return err
		}
	} else if i == 0 && !sameRenamedObject(node.Info, actual, false) ||
		i != 0 && !actual.Mode.IsDir() && !sameRevision(node.Info, actual, false) {
		return ErrCleanupChanged
	}
	if i == 0 {
		return t.unlink(t.vault, name, actual, i)
	}
	// Move the leaf beyond the reach of a writer holding an open descriptor
	// for a formerly public directory, then check the inode that really moved.
	if err := t.check(i); err != nil {
		return err
	}
	if err := parent.RenameNoReplace(name, t.vault, slot); err != nil {
		return cleanupStatError(err)
	}
	moved, err := t.vault.Stat(slot)
	if err != nil || !cleanupMovedMatch(node.Info, moved) {
		return errors.Join(ErrCleanupChanged, err)
	}
	if err := errors.Join(parent.Sync(), t.vault.Sync()); err != nil {
		return err
	}
	return t.unlink(t.vault, slot, moved, i)
}

func (t cleanupTree) removeChildren(parent *source.WriteDir, name string, i int, identity source.WriteInfo) error {
	dir, err := parent.OpenDir(name)
	if err != nil {
		return cleanupStatError(err)
	}
	defer dir.Close()
	opened, err := dir.Self()
	if err != nil || !stableObject(identity, opened) {
		return errors.Join(ErrCleanupChanged, err)
	}
	indexes := t.children[t.plan.nodes[i].Path]
	known := make(map[string]struct{}, len(indexes))
	for _, index := range indexes {
		known[path.Base(t.plan.nodes[index].Path)] = struct{}{}
	}
	names, err := dir.ReadNames()
	if err != nil {
		return err
	}
	for _, child := range names {
		if _, ok := known[child]; !ok {
			return fmt.Errorf("%w: unexpected directory member", ErrCleanupChanged)
		}
	}
	for _, index := range indexes {
		if err := t.remove(dir, path.Base(t.plan.nodes[index].Path), index); err != nil {
			return err
		}
	}
	return dir.Sync()
}

func (t cleanupTree) unlink(dir *source.WriteDir, name string, actual source.WriteInfo, i int) error {
	if err := t.check(i); err != nil {
		return err
	}
	if err := dir.Remove(name, actual); err != nil {
		return cleanupStatError(err)
	}
	return t.service.at(AfterCleanupUnlink)
}

func cleanupMovedMatch(saved, actual source.WriteInfo) bool {
	if saved.Mode.IsDir() {
		// Descendant unlinks legitimately change the parent revision.
		return stableObject(saved, actual)
	}
	return sameRenamedObject(saved, actual, false)
}

func cleanupStatError(err error) error {
	switch normalizePathErr(err) {
	case ErrForbidden, ErrNotFound:
		return errors.Join(ErrCleanupChanged, err)
	default:
		return err
	}
}

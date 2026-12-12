package trash

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
)

type rowReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type operation struct {
	key, job, owner, kind, source    string
	original, requested, visible, id string
	state, recovery, replaced        string
	object, moved, parent, vault     source.WriteInfo
}

func readOperation(ctx context.Context, db rowReader, key string) (operation, error) {
	op := operation{key: key}
	var object, parent, vault string
	var moved sql.NullString
	err := db.QueryRowContext(ctx, `
SELECT job_id, owner_id, kind, source_name, original_path, requested_path, visible_path,
       trash_id, replaced_id, object, parent_object, vault_object, moved_object, state, recovery_path
FROM finder_trash_ops WHERE op_key=?`, key).Scan(&op.job, &op.owner, &op.kind, &op.source,
		&op.original, &op.requested, &op.visible, &op.id, &op.replaced, &object, &parent, &vault, &moved, &op.state, &op.recovery)
	if err != nil {
		return op, err
	}
	if err := errors.Join(json.Unmarshal([]byte(object), &op.object),
		json.Unmarshal([]byte(parent), &op.parent), json.Unmarshal([]byte(vault), &op.vault)); err != nil {
		return op, err
	}
	if moved.Valid {
		err = json.Unmarshal([]byte(moved.String), &op.moved)
	}
	return op, err
}

func (op operation) result() Entry {
	return Entry{ID: op.id, ReplacedID: op.replaced, OwnerID: op.owner, Source: op.source, OriginalPath: op.original,
		Path: op.visible, Size: op.moved.Size, IsDir: op.moved.Mode.IsDir(), Metadata: op.moved, Parent: op.parent}
}

func (op operation) matches(next operation) bool {
	return op.owner == next.owner && op.job == next.job && op.kind == next.kind &&
		op.source == next.source && op.original == next.original && op.requested == next.requested &&
		(op.kind == "put" || op.id == next.id)
}

func (s Service) prepare(ctx context.Context, plan operation) (operation, bool, error) {
	var ready operation
	var fresh bool
	err := store.Write(ctx, s.DB.Writer, func(tx *sql.Tx) error {
		existing, err := readOperation(ctx, tx, plan.key)
		if err == nil {
			if !existing.matches(plan) {
				return ErrConflict
			}
			ready = existing
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var exists int
		if err := tx.QueryRowContext(ctx, "SELECT 1 FROM users WHERE id=?", plan.owner).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrForbidden
			}
			return err
		}
		if plan.kind == "restore" {
			result, err := tx.ExecContext(ctx, `UPDATE finder_trash SET state='restoring'
WHERE id=? AND user_id=? AND state='trashed' AND source_name=? AND original_path=? AND vault_path=?
 AND NOT EXISTS (SELECT 1 FROM finder_trash_cleanup
   WHERE trash_id IN (?,?) AND state IN ('removing','review'))`,
				plan.id, plan.owner, plan.source, plan.original, plan.id, plan.id, plan.replaced)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return ErrConflict
			}
		}
		object, err := json.Marshal(plan.object)
		if err != nil {
			return err
		}
		parent, err := json.Marshal(plan.parent)
		if err != nil {
			return err
		}
		vault, err := json.Marshal(plan.vault)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO finder_trash_ops(
  op_key, job_id, owner_id, kind, source_name, original_path, requested_path, visible_path,
  trash_id, replaced_id, object, parent_object, vault_object, prepared_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, plan.key, plan.job, plan.owner, plan.kind, plan.source,
			plan.original, plan.requested, plan.visible, plan.id, plan.replaced, string(object), string(parent), string(vault), s.now().UnixNano()); err != nil {
			return err
		}
		if plan.kind == "put" {
			if err := guardShares(ctx, tx, plan); err != nil {
				return err
			}
		}
		plan.state = "pending"
		ready, fresh = plan, true
		return nil
	})
	return ready, fresh, err
}

func guardShares(ctx context.Context, tx *sql.Tx, op operation) error {
	// An ancestor share still refers to its own directory. A share rooted at
	// this path or one of its children must never open a later replacement.
	if _, err := tx.ExecContext(ctx, `INSERT INTO finder_trash_share_guards(op_key, hash)
SELECT ?, hash FROM shares WHERE source=? AND (path=? OR substr(path, 1, length(?)+1)=?||'/')`,
		op.key, op.source, op.original, op.original, op.original); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO finder_disabled_shares(hash, trash_pending)
SELECT hash, 1 FROM finder_trash_share_guards WHERE op_key=?
ON CONFLICT(hash) DO NOTHING`, op.key)
	return err
}

func releaseShareGuards(ctx context.Context, tx *sql.Tx, op operation, committed bool) error {
	var err error
	if committed {
		_, err = tx.ExecContext(ctx, `UPDATE finder_disabled_shares SET trash_pending=0
WHERE hash IN (SELECT hash FROM finder_trash_share_guards WHERE op_key=?)`, op.key)
	} else {
		_, err = tx.ExecContext(ctx, `DELETE FROM finder_disabled_shares WHERE trash_pending=1
AND hash IN (SELECT hash FROM finder_trash_share_guards WHERE op_key=?)
AND NOT EXISTS (SELECT 1 FROM finder_trash_share_guards g WHERE g.hash=finder_disabled_shares.hash AND g.op_key<>?)`,
			op.key, op.key)
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM finder_trash_share_guards WHERE op_key=?", op.key)
	return err
}

func clearPending(ctx context.Context, tx *sql.Tx, op operation, invalidateShare bool) error {
	if op.kind == "put" {
		if err := releaseShareGuards(ctx, tx, op, invalidateShare); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE finder_trash SET state='trashed'
WHERE id=? AND user_id=? AND state='restoring'`, op.id, op.owner); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM finder_trash_ops WHERE op_key=? AND state='pending'", op.key)
	return err
}

func (s Service) finalize(ctx context.Context, tx *sql.Tx, op operation, moved source.WriteInfo) error {
	data, err := json.Marshal(moved)
	if err != nil {
		return err
	}
	if op.kind == "put" {
		if err := s.recordTrash(ctx, tx, op, moved, data); err != nil {
			return err
		}
	} else {
		result, err := tx.ExecContext(ctx, `UPDATE finder_trash SET state='restored'
WHERE id=? AND user_id=? AND state='restoring'`, op.id, op.owner)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrUncertain
		}
	}
	_, err = tx.ExecContext(ctx, "UPDATE finder_trash_ops SET state='done',moved_object=? WHERE op_key=?", string(data), op.key)
	return err
}

func (s Service) recordTrash(ctx context.Context, tx *sql.Tx, op operation, moved source.WriteInfo, data []byte) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO finder_trash(
id,user_id,source_name,original_path,deleted_ns,size,is_dir,vault_path,inode,generation,job_id)
VALUES(?,?,?,?,?,?,?,?,?,?,(SELECT id FROM finder_jobs WHERE id=? AND user_id=?))`,
		op.id, op.owner, op.source, op.original, s.now().UnixNano(), moved.Size, moved.Mode.IsDir(),
		op.id, inodeString(moved.Identity.Inode), string(data), op.job, op.owner); err != nil {
		return err
	}
	return releaseShareGuards(ctx, tx, op, true)
}

func Lookup(ctx context.Context, db rowReader, ownerID, trashID string) (Entry, error) {
	var entry Entry
	var generation sql.NullString
	err := db.QueryRowContext(ctx, `SELECT id,user_id,source_name,original_path,size,is_dir,state,
  coalesce(vault_path,''),generation FROM finder_trash t WHERE user_id=? AND id=?
  AND NOT EXISTS (SELECT 1 FROM finder_trash_cleanup c WHERE c.trash_id=t.id AND c.state IN ('removing','review'))`, ownerID, trashID).
		Scan(&entry.ID, &entry.OwnerID, &entry.Source, &entry.OriginalPath, &entry.Size,
			&entry.IsDir, &entry.state, &entry.vault, &generation)
	if errors.Is(err, sql.ErrNoRows) || err == nil && entry.state != "trashed" {
		return Entry{}, ErrNotFound
	}
	if err != nil {
		return Entry{}, err
	}
	entry.Path = entry.OriginalPath
	entry.recorded = generation.Valid && json.Unmarshal([]byte(generation.String), &entry.Metadata) == nil
	return entry, nil
}

func (s Service) Lookup(ctx context.Context, ownerID, trashID string) (Entry, error) {
	return Lookup(ctx, s.DB.Reader, ownerID, trashID)
}

func (s Service) ownedOperation(ctx context.Context, key Key, owner string) (operation, error) {
	id, err := key.value()
	if err != nil {
		return operation{}, err
	}
	op, err := readOperation(ctx, s.DB.Reader, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && op.owner != owner {
		return operation{}, ErrNotFound
	}
	return op, err
}

// Receipt returns only a committed publication and never touches the filesystem.
func (s Service) Receipt(ctx context.Context, key Key, owner string) (Entry, error) {
	op, err := s.ownedOperation(ctx, key, owner)
	if err != nil {
		return Entry{}, err
	}
	switch op.state {
	case "done":
		return op.result(), nil
	case "returned", "recovered":
		return Entry{}, op.recoveryConflict()
	default:
		return Entry{}, ErrPending
	}
}

// Reconcile records an earlier rename or clears an unstarted intent. It is
// safe during cancellation because it does not initiate a publication.
func (s Service) Reconcile(ctx context.Context, key Key, owner string) (Entry, error) {
	op, err := s.ownedOperation(ctx, key, owner)
	if err != nil {
		return Entry{}, err
	}
	return s.apply(ctx, op, false, true, nil)
}

func (op operation) recoveryConflict() *Conflict {
	conflict := &Conflict{Source: op.source, Path: op.visible, RecoveryPath: op.recovery}
	if op.state == "recovered" {
		conflict.RecoveryTrashID = op.id
	}
	return conflict
}

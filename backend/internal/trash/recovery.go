package trash

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"path"

	"finder.local/backend/internal/source"
)

var errReturnPlanned = errors.New("return of displaced trash object planned")

// An outside writer can swap the basename between the final stat and rename.
// Record what actually moved before trying to return it under a safe name.
func (s Service) planReturn(ctx context.Context, tx *sql.Tx, op operation, actual source.WriteInfo,
	vault, parent *source.WriteDir,
) (Entry, error, error) {
	if err := vault.Sync(); err != nil {
		return Entry{}, nil, err
	}
	if parent != nil {
		if err := parent.Sync(); err != nil {
			return Entry{}, nil, err
		}
	}
	data, err := json.Marshal(actual)
	if err != nil {
		return Entry{}, nil, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE finder_trash_ops SET state='returning',moved_object=? WHERE op_key=?`, string(data), op.key)
	return Entry{}, errReturnPlanned, err
}

func (s Service) finishReturn(ctx context.Context, tx *sql.Tx, op operation) (again bool, outcome, err error) {
	disk, err := s.disk(op.source)
	if err != nil {
		return false, errors.Join(ErrUncertain, err), nil
	}
	vault, err := disk.OpenWriteDir(source.TrashArea, ".")
	if err != nil {
		return false, errors.Join(ErrUncertain, err), nil
	}
	defer vault.Close()
	vaultInfo, err := vault.Self()
	if err != nil || !sameDirectory(op.vault, vaultInfo, false) {
		return false, errors.Join(ErrUncertain, err), nil
	}
	moved, vaulted, err := statEntry(vault, op.id)
	if err != nil || vaulted && !sameRevision(op.moved, moved, false) {
		return false, errors.Join(ErrUncertain, err), nil
	}

	parent, err := openParent(disk, op.visible)
	if err != nil {
		return s.keepRecoveryInTrash(ctx, tx, op, moved, vaulted)
	}
	defer parent.Close()
	dir, err := parent.Self()
	if err != nil || !sameDirectory(op.parent, dir, false) {
		return s.keepRecoveryInTrash(ctx, tx, op, moved, vaulted)
	}
	if op.recovery != "" {
		name := path.Base(op.recovery)
		dest, occupied, err := statEntry(parent, name)
		if err != nil {
			return false, errors.Join(ErrUncertain, err), nil
		}
		if !vaulted {
			if !occupied || !matchesObject(op.moved, dest, false) {
				return false, ErrUncertain, nil
			}
			return finishReturned(ctx, tx, op, parent, vault)
		}
		if !occupied {
			if err := checkParent(disk, op.visible, parent); err != nil {
				return s.keepRecoveryInTrash(ctx, tx, op, moved, true)
			}
			err := vault.RenameNoReplace(op.id, parent, name)
			if err == nil {
				if err := s.at(AfterRename); err != nil {
					return false, nil, err
				}
				return finishReturned(ctx, tx, op, parent, vault)
			}
			if !errors.Is(err, fs.ErrExist) {
				return s.keepRecoveryInTrash(ctx, tx, op, moved, true)
			}
		}
	}

	if !vaulted {
		return false, ErrUncertain, nil
	}
	original := path.Base(op.visible)
	for n := 0; n <= 100; n++ {
		name := original
		if n != 0 {
			name = variant(original, "recovered", n, moved.Mode.IsDir())
		}
		recovery := path.Join(path.Dir(op.visible), name)
		if recovery == op.recovery {
			continue
		}
		if _, occupied, err := statEntry(parent, name); err != nil || occupied {
			continue
		}
		_, err := tx.ExecContext(ctx, `UPDATE finder_trash_ops SET recovery_path=? WHERE op_key=?`, recovery, op.key)
		return true, nil, err
	}
	return s.keepRecoveryInTrash(ctx, tx, op, moved, true)
}

func finishReturned(ctx context.Context, tx *sql.Tx, op operation, parent, vault *source.WriteDir) (bool, error, error) {
	if err := errors.Join(parent.Sync(), vault.Sync()); err != nil {
		return false, nil, err
	}
	if err := releaseShareGuards(ctx, tx, op, true); err != nil {
		return false, nil, err
	}
	_, err := tx.ExecContext(ctx, `UPDATE finder_trash_ops SET state='returned' WHERE op_key=?`, op.key)
	return false, op.recoveryConflict(), err
}

func (s Service) keepRecoveryInTrash(ctx context.Context, tx *sql.Tx, op operation, moved source.WriteInfo, vaulted bool) (bool, error, error) {
	if !vaulted {
		return false, ErrUncertain, nil
	}
	data, err := json.Marshal(moved)
	if err != nil {
		return false, nil, err
	}
	if err := s.recordTrash(ctx, tx, op, moved, data); err != nil {
		return false, nil, err
	}
	op.state, op.recovery = "recovered", ""
	_, err = tx.ExecContext(ctx, `UPDATE finder_trash_ops SET state='recovered',recovery_path='' WHERE op_key=?`, op.key)
	return false, op.recoveryConflict(), err
}

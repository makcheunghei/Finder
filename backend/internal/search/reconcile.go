package search

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"strings"
	"time"
)

const schema = `
CREATE TABLE IF NOT EXISTS items (
    id INTEGER PRIMARY KEY,
    source TEXT NOT NULL,
    path TEXT NOT NULL,
    folded_name TEXT NOT NULL,
    device INTEGER NOT NULL,
    inode INTEGER NOT NULL,
    dir_changed INTEGER,
    UNIQUE (source, path)
) STRICT;
CREATE INDEX IF NOT EXISTS items_inode ON items (source, inode, device, path);
CREATE VIRTUAL TABLE IF NOT EXISTS names USING fts5(
    folded_name, content='items', content_rowid='id', tokenize='trigram case_sensitive 1'
);
CREATE TRIGGER IF NOT EXISTS items_name_insert AFTER INSERT ON items BEGIN
    INSERT INTO names (rowid, folded_name) VALUES (new.id, new.folded_name);
END;
CREATE TRIGGER IF NOT EXISTS items_name_delete AFTER DELETE ON items BEGIN
    INSERT INTO names (names, rowid, folded_name) VALUES ('delete', old.id, old.folded_name);
END;
CREATE TRIGGER IF NOT EXISTS items_name_update AFTER UPDATE OF folded_name ON items
WHEN new.folded_name != old.folded_name BEGIN
    INSERT INTO names (names, rowid, folded_name) VALUES ('delete', old.id, old.folded_name);
    INSERT INTO names (rowid, folded_name) VALUES (new.id, new.folded_name);
END;
PRAGMA application_id = 1179865683;
PRAGMA user_version = 2;
`

func initialize(ctx context.Context, writer *sql.DB) error {
	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var application, version int
	if err := tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&application); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch {
	case application == 1179865683 && version == 2:
	case application == 1179865683 && version == 1:
		if _, err := tx.ExecContext(ctx, "ALTER TABLE items ADD COLUMN dir_changed INTEGER; PRAGMA user_version = 2"); err != nil {
			return err
		}
	case application == 0 && version == 0:
		var existing int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&existing); err != nil {
			return err
		}
		if existing != 0 {
			return errors.New("unrecognized search database")
		}
		if _, err := tx.ExecContext(ctx, schema); err != nil {
			return err
		}
	default:
		return errors.New("unsupported search database version")
	}
	return tx.Commit()
}

// Reconcile refreshes one source in one transaction. A canceled or failed
// traversal leaves the previous committed snapshot intact.
func (idx *Index) Reconcile(ctx context.Context, name string) error {
	return idx.ReconcileDirectory(ctx, name, "/", nil)
}

// ReconcileDirectory forces an atomic refresh of a canonical subtree. The job
// check, when supplied, runs after acquiring the writer and before commit.
func (idx *Index) ReconcileDirectory(ctx context.Context, name, directory string, check func(context.Context) error) error {
	ctx, done, err := idx.begin(ctx)
	if err != nil {
		return err
	}
	defer done()
	return idx.reconcileDirectory(ctx, name, directory, check)
}

func (idx *Index) reconcile(ctx context.Context, name string) error {
	return idx.reconcileDirectory(ctx, name, "/", nil)
}

func (idx *Index) reconcileDirectory(ctx context.Context, name, directory string, check func(context.Context) error) error {
	state, ok := idx.sources[name]
	if !ok {
		return ErrUnknownSource
	}
	select {
	case idx.write <- struct{}{}:
		defer func() { <-idx.write }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if check != nil {
		if err := check(ctx); err != nil {
			return err
		}
	}
	err := idx.scan(ctx, name, directory, state.walk, check)
	if directory != "/" || check != nil && err != nil {
		return err
	}
	idx.mu.Lock()
	select {
	case <-state.attempted:
		if err == nil {
			state.initialErr = nil
		}
	default:
		// A canceled on-demand request cannot publish the initial result.
		if ctx.Err() == nil {
			state.initialErr = err
			close(state.attempted)
		}
	}
	idx.mu.Unlock()
	return err
}

// RefreshDirectory calibrates a subtree when its confined live identity or
// change time differs from the last scan. Requests recheck under the writer
// gate so concurrent observations cannot start duplicate scans.
func (idx *Index) RefreshDirectory(ctx context.Context, name string, live Entry) error {
	ctx, done, err := idx.begin(ctx)
	if err != nil {
		return err
	}
	defer done()
	if err := idx.wait(ctx, name); err != nil {
		return err
	}
	stale, err := idx.directoryChanged(ctx, name, live)
	if err != nil || !stale {
		return err
	}
	select {
	case idx.write <- struct{}{}:
		defer func() { <-idx.write }()
	case <-ctx.Done():
		return ctx.Err()
	}
	state := idx.sources[name]
	if time.Since(state.lastOnDemand) < time.Second {
		return nil
	}
	stale, err = idx.directoryChanged(ctx, name, live)
	if err != nil || !stale {
		return err
	}
	// Limit work when writers keep changing a source during calibration.
	state.lastOnDemand = time.Now()
	return idx.scan(ctx, name, live.Path, state.walk, nil)
}

func (idx *Index) directoryChanged(ctx context.Context, name string, live Entry) (bool, error) {
	var device, inode int64
	var changed sql.NullInt64
	err := idx.reader.QueryRowContext(ctx, `
SELECT device,inode,dir_changed FROM items WHERE source = ? AND path = ?
`, name, live.Path).Scan(&device, &inode, &changed)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return uint64(device) != live.Device || uint64(inode) != live.Inode ||
		!changed.Valid || changed.Int64 != live.DirChanged.UnixNano(), nil
}

func (idx *Index) scan(ctx context.Context, name, directory string, walk Walk, check func(context.Context) error) error {
	tx, err := idx.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
CREATE TEMP TABLE IF NOT EXISTS search_seen (
    path TEXT PRIMARY KEY,
    folded_name TEXT NOT NULL,
    device INTEGER NOT NULL,
    inode INTEGER NOT NULL,
    dir_changed INTEGER
) WITHOUT ROWID;
DELETE FROM search_seen;
`); err != nil {
		return err
	}
	insert, err := tx.PrepareContext(ctx, `
INSERT INTO search_seen (path,folded_name,device,inode,dir_changed) VALUES (?,?,?,?,?)
`)
	if err != nil {
		return err
	}
	defer insert.Close()
	var sawDirectory bool
	err = walk(ctx, directory, func(entry Entry) error {
		sawDirectory = sawDirectory || entry.Path == directory
		base := entry.Path[strings.LastIndexByte(entry.Path, '/')+1:]
		var changed any
		if !entry.DirChanged.IsZero() {
			changed = entry.DirChanged.UnixNano()
		}
		_, err := insert.ExecContext(ctx, entry.Path, strings.ToLower(base), int64(entry.Device), int64(entry.Inode), changed)
		return err
	})
	if err != nil {
		return err
	}
	if check != nil && !sawDirectory {
		return fs.ErrNotExist
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO items (source,path,folded_name,device,inode,dir_changed)
SELECT ?,path,folded_name,device,inode,dir_changed FROM search_seen WHERE true
ON CONFLICT (source,path) DO UPDATE SET
  folded_name = excluded.folded_name, device = excluded.device, inode = excluded.inode, dir_changed = excluded.dir_changed
WHERE (items.folded_name,items.device,items.inode,items.dir_changed) IS NOT
      (excluded.folded_name,excluded.device,excluded.inode,excluded.dir_changed)
`, name); err != nil {
		return err
	}
	query := "DELETE FROM items WHERE source = ?"
	args := []any{name}
	if directory != "/" {
		query += " AND (path = ? OR (path >= ? AND path < ?))"
		args = append(args, directory, directory+"/", directory+"0")
	}
	query += " AND NOT EXISTS (SELECT 1 FROM search_seen WHERE search_seen.path = items.path)"
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM search_seen"); err != nil {
		return err
	}
	if check != nil {
		if err := check(ctx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

package sql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing/iteminfo"
)

// FinderIndexSource identifies the part of a source to search. Prefix is an
// index path with a trailing slash, so similarly named siblings are excluded.
type FinderIndexSource struct {
	Name   string
	Prefix string
}

type FinderIndexQuery struct {
	Sources        []FinderIndexSource
	Name           string
	Type           string
	MinSize        *int64
	MaxSize        *int64
	ModifiedAfter  *time.Time
	ModifiedBefore *time.Time
	Sort           string
}

type FinderIndexSearchSnapshot struct {
	Epoch    string
	Versions []int64
}

type FinderIndexRevision struct {
	Version       int64
	LastReindexed *time.Time
}

func (db *IndexDB) initFinderRevisions(ctx context.Context) error {
	var exists int
	err := db.DB().QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE type='trigger' AND name='finder_index_revised_update'").Scan(&exists)
	if err != nil || exists != 0 {
		return err
	}
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS finder_index_epoch (id INTEGER PRIMARY KEY, epoch TEXT NOT NULL);
		INSERT OR IGNORE INTO finder_index_epoch(id, epoch) VALUES (1, lower(hex(randomblob(16))));
		CREATE TABLE IF NOT EXISTS finder_index_revisions (
			source TEXT PRIMARY KEY,
			version INTEGER NOT NULL,
			last_reindexed INTEGER
		);
		CREATE TRIGGER IF NOT EXISTS finder_index_revised_insert AFTER INSERT ON index_items BEGIN
			INSERT INTO finder_index_revisions(source, version) VALUES (NEW.source, 1)
			ON CONFLICT(source) DO UPDATE SET version = version + 1;
		END;
		CREATE TRIGGER IF NOT EXISTS finder_index_revised_delete AFTER DELETE ON index_items BEGIN
			INSERT INTO finder_index_revisions(source, version) VALUES (OLD.source, 1)
			ON CONFLICT(source) DO UPDATE SET version = version + 1;
		END;
		CREATE TRIGGER IF NOT EXISTS finder_index_revised_update AFTER UPDATE ON index_items
		WHEN NEW.path != OLD.path OR NEW.parent_path != OLD.parent_path OR NEW.name != OLD.name
			OR NEW.size != OLD.size OR NEW.created_time != OLD.created_time OR NEW.mod_time != OLD.mod_time
			OR NEW.type != OLD.type OR NEW.is_dir != OLD.is_dir OR NEW.is_hidden != OLD.is_hidden
			OR NEW.has_preview != OLD.has_preview
		BEGIN
			INSERT INTO finder_index_revisions(source, version) VALUES (NEW.source, 1)
			ON CONFLICT(source) DO UPDATE SET version = version + 1;
		END;`)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (db *IndexDB) FinderRevision(ctx context.Context, source string) (FinderIndexRevision, error) {
	if err := db.initFinderRevisions(ctx); err != nil {
		return FinderIndexRevision{}, err
	}
	return finderRevision(ctx, db.DB(), source)
}

func finderRevision(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, source string) (FinderIndexRevision, error) {
	var revision FinderIndexRevision
	var updated sql.NullInt64
	err := db.QueryRowContext(ctx, "SELECT version, last_reindexed FROM finder_index_revisions WHERE source=?", source).
		Scan(&revision.Version, &updated)
	if err == sql.ErrNoRows {
		return revision, nil
	}
	if updated.Valid {
		value := time.UnixMilli(updated.Int64).UTC()
		revision.LastReindexed = &value
	}
	return revision, err
}

func finderPrefixEnd(prefix string) string {
	// All subtree prefixes end in '/', which immediately precedes '0' in
	// SQLite's default binary collation.
	return strings.TrimSuffix(prefix, "/") + "0"
}

// VisitFinderSearch runs filters and stable ordering in SQLite. Its visitor
// runs on ordered rows, so denied paths can be skipped before counting them.
// Returning false ends the read as soon as the requested page is full.
func (db *IndexDB) VisitFinderSearch(ctx context.Context, q FinderIndexQuery, start func(FinderIndexSearchSnapshot) bool, visit func(string, iteminfo.FileInfo) bool) error {
	if len(q.Sources) == 0 {
		start(FinderIndexSearchSnapshot{})
		return nil
	}
	if err := db.initFinderRevisions(ctx); err != nil {
		return err
	}
	tx, err := db.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	snapshot := FinderIndexSearchSnapshot{Versions: make([]int64, 0, len(q.Sources))}
	if err := tx.QueryRowContext(ctx, "SELECT epoch FROM finder_index_epoch WHERE id=1").Scan(&snapshot.Epoch); err != nil {
		return err
	}
	for _, source := range q.Sources {
		revision, err := finderRevision(ctx, tx, source.Name)
		if err != nil {
			return err
		}
		snapshot.Versions = append(snapshot.Versions, revision.Version)
	}
	if !start(snapshot) {
		return nil
	}

	scopeClauses := make([]string, 0, len(q.Sources))
	args := make([]any, 0, len(q.Sources)*3+6)
	for _, source := range q.Sources {
		scopeClauses = append(scopeClauses, "(source=? AND path>? AND path<?)")
		args = append(args, source.Name, source.Prefix, finderPrefixEnd(source.Prefix))
	}
	clauses := []string{"(" + strings.Join(scopeClauses, " OR ") + ")"}
	if q.Name != "" {
		clauses = append(clauses, "instr(lower(name), lower(?)) > 0")
		args = append(args, q.Name)
	}
	switch q.Type {
	case "":
	case "directory":
		clauses = append(clauses, "is_dir=1")
	case "file":
		clauses = append(clauses, "is_dir=0")
	default:
		clauses = append(clauses, "is_dir=0 AND (type=? OR substr(type, 1, length(?)+1)=? || '/')")
		args = append(args, q.Type, q.Type, q.Type)
	}
	if q.MinSize != nil {
		clauses = append(clauses, "size>=?")
		args = append(args, *q.MinSize)
	}
	if q.MaxSize != nil {
		clauses = append(clauses, "size<=?")
		args = append(args, *q.MaxSize)
	}
	if q.ModifiedAfter != nil {
		clauses = append(clauses, "mod_time>?")
		args = append(args, q.ModifiedAfter.Unix())
	}
	if q.ModifiedBefore != nil {
		seconds := q.ModifiedBefore.Unix()
		if q.ModifiedBefore.Nanosecond() != 0 {
			seconds++
		}
		clauses = append(clauses, "mod_time<?")
		args = append(args, seconds)
	}

	order := map[string]string{
		"name": "name COLLATE NOCASE", "name_desc": "name COLLATE NOCASE DESC",
		"size": "size", "size_desc": "size DESC",
		"modified": "mod_time", "modified_desc": "mod_time DESC",
		"path": "path", "path_desc": "path DESC",
	}[q.Sort]
	if order == "" {
		return fmt.Errorf("invalid index search ordering")
	}
	rows, err := tx.QueryContext(ctx, `SELECT source, path, name, size, created_time,
		mod_time, type, is_dir, is_hidden, has_preview FROM index_items WHERE `+
		strings.Join(clauses, " AND ")+" ORDER BY "+order+", source, path", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var source string
		var item iteminfo.FileInfo
		var created, modified int64
		if err := rows.Scan(&source, &item.Path, &item.Name, &item.Size, &created, &modified,
			&item.Type, &item.IsDir, &item.Hidden, &item.HasPreview); err != nil {
			return err
		}
		if created > 0 {
			t := time.Unix(created, 0).UTC()
			item.Created = &t
		}
		item.ModTime = time.Unix(modified, 0).UTC()
		if !visit(source, item) {
			break
		}
	}
	return rows.Err()
}

// ReplaceFinderSubtree publishes a fully scanned subtree and drops stale rows
// in one SQLite transaction. The authorization check is called at publication.
func (db *IndexDB) ReplaceFinderSubtree(ctx context.Context, source, target string, items []iteminfo.FileInfo, authorize func() error) error {
	if err := db.initFinderRevisions(ctx); err != nil {
		return err
	}
	// The shared index can run without a rollback journal. Pin a connection
	// and enable rollback for this scoped replacement so a failed scan cannot
	// publish only its deletions.
	conn, err := db.DB().Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var mode string
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return err
	}
	if strings.EqualFold(mode, "off") {
		var temporaryMode string
		if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&temporaryMode); err != nil {
			return err
		}
		if !strings.EqualFold(temporaryMode, "delete") {
			return fmt.Errorf("index rollback journal did not become available")
		}
		defer conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA journal_mode=OFF")
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	prefix := strings.TrimSuffix(target, "/") + "/"
	if _, err = tx.ExecContext(ctx, "DELETE FROM index_items WHERE source=? AND (path=? OR (path>=? AND path<?))",
		source, strings.TrimSuffix(target, "/"), prefix, finderPrefixEnd(prefix)); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO index_items(source,path,parent_path,name,size,
		created_time,mod_time,type,is_dir,is_hidden,has_preview,last_updated) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	now := time.Now()
	for _, item := range items {
		if _, err = stmt.ExecContext(ctx, source, item.Path, getParentPath(item.Path), item.Name, item.Size,
			createdUnix(item.Created), item.ModTime.Unix(), item.Type, item.IsDir, item.Hidden, item.HasPreview,
			now.Unix()); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO finder_index_revisions(source, version, last_reindexed)
		VALUES (?, 1, ?) ON CONFLICT(source) DO UPDATE SET version=version+1, last_reindexed=excluded.last_reindexed`,
		source, now.UnixMilli()); err != nil {
		return err
	}
	if err = authorize(); err != nil {
		return err
	}
	return tx.Commit()
}

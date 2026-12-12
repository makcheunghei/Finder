package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

type DB struct {
	Reader *sql.DB
	Writer *sql.DB
}

func Open(ctx context.Context, filename string) (*DB, error) {
	absolute, err := filepath.Abs(filename)
	if err != nil {
		return nil, err
	}
	uri := (&url.URL{Scheme: "file", Path: filepath.ToSlash(absolute)}).String()
	params := url.Values{"_pragma": {"busy_timeout(5000)", "foreign_keys(1)", "trusted_schema(0)"}}
	writer, err := sql.Open("sqlite", uri+"?"+params.Encode()+"&_txlock=immediate&mode=rwc")
	if err != nil {
		return nil, err
	}
	writer.SetMaxOpenConns(1)
	var mode string
	if err = writer.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil || mode != "wal" {
		writer.Close()
		return nil, fmt.Errorf("enable SQLite WAL (mode %q): %v", mode, err)
	}
	if err := migrate(ctx, writer); err != nil {
		writer.Close()
		return nil, err
	}
	params.Add("_pragma", "query_only(1)")
	reader, err := sql.Open("sqlite", uri+"?"+params.Encode()+"&mode=ro")
	if err != nil {
		writer.Close()
		return nil, err
	}
	reader.SetMaxOpenConns(8)
	db := &DB{Reader: reader, Writer: writer}
	if err := reader.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func (db *DB) Close() error {
	err := db.Reader.Close()
	if db.Writer != nil {
		err = errors.Join(err, db.Writer.Close())
	}
	return err
}

func migrate(ctx context.Context, db *sql.DB) error {
	files, err := migrations.ReadDir("migrations")
	if err != nil {
		return err
	}
	return Write(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS schema_migrations (name TEXT PRIMARY KEY) STRICT"); err != nil {
			return err
		}
		applied, err := readMigrations(ctx, tx)
		if err != nil {
			return err
		}
		for name := range applied {
			if _, err := migrations.ReadFile("migrations/" + name); err != nil || strings.ContainsAny(name, "/\\") {
				return fmt.Errorf("database has unknown migration %q", name)
			}
		}
		for _, file := range files {
			name := file.Name()
			if applied[name] {
				continue
			}
			script, err := migrations.ReadFile("migrations/" + name)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, string(script)); err != nil {
				return fmt.Errorf("apply migration %s: %w", name, err)
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations(name) VALUES (?)", name); err != nil {
				return err
			}
		}
		return nil
	})
}

type migrationReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readMigrations(ctx context.Context, db migrationReader) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, "SELECT name FROM schema_migrations")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	applied := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		applied[name] = true
	}
	return applied, rows.Err()
}

// Write uses the writer's _txlock=immediate to acquire the write reservation before any reads.
func Write(ctx context.Context, writer *sql.DB, op func(*sql.Tx) error) error {
	if writer == nil {
		return errors.New("database is read-only")
	}
	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := op(tx); err != nil {
		return err
	}
	return tx.Commit()
}

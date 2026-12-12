package store

import (
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"testing"

	sqlite "modernc.org/sqlite"
)

func TestWALReadersAndImmediateWriter(t *testing.T) {
	ctx := t.Context()
	filename := filepath.Join(t.TempDir(), "finder.sqlite")
	db, err := Open(ctx, filename)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var mode string
	if err := db.Reader.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("reader journal mode = %q, err = %v", mode, err)
	}
	if _, err := db.Reader.ExecContext(ctx, "INSERT INTO settings VALUES ('bad','reader write')"); err == nil {
		t.Fatal("read-only pool accepted a write")
	}
	tx, err := db.Writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	competitor, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: filename}).String()+"?_pragma=busy_timeout(5)&mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	defer competitor.Close()
	if _, err := competitor.ExecContext(ctx, "BEGIN IMMEDIATE"); err == nil {
		t.Fatal("writer BeginTx did not acquire the write reservation")
	} else {
		var sqliteError *sqlite.Error
		if !errors.As(err, &sqliteError) || sqliteError.Code() != 5 {
			t.Fatalf("expected SQLITE_BUSY, got %v", err)
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO settings VALUES ('test','committed')"); err != nil {
		t.Fatal(err)
	}
	var value string
	err = db.Reader.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='test'").Scan(&value)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("WAL read should see previous committed snapshot: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.Reader.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='test'").Scan(&value); err != nil || value != "committed" {
		t.Fatalf("reader failed to see committed write: %q, %v", value, err)
	}
}

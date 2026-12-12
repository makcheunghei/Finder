package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"finder.local/backend/internal/fscheck"
)

// OpenSnapshot opens a sealed, offline database prepared with the current
// migrations. SQLite must never recover a journal or create WAL sidecars here.
func OpenSnapshot(ctx context.Context, filename string) (*DB, error) {
	absolute, err := filepath.Abs(filename)
	if err != nil {
		return nil, err
	}
	dir, err := os.OpenRoot(filepath.Dir(absolute))
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	parent, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	if err := fscheck.RequireReadOnly(parent); err != nil {
		return nil, err
	}
	base := filepath.Base(absolute)
	info, err := dir.Lstat(base)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("snapshot must be a regular file")
	}
	file, err := dir.Open(base)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if err := fscheck.RequireReadOnly(file); err != nil {
		return nil, err
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := dir.Lstat(base + suffix); !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("snapshot must be sealed without %s", suffix)
		}
	}
	uri := (&url.URL{Scheme: "file", Path: filepath.ToSlash(absolute)}).String()
	params := url.Values{"mode": {"ro"}, "immutable": {"1"}, "_pragma": {"query_only(1)", "trusted_schema(0)", "temp_store(2)"}}
	reader, err := sql.Open("sqlite", uri+"?"+params.Encode())
	if err != nil {
		return nil, err
	}
	reader.SetMaxOpenConns(8)
	if err := validateSnapshot(ctx, reader); err != nil {
		reader.Close()
		return nil, err
	}
	return &DB{Reader: reader}, nil
}

func validateSnapshot(ctx context.Context, reader *sql.DB) error {
	files, err := migrations.ReadDir("migrations")
	if err != nil {
		return err
	}
	applied, err := readMigrations(ctx, reader)
	if err != nil {
		return fmt.Errorf("snapshot migration ledger: %w", err)
	}
	if len(applied) != len(files) {
		return errors.New("snapshot requires all current migrations")
	}
	for _, file := range files {
		if !applied[file.Name()] {
			return errors.New("snapshot migration set differs from current migrations")
		}
	}
	return nil
}

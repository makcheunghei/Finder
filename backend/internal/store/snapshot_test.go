package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenSnapshotRejectsWritableMount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-created.sqlite")
	db, err := OpenSnapshot(t.Context(), path)
	if err == nil {
		db.Close()
		t.Fatal("opened a snapshot on a writable mount")
	}
	if !strings.Contains(err.Error(), "read-only mount") {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("snapshot path changed: %v", err)
	}
}

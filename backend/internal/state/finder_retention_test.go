package state

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

// The worker can see an entry in its candidate page just before an admin
// disables the policy or a client queues an Undo. Exercise the final claim.
func TestFinderRetentionRechecksPolicyAndPendingRestore(t *testing.T) {
	newAuthSigningKeyTestStore(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	vault, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(vault, 0700); err != nil {
		t.Fatal(err)
	}
	s := &settings.Source{Name: "QA", Path: root, Config: settings.SourceConfig{TrashPath: vault}}
	offline := &settings.Source{Name: "offline", Path: filepath.Join(t.TempDir(), "unmounted", "source")}
	old := settings.Config.Server.NameToSource
	settings.Config.Server.NameToSource = map[string]*settings.Source{s.Name: s, offline.Name: offline}
	t.Cleanup(func() { settings.Config.Server.NameToSource = old })
	now := time.Now().UTC()
	id := uuid.NewString()
	vaultFile := filepath.Join(vault, id)
	if err = os.WriteFile(vaultFile, []byte("keep until eligible"), 0600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(vaultFile)
	if err != nil {
		t.Fatal(err)
	}
	device, inode, err := finderIdentity(fi)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, e := sqlDb.DB().Exec(query, args...); e != nil {
			t.Fatal(e)
		}
	}
	exec("INSERT INTO finder_trash ("+trashColumns+") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", id, s.Name, "/file", now.Add(-48*time.Hour).Format(time.RFC3339Nano), fi.Size(), false, "42", root, "/", filepath.Join(root, "file"), vaultFile, device, inode, "trashed", "", "", "{}")
	policy := FinderRetention{Name: s.Name, Enabled: true, Days: 1}
	set := func(enabled bool, days int) {
		t.Helper()
		policy.Enabled, policy.Days = enabled, days
		if e := SetFinderRetention(policy); e != nil {
			t.Fatal(e)
		}
	}
	check := func(want string) {
		t.Helper()
		if e := purgeRetentionItem(s.Name, id, now); e != nil {
			t.Fatal(e)
		}
		item, e := getTrash(id)
		if e != nil || item.State != want {
			t.Fatalf("state %q, want %q, error %v", item.State, want, e)
		}
	}
	set(true, 1)
	set(false, 1)
	check("trashed")
	set(true, 3)
	check("trashed")
	set(true, 1)
	s.Config.ReadOnly = true
	check("trashed")
	s.Config.ReadOnly = false
	exec("INSERT INTO finder_copies(id,owner,spec,state,created,updated) VALUES ('undo','42','{}','paused',0,0)")
	exec("INSERT INTO finder_commands(job,kind,request_hash) VALUES ('undo','restore','hash')")
	exec("INSERT INTO finder_command_parts(job,ordinal,trash_id) VALUES ('undo',0,?)", id)
	check("trashed")
	exec("UPDATE finder_copies SET state='cancelled' WHERE id='undo'")
	if err = os.Chmod(vault, 0755); err != nil {
		t.Fatal(err)
	}
	if err = purgeRetentionItem(s.Name, id, now); !errors.Is(err, ErrFinderOffline) {
		t.Fatalf("unsafe vault: %v", err)
	}
	if err = os.Chmod(vault, 0700); err != nil {
		t.Fatal(err)
	}
	check("purged")
	if _, err = os.Lstat(vaultFile); !os.IsNotExist(err) {
		t.Fatalf("payload remains: %v", err)
	}
	// Crash window after unlink. A committed intent must complete even after
	// a policy change; the missing file cannot be charged twice.
	set(false, 1)
	exec("UPDATE finder_trash SET state='purging' WHERE id=?", id)
	if err = sweepFinderRetention(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	check("purged")
}

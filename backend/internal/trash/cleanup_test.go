package trash_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/trash"
)

func TestCleanupRecoveryAcrossVaultBoundaries(t *testing.T) {
	for _, point := range []trash.Point{
		trash.AfterCleanupPlan, trash.AfterCleanupRename, trash.AfterCleanupUnlink, trash.AfterCleanupSync,
	} {
		t.Run(string(point), func(t *testing.T) {
			f := newFixture(t)
			f.write("canary", "live canary")
			f.write("folder/nested/item", "discard me")
			must(t, os.Symlink("../canary", filepath.Join(f.files, "folder", "link")))
			entry := f.put("vault-folder", "/folder")
			_, err := f.svc.DB.Writer.ExecContext(f.ctx,
				`UPDATE finder_trash SET deleted_ns=? WHERE id=?;
INSERT INTO retention(source,enabled,days) VALUES ('Demo',1,1)`, time.Now().AddDate(0, 0, -3).UnixNano(), entry.ID)
			must(t, err)

			f.svc.Fault = func(at trash.Point) error {
				if at == point {
					return interrupted
				}
				return nil
			}
			if err := f.svc.Expire(f.ctx, "Demo", time.Now()); !errors.Is(err, interrupted) || !errors.Is(err, trash.ErrPending) {
				t.Fatalf("expected interrupted cleanup, got %v", err)
			}
			f.restart()
			cancel := point == trash.AfterCleanupRename
			if cancel {
				_, err := f.svc.DB.Writer.ExecContext(f.ctx, `UPDATE retention SET enabled=0 WHERE source='Demo'`)
				must(t, err)
			}
			for range 2 {
				must(t, f.svc.RecoverCleanup(f.ctx))
			}
			var state, slot string
			must(t, f.svc.DB.Reader.QueryRowContext(f.ctx,
				`SELECT state,coalesce(vault_path,'') FROM finder_trash WHERE id=?`, entry.ID).Scan(&state, &slot))
			names, err := os.ReadDir(f.vault)
			must(t, err)
			if cancel {
				if state != "trashed" || slot != entry.ID || len(names) != 1 || names[0].Name() != entry.ID {
					t.Fatalf("reversible cleanup did not return exact vault name: %q, %q, %v", state, slot, names)
				}
				_, err := f.svc.Restore(f.ctx, trash.RestoreRequest{Key: key("restore-folder"), OwnerID: owner, TrashID: entry.ID})
				must(t, err)
				assertFile(t, filepath.Join(f.files, "folder", "nested", "item"), "discard me")
			} else {
				if state != "purged" || slot != "" || len(names) != 0 {
					t.Fatalf("irreversible cleanup left inconsistent vault state: %q, %q, %v", state, slot, names)
				}
				assertAbsent(t, filepath.Join(f.files, "folder"))
			}
			assertFile(t, filepath.Join(f.files, "canary"), "live canary")
		})
	}
}

func TestCleanupPreservesAReplacedVaultName(t *testing.T) {
	f := newFixture(t)
	f.write("note", "confirmed bytes")
	entry := f.put("vault-note", "/note")
	target, err := trash.ReadCleanupTarget(f.ctx, f.svc.DB.Reader, owner, entry.ID)
	must(t, err)
	req := trash.CleanupRequest{Key: key("purge-note"), Target: target, Authorize: func(string, policy.Action) error { return nil }}
	f.svc.Fault = func(at trash.Point) error {
		if at == trash.AfterCleanupPlan {
			return interrupted
		}
		return nil
	}
	if _, err := f.svc.Cleanup(f.ctx, req); !errors.Is(err, interrupted) {
		t.Fatalf("expected interrupted planning, got %v", err)
	}

	confirmed := filepath.Join(f.vault, entry.ID)
	moved := filepath.Join(f.vault, "externally-relocated")
	must(t, os.Rename(confirmed, moved))
	must(t, os.WriteFile(confirmed, []byte("external successor"), 0600))
	f.restart()
	if _, err := f.svc.Cleanup(f.ctx, req); !errors.Is(err, trash.ErrCleanupReview) {
		t.Fatalf("changed vault name requires review, got %v", err)
	}
	assertFile(t, confirmed, "external successor")
	assertFile(t, moved, "confirmed bytes")
}

func TestGuardedCleanupStopsAfterGrantRevocation(t *testing.T) {
	f := newFixture(t)
	f.write("discard/first", "first fixture")
	f.write("discard/second", "second fixture")
	entry := f.put("guarded-discard", "/discard")
	target, err := trash.ReadCleanupTarget(f.ctx, f.svc.DB.Reader, owner, entry.ID)
	must(t, err)
	revoked := false
	req := trash.CleanupRequest{
		Key: key("guarded-purge"), Target: target,
		Authorize: func(string, policy.Action) error { return nil },
		Guard: func(string) error {
			if revoked {
				return trash.ErrForbidden
			}
			return nil
		},
	}
	f.svc.Fault = func(at trash.Point) error {
		if at == trash.AfterCleanupUnlink {
			revoked = true
		}
		return nil
	}
	result, err := f.svc.Cleanup(f.ctx, req)
	if !revoked || !result.Started || result.Removed || !errors.Is(err, trash.ErrForbidden) || errors.Is(err, trash.ErrPending) {
		t.Fatalf("cleanup after grant revocation: %+v, %v", result, err)
	}
	var slot string
	must(t, f.svc.DB.Reader.QueryRowContext(f.ctx, "SELECT op_key FROM finder_trash_cleanup WHERE trash_id=?", entry.ID).Scan(&slot))
	f.restart()
	must(t, f.svc.RecoverCleanup(f.ctx))
	children, err := os.ReadDir(filepath.Join(f.vault, ".purge-"+slot))
	must(t, err)
	if len(children) != 1 {
		t.Fatalf("remaining guarded entries = %v", children)
	}
	if _, err := f.svc.Cleanup(f.ctx, req); !errors.Is(err, trash.ErrForbidden) {
		t.Fatalf("recovery ignored revoked grant: %v", err)
	}
}

package policy_test

import (
	"errors"
	"path/filepath"
	"testing"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/store"
)

func TestSnapshotReusesScopeAndACLRows(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "snapshot.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Writer.ExecContext(t.Context(), `
INSERT INTO users(id,username,password_hash) VALUES ('25','snapshot','x');
INSERT INTO path_acls(source,path,user_id,rights,is_scope) VALUES ('Demo','/team','25',31,1);`); err != nil {
		t.Fatal(err)
	}
	p := policy.Policy{DB: db.Reader, Sources: map[string]policy.Source{"Demo": {ReadOnly: true}}}
	who := policy.Principal{UserID: "25"}
	snapshot, err := p.Snapshot(t.Context(), who)
	if err != nil {
		t.Fatal(err)
	}
	if canonical, err := snapshot.Resolve("Demo", "/team/example", policy.View); err != nil || canonical != "/team/team/example" {
		t.Fatalf("disambiguated Resolve = %q, %v", canonical, err)
	}
	if path, err := snapshot.ClientPath("Demo", "/team/deleted"); err != nil || path != "/deleted" {
		t.Fatalf("historical ClientPath = %q, %v", path, err)
	}
	if rights := snapshot.Rights("Demo", "/team/sibling"); rights != policy.View|policy.Download {
		t.Fatalf("readonly ACL rights = %v", rights)
	}
	if _, err := snapshot.ClientPath("Demo", "/team-other/deleted"); !errors.Is(err, policy.ErrDenied) {
		t.Fatalf("sibling prefix projection = %v", err)
	}
	if _, err := db.Writer.ExecContext(t.Context(), `DELETE FROM path_acls WHERE user_id='25'`); err != nil {
		t.Fatal(err)
	}
	if got, err := snapshot.Resolve("Demo", "/", policy.View); err != nil || got != "/team" {
		t.Fatalf("existing snapshot changed after update: %q, %v", got, err)
	}
	fresh, err := p.Snapshot(t.Context(), who)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Resolve("Demo", "/", policy.View); !errors.Is(err, policy.ErrDenied) {
		t.Fatalf("new snapshot missed revoked scope: %v", err)
	}
}

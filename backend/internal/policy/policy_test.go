package policy_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
)

type fixedGrant policy.Action

func (g fixedGrant) Allows(source, path string, action policy.Action) bool {
	return source == "Demo" && path == "/inside/child" && policy.Action(g)&action == action
}

func TestPolicyIntersectsScopePathGroupGrantAndReadOnly(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(dir, "finder.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	root := filepath.Join(dir, "files")
	for _, name := range []string{"inside/child", "inside/blocked", "inside-other/child", "outside/child"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../outside", filepath.Join(root, "inside", "link")); err != nil {
		t.Fatal(err)
	}
	fs, err := source.Open("Demo", root, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()

	_, err = db.Writer.ExecContext(t.Context(), `
INSERT INTO users(id, username, password_hash) VALUES ('21','owner','x'), ('22','no-scope','x');
INSERT INTO groups(id,name) VALUES (1,'allowed'), (2,'limited');
INSERT INTO group_members(group_id,user_id) VALUES (1,'21'), (1,'22'), (2,'21');
-- Demo owner has four actions, excluding delete. Archive owner has every action.
INSERT INTO path_acls(source,path,user_id,rights,is_scope) VALUES
 ('Demo','/inside','21',15,1), ('Archive','/inside','21',31,1);
-- Identical child rules inside and outside scopes, for groups that include
-- both the scoped account and the account with no scope.
INSERT INTO path_acls(source,path,group_id,rights) VALUES
 ('Demo','/inside',1,1),
 ('Demo','/inside/child',1,31),
 ('Demo','/inside/child',2,3),
 ('Demo','/inside-other/child',1,31),
 ('Demo','/outside/child',1,31),
 ('Demo','/inside/blocked',1,31),
 ('Archive','/inside/child',1,31);
INSERT INTO path_acls(source,path,group_id,rights,deny) VALUES ('Demo','/inside',2,8,1);
INSERT INTO path_acl_policies(source,path,deny_all) VALUES ('Demo','/inside/blocked',1);
INSERT INTO source_acl_settings(source,deny_by_default) VALUES ('Archive',1);
`)
	if err != nil {
		t.Fatal(err)
	}

	p := policy.Policy{DB: db.Reader, Sources: map[string]policy.Source{
		"Demo": {Check: fs.Check}, "Archive": {ReadOnly: true, Check: fs.Check},
	}}
	const inside = "/inside/child"
	owner := policy.Principal{UserID: "21", Username: "owner"}
	noScope := policy.Principal{UserID: "22", Username: "no-scope"}
	for _, tc := range []struct {
		name         string
		who          policy.Principal
		source, path string
		action       policy.Action
		allow        bool
	}{
		{"missing account scope", noScope, "Demo", inside, policy.View, false},
		{"other directory", owner, "Demo", "/outside/child", policy.View, false},
		{"sibling prefix", owner, "Demo", "/inside-other/child", policy.View, false},
		{"base denies delete despite broader child", owner, "Demo", inside, policy.Delete, false},
		{"parent narrows only its effective allow", owner, "Demo", "/inside", policy.Download, false},
		{"child intersection permits download", owner, "Demo", inside, policy.View | policy.Download, true},
		{"tied group keeps narrower child", owner, "Demo", inside, policy.Create, false},
		{"inherited deny applies to child", owner, "Demo", inside, policy.Modify, false},
		{"deny all applies to administrator", policy.Principal{UserID: "1", Admin: true}, "Demo", "/inside/blocked", policy.View, false},
		{"source default deny when no explicit allow", owner, "Archive", "/inside", policy.View, false},
		{"explicit allow under default deny", owner, "Archive", inside, policy.Download, true},
		{"source read-only overrides broad account and child", owner, "Archive", inside, policy.Delete, false},
		{"symlink across ACL path", owner, "Demo", "/inside/link/child", policy.View, false},
		{"traversal is not a scope alias", owner, "Demo", "/inside/../outside/child", policy.View, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := p.Authorize(t.Context(), tc.who, tc.source, tc.path, tc.action)
			if tc.allow && err != nil || !tc.allow && !errors.Is(err, policy.ErrDenied) {
				t.Fatalf("authorize: %v, want allow=%v", err, tc.allow)
			}
		})
	}
	if _, err := db.Writer.ExecContext(t.Context(), `INSERT INTO path_acls(source,path,user_id,rights) VALUES ('Demo','/inside/child','21',31)`); err != nil {
		t.Fatal(err)
	}
	if err := p.Authorize(t.Context(), owner, "Demo", inside, policy.Create); err != nil {
		t.Fatalf("direct child rule should take precedence over tied groups within the base: %v", err)
	}
	for _, action := range []policy.Action{policy.Delete, policy.Modify} {
		if err := p.Authorize(t.Context(), owner, "Demo", inside, action); !errors.Is(err, policy.ErrDenied) {
			t.Fatalf("direct child lifted an account ceiling or inherited deny: %v", err)
		}
	}
	if err := p.AuthorizeGrant(t.Context(), owner, "Demo", inside, policy.View, fixedGrant(policy.View)); err != nil {
		t.Fatalf("delegated view: %v", err)
	}
	if err := p.AuthorizeGrant(t.Context(), owner, "Demo", inside, policy.Download, fixedGrant(policy.View)); !errors.Is(err, policy.ErrDenied) {
		t.Fatalf("delegated grant broadened rights: %v", err)
	}
	if err := p.AuthorizeGrant(t.Context(), owner, "Demo", inside, policy.View, nil); !errors.Is(err, policy.ErrDenied) {
		t.Fatalf("empty delegated grant was accepted: %v", err)
	}
	empty, err := p.Scopes(t.Context(), noScope, []string{"Demo", "Archive"})
	if err != nil || len(empty) != 0 {
		t.Fatalf("ACL invented a scope: %v, %v", empty, err)
	}
}

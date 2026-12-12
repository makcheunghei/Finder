package app

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	workspaceTestJobs    = adminTestBase + "/finder/jobs"
	workspaceTestTrash   = adminTestBase + "/trash"
	workspaceTestLibrary = adminTestBase + "/finder/library"
	workspaceTestJobA    = "00000000-0000-4000-8000-000000000201"
	workspaceTestJobB    = "00000000-0000-4000-8000-000000000202"
	workspaceTestHidden  = "00000000-0000-4000-8000-000000000203"
)

func workspaceTestApp(t *testing.T) (*App, Config, adminTestClient, adminTestClient) {
	t.Helper()
	app, cfg, now := adminTestApp(t)
	for i, scope := range []string{"/first", "/second"} {
		id := strconv.Itoa(21 + i)
		username := "p2-workspace-" + string(rune('a'+i))
		if _, err := app.db.Writer.ExecContext(t.Context(), `INSERT INTO users(id,username,password_hash)
			SELECT ?,?,password_hash FROM users WHERE id='1'`, id, username); err != nil {
			t.Fatal(err)
		}
		if _, err := app.db.Writer.ExecContext(t.Context(), `INSERT INTO path_acls (source,path,user_id,rights,is_scope)
			VALUES ('Demo',?,?,1,1)`, scope, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := app.db.Writer.ExecContext(t.Context(), `INSERT INTO path_acls (source,path,user_id,rights,is_scope)
		VALUES ('Archive','/','21',1,1)`); err != nil {
		t.Fatal(err)
	}
	anon := adminTestClient{app: app, ctx: t.Context(), clock: now}
	a := anon.login(t, "p2-workspace-a", adminTestPassword, "finder-web")
	b := anon.login(t, "p2-workspace-b", adminTestPassword, "native")
	return app, cfg, a, b
}

func TestWorkspaceJobsTrashAndAccountIsolation(t *testing.T) {
	app, _, a, b := workspaceTestApp(t)
	fixture, err := os.ReadFile(filepath.Join("..", "workspace", "testdata", "state.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.Writer.ExecContext(t.Context(), string(fixture)); err != nil {
		t.Fatal(err)
	}
	w := a.request(t, "GET", workspaceTestJobs, "", "", http.StatusOK)
	jobs := adminTestJSON[[]workspaceJob](t, w)
	if len(jobs) != 1 || jobs[0].ID != workspaceTestJobA || jobs[0].Destination != "/" ||
		len(jobs[0].Items) != 101 || jobs[0].Items[0].ToPath != "/item-000.txt" {
		t.Fatalf("incorrect A job list: %s", w.Body.String())
	}
	other := adminTestJSON[[]workspaceJob](t, b.request(t, "GET", workspaceTestJobs, "", "", http.StatusOK))
	if len(other) != 1 || other[0].ID != workspaceTestJobB || other[0].Items[0].FromPath != "/b.txt" {
		t.Fatalf("incorrect B job list: %+v", other)
	}
	route := workspaceTestJobs + "/" + workspaceTestJobA
	for _, suffix := range []string{"", "/items", "/input?verify=true"} {
		b.request(t, "GET", route+suffix, "", "", http.StatusNotFound)
		a.request(t, "GET", workspaceTestJobs+"/"+workspaceTestHidden+suffix, "", "", http.StatusNotFound)
	}
	a.request(t, "GET", route, "", "", http.StatusOK)
	type itemPage struct {
		Items []workspaceJobItem
		Next  *int64
	}
	page := adminTestJSON[itemPage](t, a.request(t, "GET", route+"/items", "", "", http.StatusOK))
	if len(page.Items) != 100 || page.Next == nil || *page.Next != 100 || page.Items[0].Path != "/item-000.txt" {
		t.Fatalf("first job page: count %d, next %v", len(page.Items), page.Next)
	}
	second := adminTestJSON[itemPage](t, a.request(t, "GET", route+"/items?first=100", "", "", http.StatusOK))
	if len(second.Items) != 1 || second.Items[0].Ordinal != 100 || second.Next != nil {
		t.Fatalf("second job page: %+v", second)
	}
	a.request(t, "GET", route+"/items?first=-1", "", "", http.StatusBadRequest)
	input := adminTestJSON[[]workspaceJobInputRow](t, a.request(t, "GET", route+"/input?verify=true", "", "", http.StatusOK))
	if len(input) != 1 || input[0].Ordinal != 0 || input[0].Name != "/item-000.txt" || input[0].Offset != 12 ||
		!input[0].Ready || !slices.Equal(input[0].Chunks, []string{"7509e5bda0c762d2bac7f90d758b5b2263fa01ccbc542ab5e3df163be08e6ca9"}) {
		t.Fatalf("bad verified input: %+v", input)
	}
	unverified := adminTestJSON[[]workspaceJobInputRow](t, a.request(t, "GET", route+"/input?verify=false", "", "", http.StatusOK))
	if len(unverified) != 1 || unverified[0].Chunks != nil {
		t.Fatalf("unexpected unverified receipt: %+v", unverified)
	}
	if _, err := app.db.Writer.ExecContext(t.Context(), `DELETE FROM finder_job_input_chunks WHERE job_id=?`, workspaceTestJobA); err != nil {
		t.Fatal(err)
	}
	a.request(t, "GET", route+"/input?verify=true", "", "", http.StatusInternalServerError)

	trash := adminTestJSON[workspaceTrashPage](t, a.request(t, "GET", workspaceTestTrash, "", "", http.StatusOK))
	if len(trash.Items) != 100 || trash.NextCursor == "" || trash.Items[0].ID != "a-100" || trash.Items[99].ID != "a-001" ||
		trash.Items[0].OriginalPath != "/deleted-100.txt" || trash.Items[0].DeletedAt.UnixNano() != 1767323045123456789 {
		t.Fatalf("wrong first trash page: count %d, cursor %q", len(trash.Items), trash.NextCursor)
	}
	query := "?cursor=" + url.QueryEscape(trash.NextCursor)
	last := adminTestJSON[workspaceTrashPage](t, a.request(t, "GET", workspaceTestTrash+query, "", "", http.StatusOK))
	if len(last.Items) != 1 || last.Items[0].ID != "a-000" || last.NextCursor != "" {
		t.Fatalf("wrong final trash page: %+v", last)
	}
	b.request(t, "GET", workspaceTestTrash+query, "", "", http.StatusBadRequest)
	a.request(t, "GET", workspaceTestTrash+query+"&source=Demo", "", "", http.StatusBadRequest)
	a.request(t, "GET", workspaceTestTrash+query+"x", "", "", http.StatusBadRequest)
	otherTrash := adminTestJSON[workspaceTrashPage](t, b.request(t, "GET", workspaceTestTrash+"?source=Demo", "", "", http.StatusOK))
	if len(otherTrash.Items) != 1 || otherTrash.Items[0].ID != "b-001" || otherTrash.Items[0].OriginalPath != "/deleted.txt" {
		t.Fatalf("wrong B trash page: %+v", otherTrash)
	}
	if _, err := app.db.Writer.ExecContext(t.Context(), `INSERT INTO path_acl_policies (source,path,deny_all)
		VALUES ('Demo','/first/item-100.txt',1), ('Demo','/first/deleted-100.txt',1)`); err != nil {
		t.Fatal(err)
	}
	a.request(t, "GET", route+"/items?first=0", "", "", http.StatusNotFound)
	a.request(t, "GET", route+"/input", "", "", http.StatusNotFound)
	after := adminTestJSON[workspaceTrashPage](t, a.request(t, "GET", workspaceTestTrash, "", "", http.StatusOK))
	if len(after.Items) != 100 || after.Items[0].ID != "a-099" || after.NextCursor != "" {
		t.Fatalf("ACL-denied trash row affected page: count %d, cursor %q", len(after.Items), after.NextCursor)
	}
}

func TestWorkspaceLibraryStableIdentityAcrossRestart(t *testing.T) {
	app, cfg, a, b := workspaceTestApp(t)
	ctx := t.Context()
	dir := filepath.Join(cfg.Sources[0].Files, "first")
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	move := func(src, dst string) {
		t.Helper()
		if err := os.Rename(src, dst); err != nil {
			t.Fatal(err)
		}
	}
	reconcile := func() {
		t.Helper()
		if err := app.reconcileSearch(ctx, "Demo"); err != nil {
			t.Fatal(err)
		}
	}
	marks := func(client adminTestClient) []workspaceMark {
		t.Helper()
		return adminTestJSON[[]workspaceMark](t, client.request(t, "GET", workspaceTestLibrary, "", "", http.StatusOK))
	}
	original := filepath.Join(dir, "note.txt")
	renamed := filepath.Join(dir, "renamed.txt")
	write(original, "original file")
	write(filepath.Join(cfg.Sources[0].Files, "second", "note.txt"), "other account")
	const body = `{"source":"Demo","path":"/note.txt","field":"opened","tag":"","enabled":true}`
	opened := adminTestJSON[workspaceMark](t, a.request(t, "PATCH", workspaceTestLibrary, body, "", http.StatusOK))
	if opened.Path != "/note.txt" || opened.Name != "note.txt" || opened.Type != "text/plain" ||
		opened.Opened == 0 || opened.Size != 13 || opened.Tags == nil {
		t.Fatalf("bad opened mark: %+v", opened)
	}
	if listed := marks(b); len(listed) != 0 {
		t.Fatalf("B received A's mark: %+v", listed)
	}
	b.request(t, "PATCH", workspaceTestLibrary, body, "", http.StatusOK)
	if listed := marks(b); len(listed) != 1 || listed[0].Path != "/note.txt" {
		t.Fatalf("B mark: %+v", listed)
	}
	a.request(t, "PATCH", workspaceTestLibrary, strings.Replace(body, "/note.txt", "/../second/note.txt", 1), "", http.StatusBadRequest)
	a.request(t, "PATCH", workspaceTestLibrary, strings.Replace(body, "opened", "favorite", 1), "", http.StatusBadRequest)

	reconcile()
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	// Change the mounted files while the app is offline.
	move(original, renamed)
	write(original, "replacement")
	app, err := Open(ctx, cfg, Dependencies{Now: func() time.Time { return *a.clock }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	a.app, b.app = app, app
	listed := marks(a)
	if len(listed) != 1 || listed[0].Path != "/renamed.txt" || listed[0].Opened != opened.Opened || listed[0].Size != opened.Size {
		t.Fatalf("restarted Library did not track original inode: %+v", listed)
	}
	meta, err := app.workspaceStat("Demo", "/first/note.txt")
	if err != nil {
		t.Fatal(err)
	}
	// Reproduce an inode-reuse collision without relying on allocator timing.
	if _, err := app.db.Writer.ExecContext(ctx, `INSERT INTO finder_library(user_id,source_name,inode,generation,path,opened)
		VALUES ('21','Demo',?,'different-generation','/first/note.txt',123)`, strconv.FormatUint(meta.Identity.Inode, 10)); err != nil {
		t.Fatal(err)
	}
	if listed := marks(a); len(listed) != 1 || listed[0].Path != "/renamed.txt" {
		t.Fatalf("Library attached stale generation to a replacement: %+v", listed)
	}
	ambiguous := filepath.Join(dir, "alias.txt")
	if err := os.Link(renamed, ambiguous); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if listed := marks(a); len(listed) != 0 {
		t.Fatalf("Library followed an ambiguous hard link: %+v", listed)
	}
	if err := os.Remove(ambiguous); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(cfg.Sources[0].Files, "second", "renamed.txt")
	move(renamed, outside)
	if err := os.Symlink(outside, renamed); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if listed := marks(a); len(listed) != 0 {
		t.Fatalf("Library followed an out-of-scope item or symlink: %+v", listed)
	}
	a.request(t, "PATCH", workspaceTestLibrary, strings.Replace(body, "/note.txt", "/renamed.txt", 1), "", http.StatusForbidden)
	if err := os.Remove(renamed); err != nil {
		t.Fatal(err)
	}
	move(outside, renamed)
	reconcile()
	if listed := marks(a); len(listed) != 1 || listed[0].Path != "/renamed.txt" {
		t.Fatalf("Library lost mark after source came back in scope: %+v", listed)
	}
	readOnly, file := cfg.Sources[1], "read-only.txt"
	write(filepath.Join(readOnly.Files, file), "archive")
	w := a.request(t, "PATCH", workspaceTestLibrary, fmt.Sprintf(`{"source":"Archive","path":"/%s","field":"opened"}`, file), "", http.StatusOK)
	if mark := adminTestJSON[workspaceMark](t, w); mark.Source != "Archive" || mark.Opened == 0 {
		t.Fatalf("read-only source metadata should be writable per account: %+v", mark)
	}
}

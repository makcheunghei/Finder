package app

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/search"
)

func loginP3bAdmin(t *testing.T, f *uploadFixture) {
	t.Helper()
	reply := f.request("", http.MethodPost, "/api/auth/login?username=admin&session=native", nil,
		http.StatusOK, "X-Password", "fixture-password")
	f.clients["admin"] = uploadClient{bearer: strings.TrimSpace(reply.Body.String())}
}

func writeP3bFile(t *testing.T, f *uploadFixture, relative, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.files, relative), []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestP3bReindexRefreshesOnlyAuthorizedSubtree(t *testing.T) {
	f := newUploadFixture(t)
	loginP3bAdmin(t, f)
	writeP3bFile(t, f, "second/old-sibling-canary.txt", "old index entry")
	if err := f.app.reconcileSearch(t.Context(), "Demo"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.files, "second/old-sibling-canary.txt")); err != nil {
		t.Fatal(err)
	}
	writeP3bFile(t, f, "first/subtree-canary.txt", "new scoped entry")
	writeP3bFile(t, f, "second/new-sibling-canary.txt", "new sibling entry")
	paths := func() []string {
		t.Helper()
		var found []string
		if err := f.app.searchIndex.Visit(t.Context(), "Demo", "/", "canary", func(batch []search.Entry) bool {
			for _, entry := range batch {
				found = append(found, entry.Path)
			}
			return true
		}); err != nil {
			t.Fatal(err)
		}
		return found
	}
	if got := paths(); !slices.Equal(got, []string{"/second/old-sibling-canary.txt"}) {
		t.Fatalf("unexpected initial index: %v", got)
	}

	request := func(path string) jobs.Request {
		return jobs.Request{Kind: "reindex", RequestID: jobs.NewID(),
			Items: []jobs.Item{{FromSource: "Demo", FromPath: path}}}
	}
	reject := func(user, path string, code int) {
		t.Helper()
		raw, err := json.Marshal(request(path))
		if err != nil {
			t.Fatal(err)
		}
		f.request(user, http.MethodPost, uploadJobsRoute, raw, code)
	}
	reject("first", "/", http.StatusForbidden)
	f.sql(`INSERT INTO source_acl_settings(source,deny_by_default) VALUES('Demo',1)`)
	f.sql(`INSERT INTO path_acls(source,path,user_id,rights,is_scope) VALUES('Demo','/first','1',?,0)`, policy.View)
	f.sql(`INSERT INTO path_acl_policies(source,path,deny_all) VALUES('Demo','/first/denied',1)`)
	reject("admin", "/denied", http.StatusForbidden)
	reject("admin", "/../second", http.StatusBadRequest)

	// The original root payload is scoped to /first for this administrator.
	job := f.submit("admin", request("/"))
	f.done("admin", job.ID, "completed")
	if len(job.Items) != 1 || job.Items[0].FromPath != "/" || job.Name != "Demo" {
		t.Fatalf("reindex exposed a canonical path: %+v", job.Items)
	}
	if got := paths(); !slices.Equal(got, []string{"/first/subtree-canary.txt", "/second/old-sibling-canary.txt"}) {
		t.Fatalf("subtree refresh changed the sibling index: %v", got)
	}

	f.sql("DELETE FROM source_acl_settings WHERE source='Demo'")
	// Omitting the optional path selects the unrestricted source root.
	job = f.submit("admin", request(""))
	f.done("admin", job.ID, "completed")
	if got := paths(); !slices.Equal(got, []string{"/first/subtree-canary.txt", "/second/new-sibling-canary.txt"}) {
		t.Fatalf("source-root reindex did not refresh both subtrees: %v", got)
	}
}

func TestP3bReindexRejectsUnauthorizedBatchItem(t *testing.T) {
	f := newUploadFixture(t)
	loginP3bAdmin(t, f)
	f.sql(`INSERT INTO path_acl_policies(source,path,deny_all) VALUES('Demo','/second',1)`)
	request := jobs.Request{Kind: "reindex", RequestID: jobs.NewID(), Items: []jobs.Item{
		{FromSource: "Demo", FromPath: "/first"},
		{FromSource: "Demo", FromPath: "/second"},
	}}
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	f.request("admin", http.MethodPost, uploadJobsRoute, raw, http.StatusForbidden)
	var count int
	if err := f.app.db.Reader.QueryRowContext(t.Context(),
		"SELECT count(*) FROM finder_jobs WHERE request_id=?", request.RequestID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("unauthorized batch persisted %d jobs: %v", count, err)
	}
}

func TestP3bReindexResumesAfterRestartAndReplaysRequest(t *testing.T) {
	f := newUploadFixture(t)
	loginP3bAdmin(t, f)
	writeP3bFile(t, f, "first/manual-first.txt", "first folder")
	writeP3bFile(t, f, "second/manual-second.txt", "second folder")
	request := jobs.Request{Kind: "reindex", RequestID: jobs.NewID(), Items: []jobs.Item{
		{FromSource: "Demo", FromPath: "/first"},
		{FromSource: "Demo", FromPath: "/second"},
	}}
	var job workspaceJob
	func() {
		// Keep the second item queued behind a normal overlapping operation.
		release, err := f.app.lockJobPaths(t.Context(), jobPath{"Demo", "/second"})
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		job = f.submit("admin", request)
		f.wait("admin", job.ID, func(j workspaceJob) bool { return j.State == "running" && j.Completed == 1 })
		if err := f.app.Close(); err != nil {
			t.Fatal(err)
		}
	}()
	f.open()
	paused := f.done("admin", job.ID, "paused")
	if paused.Completed != 1 || paused.Count != 2 {
		t.Fatalf("restart changed committed progress: %+v", paused)
	}
	f.request("admin", http.MethodPost, uploadJobsRoute+"/"+job.ID+"/resume", nil, http.StatusOK)
	done := f.done("admin", job.ID, "completed")
	if done.Completed != 2 || done.Count != 2 {
		t.Fatalf("resume produced incorrect counters: %+v", done)
	}
	if replay := f.submit("admin", request); replay.ID != job.ID || replay.State != "completed" {
		t.Fatalf("request ID replay did not return the committed job: %+v", replay)
	}
	request.Items = request.Items[:1]
	changed, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	f.request("admin", http.MethodPost, uploadJobsRoute, changed, http.StatusConflict)
}

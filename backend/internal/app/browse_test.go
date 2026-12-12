package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"finder.local/backend/internal/policy"
)

func TestBrowseScopeAliasFiltersAndRefreshes(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"team/folder", "team/private", "sibling"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for name, contents := range map[string]string{
		"team/note.txt": "visible text", "team/photo.PNG": "fixture", "team/private/secret.txt": "private",
		"sibling/outside.txt": "out of scope",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../sibling", filepath.Join(root, "team", "link")); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(1700000000, 123456789)
	if err := os.Chtimes(filepath.Join(root, "team", "note.txt"), stamp, stamp); err != nil {
		t.Fatal(err)
	}
	a, err := Open(t.Context(), Config{
		BaseURL: "/finder/", Database: filepath.Join(t.TempDir(), "finder.sqlite"),
		Sources:        []SourceConfig{{Name: "Demo", Files: root, ReadOnly: true}},
		BootstrapAdmin: BootstrapAdmin{Username: "admin", PasswordEnv: "TEST_BROWSE_PASSWORD"},
	}, Dependencies{LookupEnv: func(string) (string, bool) { return "browse-fixture-pw!", true }})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	hash, err := hashPassword("browse-fixture-pw!")
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.db.Writer.ExecContext(t.Context(), `
INSERT INTO users(id, username, password_hash) VALUES ('83', 'team-user', ?), ('84', 'download-user', ?);
INSERT INTO path_acls(source,path,user_id,rights,is_scope)
VALUES ('Demo','/team','83',29,1), ('Demo','/team','84',2,1);
INSERT INTO path_acl_policies(source,path,deny_all) VALUES ('Demo','/team/private',1);`, hash, hash)
	if err != nil {
		t.Fatal(err)
	}
	login := webTestRequest(a, http.MethodPost, "/finder/api/auth/login?username=team-user&session=finder-web", map[string]string{"X-Password": "browse-fixture-pw!"})
	if login.Code != http.StatusNoContent {
		t.Fatalf("login = %d, %s", login.Code, login.Body)
	}
	headers := make(map[string]string)
	for _, cookie := range login.Result().Cookies() {
		if cookie.Name == mainCookie {
			headers["Cookie"] = cookie.Name + "=" + cookie.Value
		}
	}
	call := func(name, flags string, status int) string {
		t.Helper()
		r := webTestRequest(a, http.MethodGet, "/finder/api/resources?source=Demo&path="+url.QueryEscape(name)+flags, headers)
		if r.Code != status {
			t.Fatalf("GET resources %q = %d, want %d: %s", name, r.Code, status, r.Body)
		}
		return r.Body.String()
	}
	decode := func(body string) browseResponse {
		t.Helper()
		var response browseResponse
		if err := json.Unmarshal([]byte(body), &response); err != nil {
			t.Fatal(err)
		}
		return response
	}
	listing := decode(call("/", "&skipExtendedAttrs=true&viewTokens=false", http.StatusOK))
	if listing.Name != "Demo" || listing.Type != "directory" || listing.Size != 0 || listing.Files == nil ||
		listing.Folders == nil || len(*listing.Files) != 2 || len(*listing.Folders) != 1 || (*listing.Folders)[0].Name != "folder" {
		t.Fatalf("scoped listing = %+v", listing)
	}
	for _, entry := range *listing.Files {
		if entry.ViewToken != "" || entry.HasPreview {
			t.Fatalf("fast listing should skip preview attributes: %+v", entry)
		}
	}
	note := decode(call("/note.txt", "&content=true", http.StatusOK))
	if note.Name != "note.txt" || note.Type != "text/plain" || note.Modified != stamp.Format(time.RFC3339Nano) ||
		note.Size != 12 || note.Content != "visible text" || note.Files != nil || note.Folders != nil {
		t.Fatalf("metadata = %+v", note)
	}
	image, err := a.sources["Demo"].StatRead("team/photo.PNG")
	if err != nil {
		t.Fatal(err)
	}
	if preview := decode(call("/photo.PNG", "&viewTokens=true", http.StatusOK)); !preview.HasPreview ||
		preview.Type != "image/png" || image.Identity.Known() != (preview.ViewToken != "") {
		t.Fatalf("image metadata = %+v", preview)
	}
	if want, got := call("/private/secret.txt", "", http.StatusForbidden), call("/private/missing.txt", "", http.StatusForbidden); got != want {
		t.Fatalf("denied paths leak existence: %s != %s", got, want)
	}
	call("/../sibling/outside.txt", "", http.StatusBadRequest)
	call("/sibling/outside.txt", "", http.StatusNotFound)
	call("/link/outside.txt", "", http.StatusForbidden)
	call("/team/note.txt", "", http.StatusNotFound)
	call("/note.txt", "&viewTokens=unknown", http.StatusBadRequest)

	if err := os.Rename(filepath.Join(root, "team", "note.txt"), filepath.Join(root, "team", "renamed.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "team", "photo.PNG")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "team", "new.txt"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	next := call("/", "", http.StatusOK)
	if strings.Contains(next, "note.txt") || strings.Contains(next, "photo.PNG") ||
		!strings.Contains(next, "renamed.txt") || !strings.Contains(next, "new.txt") {
		t.Fatalf("listing missed external changes: %s", next)
	}
	viewer := policy.Principal{UserID: "83"}
	if _, err := a.resolveRead(t.Context(), viewer, "Demo", "/renamed.txt", policy.Download); !errors.Is(err, errForbidden) {
		t.Fatalf("view-only user obtained download handle: %v", err)
	}
	if _, err := a.resolveRead(t.Context(), viewer, "Demo", "/renamed.txt", policy.Modify); !errors.Is(err, errForbidden) {
		t.Fatalf("read-only source allowed modify: %v", err)
	}
	downloadOnly := policy.Principal{UserID: "84"}
	target, err := a.resolveRead(t.Context(), downloadOnly, "Demo", "/renamed.txt", policy.Download)
	if err != nil {
		t.Fatal(err)
	}
	defer target.File.Close()
	if _, ok := target.ACL.Scope("Demo"); ok || target.Path != "/team/renamed.txt" {
		t.Fatalf("download-only source leaked a listing scope or resolved the wrong path: %q", target.Path)
	}
}

func TestBrowseHiddenPreference(t *testing.T) {
	f := newUploadFixture(t)
	writeArchiveFixture(t, f, ".note", []byte("private"))
	writeArchiveFixture(t, f, ".folder/note", []byte("inside"))
	writeArchiveFixture(t, f, "visible.txt", []byte("visible"))
	for _, show := range []bool{false, true, false} {
		body, err := json.Marshal(map[string]any{"which": []string{"showHidden"}, "data": map[string]bool{"showHidden": show}})
		if err != nil {
			t.Fatal(err)
		}
		f.request("first", "PATCH", "/api/users", body, http.StatusNoContent)
		listing := f.request("first", "GET", "/api/resources?source=Demo&path=/", nil, 200).Body.String()
		if !strings.Contains(listing, "visible.txt") || strings.Contains(listing, ".note") != show || strings.Contains(listing, ".folder") != show {
			t.Fatal(listing)
		}
		f.request("first", "GET", "/api/resources?source=Demo&path=/.note", nil, 200)
	}
}

package app

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"finder.local/backend/internal/policy"
)

func newPublicShareFixture(t *testing.T, root string) *previewFixture {
	t.Helper()
	f := newPreviewFixture(t)
	f.addUser(t, "2", "share-owner", policy.View|policy.Download)
	f.exec(t, `INSERT INTO shares(hash,user_id,source,path) VALUES ('race','2','Demo',?)`, root)
	return f
}

// The existing request clock is read before each share lookup. Count those
// reads in passwordless requests to run a mutation exactly between opening
// the descriptor and reading the latest DB binding, with no sleep or hook in
// the public share handler. Token redemption reads the clock once more first.
func mutateAtShareClock(t *testing.T, f *previewFixture, read int, mutate func()) func() {
	t.Helper()
	now := f.app.clock
	calls := 0
	f.app.clock = func() time.Time {
		calls++
		if calls == read {
			mutate()
		}
		return now()
	}
	return func() {
		t.Helper()
		f.app.clock = now
		if calls < read {
			t.Fatalf("request never reached validation boundary %d (clock called %d times)", read, calls)
		}
	}
}

func TestPublicShareRevalidatesOpenHandleBeforeResponding(t *testing.T) {
	const (
		list = "/public/api/resources"
		dl   = "/public/api/resources/download"
		view = "/public/api/resources/view"
		shot = "/public/api/resources/preview"
	)
	tests := []struct {
		name, method, route string
		clockRead           int
		status              int
		change              func(*testing.T, *previewFixture)
	}{
		{
			name: "listing directory replaced", method: "GET", route: list, clockRead: 2, status: http.StatusNotFound,
			change: func(t *testing.T, f *previewFixture) { replaceSharedDirectory(t, f) },
		},
		{
			name: "HEAD disabled before response", method: "HEAD", route: dl, clockRead: 3, status: http.StatusNotFound,
			change: func(t *testing.T, f *previewFixture) {
				f.exec(t, `INSERT INTO finder_disabled_shares(hash,trash_pending) VALUES ('race',1)`)
			},
		},
		{
			name: "download generation edited before accounting", method: "GET", route: dl, clockRead: 3, status: http.StatusNotFound,
			change: func(t *testing.T, f *previewFixture) {
				file := filepath.Join(f.root, "shared", "note.txt")
				meta, err := os.Stat(file)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte("foreign-text"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(file, meta.ModTime(), meta.ModTime()); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "download owner loses permission", method: "GET", route: dl, clockRead: 2, status: http.StatusForbidden,
			change: func(t *testing.T, f *previewFixture) {
				f.exec(t, `UPDATE path_acls SET rights=? WHERE user_id='2'`, policy.View)
			},
		},
		{
			name: "preview settings edited during render", method: "GET", route: shot, clockRead: 3, status: http.StatusNotFound,
			change: func(t *testing.T, f *previewFixture) {
				f.exec(t, `UPDATE shares SET share_settings='{"disableFileViewer":true}' WHERE hash='race'`)
			},
		},
		{
			name: "view opens replacement after initial share lookup", method: "GET", route: view, clockRead: 2, status: http.StatusNotFound,
			change: func(t *testing.T, f *previewFixture) {
				f.exec(t, `INSERT INTO finder_disabled_shares(hash) VALUES ('race')`)
				replaceSharedDirectory(t, f)
			},
		},
		{
			name: "view binding generation changed", method: "GET", route: view, clockRead: 3, status: http.StatusNotFound,
			change: func(t *testing.T, f *previewFixture) {
				f.exec(t, `UPDATE shares SET version=version+1 WHERE hash='race'`)
			},
		},
		{
			name: "media password changed", method: "GET", route: "/public/api/media/stream", clockRead: 3, status: http.StatusNotFound,
			change: func(t *testing.T, f *previewFixture) {
				f.exec(t, `UPDATE shares SET password_hash='synthetic-change' WHERE hash='race'`)
			},
		},
		{
			name: "listing owner rebound", method: "GET", route: list, clockRead: 2, status: http.StatusNotFound,
			change: func(t *testing.T, f *previewFixture) {
				f.addUser(t, "3", "new-owner", policy.View|policy.Download)
				f.exec(t, `UPDATE shares SET user_id='3' WHERE hash='race'`)
			},
		},
		{
			name: "listing share path changed", method: "GET", route: list, clockRead: 2, status: http.StatusNotFound,
			change: func(t *testing.T, f *previewFixture) {
				f.exec(t, `UPDATE shares SET path='/shared/nested' WHERE hash='race'`)
			},
		},
		{
			name: "listing share expiration changed", method: "GET", route: list, clockRead: 2, status: http.StatusNotFound,
			change: func(t *testing.T, f *previewFixture) {
				f.exec(t, `UPDATE shares SET expire=? WHERE hash='race'`, f.now.Add(time.Hour).Unix())
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newPublicShareFixture(t, "/shared")
			params := url.Values{"hash": {"race"}, "file": {"/note.txt"}, "size": {"small"}}
			if tc.route == shot {
				params.Set("path", "/wide.png")
			}
			if tc.route == view || tc.route == "/public/api/media/stream" {
				grant := previewTestJSON[previewTokenResponse](t, f.call("POST", "/public/api/resources/view-token",
					url.Values{"hash": {"race"}}, "", nil, nil))
				params.Set("viewToken", grant.ViewToken)
			}
			checkBoundary := mutateAtShareClock(t, f, tc.clockRead, func() { tc.change(t, f) })
			res := f.call(tc.method, tc.route, params, "", nil, map[string]string{"Range": "bytes=0-3"})
			checkBoundary()
			previewCheckStatus(t, res, tc.status)
			for _, header := range []string{"ETag", "Last-Modified", "Content-Disposition", "Content-Range", "Accept-Ranges"} {
				if res.Header().Get(header) != "" {
					t.Errorf("denied response exposed %s", header)
				}
			}
			if strings.Contains(res.Body.String(), "fixture-text") || strings.Contains(res.Body.String(), "foreign-text") ||
				strings.Contains(res.Body.String(), "note.txt") || strings.Contains(res.Body.String(), "replacement-name.txt") {
				t.Fatalf("denied response exposed file data: %s", res.Body)
			}
			if f.downloadCount(t, "race") != 0 {
				t.Fatal("denied response increased download count")
			}
		})
	}
}

func TestPublicShareRechecksOwnerAdminAfterOpen(t *testing.T) {
	f := newPublicShareFixture(t, "/shared")
	f.exec(t, `UPDATE shares SET user_id='1' WHERE hash='race'`)
	checkBoundary := mutateAtShareClock(t, f, 2, func() {
		f.exec(t, `UPDATE users SET admin=0 WHERE id='1'`)
	})
	res := f.call("HEAD", "/public/api/resources/download",
		url.Values{"hash": {"race"}, "file": {"/note.txt"}}, "", nil, nil)
	checkBoundary()
	previewCheckStatus(t, res, http.StatusForbidden)
}

func replaceSharedDirectory(t *testing.T, f *previewFixture) {
	t.Helper()
	dir := filepath.Join(f.root, "shared")
	if err := os.Rename(dir, filepath.Join(f.root, "formerly-shared")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("foreign-text"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "replacement-name.txt"), []byte("new listing entry"), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestPublicShareListingUsesFinalDescendantACL(t *testing.T) {
	f := newPublicShareFixture(t, "/shared")
	checkBoundary := mutateAtShareClock(t, f, 3, func() {
		f.exec(t, `INSERT INTO path_acl_policies(source,path,deny_all) VALUES ('Demo','/shared/note.txt',1)`)
	})
	res := f.call("GET", "/public/api/resources", url.Values{"hash": {"race"}}, "", nil, nil)
	checkBoundary()
	listing := previewTestJSON[browseResponse](t, res)
	if listing.Files == nil {
		t.Fatalf("directory listing omitted files: %s", res.Body)
	}
	var names []string
	for _, file := range *listing.Files {
		names = append(names, file.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"secret.txt", "wide.png"}) {
		t.Fatalf("listing exposed revoked child or dropped an accessible one: %s", res.Body)
	}
}

func TestPublicShareViewTokensBindFileAndDirectoryGeneration(t *testing.T) {
	t.Run("file edition", func(t *testing.T) {
		f := newPublicShareFixture(t, "/shared/note.txt")
		params := url.Values{"hash": {"race"}, "file": {"/"}}
		grant := previewTestJSON[previewTokenResponse](t, f.call("POST", "/public/api/resources/view-token", params, "", nil, nil))
		params.Set("viewToken", grant.ViewToken)
		const view = "/public/api/resources/view"
		previewCheckStatus(t, f.call("GET", view, params, "", nil, nil), http.StatusOK)
		name := filepath.Join(f.root, "shared", "note.txt")
		if err := os.Rename(name, name+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte("foreign-text"), 0600); err != nil {
			t.Fatal(err)
		}
		previewCheckStatus(t, f.call("GET", view, params, "", nil, nil), http.StatusForbidden)
	})

	t.Run("directory incarnation", func(t *testing.T) {
		f := newPublicShareFixture(t, "/shared")
		params := url.Values{"hash": {"race"}, "file": {"/note.txt"}}
		grant := previewTestJSON[previewTokenResponse](t, f.call("POST", "/public/api/resources/view-token", params, "", nil, nil))
		params.Set("viewToken", grant.ViewToken)
		const view = "/public/api/resources/view"
		if err := os.WriteFile(filepath.Join(f.root, "shared", "extra.txt"), []byte("extra"), 0600); err != nil {
			t.Fatal(err)
		}
		previewCheckStatus(t, f.call("GET", view, params, "", nil, nil), http.StatusOK)
		replaceSharedDirectory(t, f)
		previewCheckStatus(t, f.call("GET", view, params, "", nil, nil), http.StatusForbidden)
	})
}

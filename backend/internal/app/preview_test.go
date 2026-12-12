package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/store"
)

type previewFixture struct {
	app       *App
	handler   http.Handler
	root      string
	directory string
	now       time.Time
}

func newPreviewFixture(t *testing.T) *previewFixture {
	t.Helper()
	ctx := context.Background()
	parent := t.TempDir()
	files := filepath.Join(parent, "files")
	if err := os.MkdirAll(filepath.Join(files, "shared", "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"shared/note.txt":        "fixture-text",
		"shared/secret.txt":      "denied item",
		"shared/nested/doc.pdf":  "%PDF-1.4\n% fixture bytes\n%%EOF\n",
		"shared/nested/tone.wav": "RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x40\x1f\x00\x00\x01\x00\x08\x00data\x00\x00\x00\x00",
		"shared-lookalike.txt":   "outside share",
	} {
		if err := os.WriteFile(filepath.Join(files, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	im, err := os.Create(filepath.Join(files, "shared", "wide.png"))
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(im, image.NewRGBA(image.Rect(0, 0, 520, 260))); err != nil {
		im.Close()
		t.Fatal(err)
	}
	if err := im.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../shared-lookalike.txt", filepath.Join(files, "shared", "link.txt")); err != nil {
		t.Fatal(err)
	}

	f := &previewFixture{now: time.Now().Truncate(time.Second), root: files, directory: parent}
	app, err := Open(ctx, Config{
		BaseURL:   "/finder/",
		PublicURL: "https://finder.example.invalid/finder/",
		Database:  filepath.Join(t.TempDir(), "preview.sqlite"),
		Sources:   []SourceConfig{{Name: "Demo", Files: files, ReadOnly: true}},
		BootstrapAdmin: BootstrapAdmin{
			Username: "fixture-admin", PasswordEnv: "FIXTURE_PREVIEW_PASSWORD",
		},
	}, Dependencies{
		Now: func() time.Time { return f.now },
		LookupEnv: func(name string) (string, bool) {
			if name == "FIXTURE_PREVIEW_PASSWORD" {
				return "test-only-credential", true
			}
			return "", false
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	})
	f.app, f.handler = app, app
	return f
}

func (f *previewFixture) exec(t *testing.T, statement string, args ...any) {
	t.Helper()
	if _, err := f.app.db.Writer.Exec(statement, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *previewFixture) addUser(t *testing.T, id, username string, rights policy.Action) {
	t.Helper()
	f.exec(t, `INSERT INTO users(id,username,password_hash) VALUES(?,?,'')`, id, username)
	f.exec(t, `INSERT INTO path_acls(source,path,user_id,rights,is_scope) VALUES('Demo','/shared',?,?,1)`, id, rights)
}

func (f *previewFixture) session(t *testing.T, id string) session {
	t.Helper()
	var s session
	ctx := context.Background()
	if err := store.Write(ctx, f.app.db.Writer, func(tx *sql.Tx) error {
		var err error
		s, err = f.app.mint(ctx, tx, id, nativeAudience, false, session{})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

func (f *previewFixture) call(method, route string, params url.Values, bearer string, cookie *http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://finder.example.invalid/finder"+route+"?"+params.Encode(), nil)
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

func previewCheckStatus(t *testing.T, got *httptest.ResponseRecorder, want int) {
	t.Helper()
	if got.Code != want {
		t.Fatalf("status %d, want %d: %s", got.Code, want, got.Body)
	}
}

func previewTestJSON[T any](t *testing.T, got *httptest.ResponseRecorder) T {
	t.Helper()
	previewCheckStatus(t, got, http.StatusOK)
	var out T
	if err := json.Unmarshal(got.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *previewFixture) issue(t *testing.T, who session) string {
	t.Helper()
	return previewTestJSON[previewTokenResponse](t, f.call("POST", "/api/resources/view-token",
		url.Values{"source": {"Demo"}}, who.Raw, nil, nil)).ViewToken
}

func TestP2PreviewReadOnlyViewAndMaterialization(t *testing.T) {
	f := newPreviewFixture(t)
	f.addUser(t, "2", "viewer", policy.View)
	viewer := f.session(t, "2")
	token := f.issue(t, viewer)
	f.addUser(t, "3", "download-only", policy.Download)
	downloader := f.session(t, "3")
	previewCheckStatus(t, f.call("POST", "/api/resources/view-token",
		url.Values{"source": {"Demo"}}, downloader.Raw, nil, nil), http.StatusForbidden)
	previewCheckStatus(t, f.call("GET", "/api/resources/download",
		url.Values{"source": {"Demo"}, "file": {"/note.txt"}}, downloader.Raw, nil, nil), http.StatusOK)
	params := url.Values{"source": {"Demo"}, "file": {"/note.txt"}, "viewToken": {token}}

	view := f.call("GET", "/api/resources/view", params, viewer.Raw, nil, map[string]string{"Range": "bytes=0-3"})
	previewCheckStatus(t, view, http.StatusPartialContent)
	if view.Body.String() != "fixt" || view.Header().Get("Content-Range") != "bytes 0-3/12" ||
		view.Header().Get("Accept-Ranges") != "bytes" || view.Header().Get("ETag") == "" {
		t.Fatalf("preview range headers/body: %v %q", view.Header(), view.Body)
	}
	previewCheckStatus(t, f.call("GET", "/api/resources/download", params, viewer.Raw, nil, nil), http.StatusForbidden)
	previewCheckStatus(t, f.call("GET", "/api/resources/view", params, f.session(t, "2").Raw, nil, nil), http.StatusForbidden)
	previewCheckStatus(t, f.call("GET", "/api/resources/view", params, f.session(t, "1").Raw, nil, nil), http.StatusForbidden)

	params.Set("file", "/nested/doc.pdf")
	pdf := f.call("HEAD", "/api/resources/view", params, viewer.Raw, nil, nil)
	previewCheckStatus(t, pdf, http.StatusOK)
	if pdf.Header().Get("Content-Type") != "application/pdf" || pdf.Body.Len() != 0 {
		t.Fatalf("PDF.js source HEAD: %v %q", pdf.Header(), pdf.Body)
	}
	params.Set("file", "/nested/tone.wav")
	media := f.call("GET", "/api/media/stream", params, "",
		&http.Cookie{Name: mainCookie, Value: viewer.Raw}, map[string]string{"Range": "bytes=0-3"})
	previewCheckStatus(t, media, http.StatusPartialContent)
	if media.Body.String() != "RIFF" || !strings.HasPrefix(media.Header().Get("Content-Type"), "audio/") {
		t.Fatalf("Apple cookie stream: %v %q", media.Header(), media.Body)
	}

	admin := f.session(t, "1")
	dl := url.Values{"source": {"Demo"}, "file": {"/shared/note.txt"}}
	response := f.call("GET", "/api/resources/download", dl, admin.Raw, nil, nil)
	previewCheckStatus(t, response, http.StatusOK)
	if response.Body.String() != "fixture-text" || !strings.HasPrefix(response.Header().Get("Content-Disposition"), "attachment;") {
		t.Fatalf("materialization: %v %q", response.Header(), response.Body)
	}
	etag := response.Header().Get("ETag")
	previewCheckStatus(t, f.call("GET", "/api/resources/download", dl, admin.Raw, nil, map[string]string{"If-None-Match": etag}), http.StatusNotModified)
	response = f.call("GET", "/api/resources/download", dl, admin.Raw, nil, map[string]string{"If-Range": etag, "Range": "bytes=-4"})
	previewCheckStatus(t, response, http.StatusPartialContent)
	if response.Body.String() != "text" || response.Header().Get("Content-Range") != "bytes 8-11/12" {
		t.Fatalf("conditional suffix range: %v %q", response.Header(), response.Body)
	}
	previewCheckStatus(t, f.call("GET", "/api/resources/download", dl, admin.Raw, nil, map[string]string{"Range": "bytes=600-999"}), http.StatusRequestedRangeNotSatisfiable)

	thumb := f.call("GET", "/api/resources/preview",
		url.Values{"source": {"Demo"}, "path": {"/wide.png"}, "size": {"small"}}, viewer.Raw, nil, nil)
	previewCheckStatus(t, thumb, http.StatusOK)
	pixels, err := png.DecodeConfig(thumb.Body)
	if err != nil || pixels.Width != 256 || pixels.Height != 128 || thumb.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("generated thumbnail: %v, %+v, %v", err, pixels, thumb.Header())
	}
	entries, err := os.ReadDir(f.directory)
	if err != nil || len(entries) != 1 || entries[0].Name() != "files" {
		t.Fatalf("read-only root acquired work files: %v, %v", entries, err)
	}
}

func TestP2PreviewFileBoundGeneration(t *testing.T) {
	f := newPreviewFixture(t)
	admin := f.session(t, "1")
	name := filepath.Join(f.root, "shared", "note.txt")
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(f.directory, "replacement.txt")
	if err := os.WriteFile(staged, []byte("newfile-text"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(staged, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}

	scopeToken := f.issue(t, admin)
	fileListing := previewTestJSON[browseEntry](t, f.call("GET", "/api/resources",
		url.Values{"source": {"Demo"}, "path": {"/shared/note.txt"}, "viewTokens": {"true"}}, admin.Raw, nil, nil))
	if fileListing.ViewToken == "" {
		t.Fatal("no file-bound view token in listing")
	}
	params := url.Values{"source": {"Demo"}, "file": {"/shared/note.txt"}, "viewToken": {fileListing.ViewToken}}
	original := f.call("GET", "/api/resources/view", params, admin.Raw, nil, nil)
	previewCheckStatus(t, original, http.StatusOK)

	// Swap in a different inode with identical length and mtime.
	if err := os.Rename(staged, name); err != nil {
		t.Fatal(err)
	}
	previewCheckStatus(t, f.call("GET", "/api/resources/view", params, admin.Raw, nil, nil), http.StatusForbidden)
	params.Set("viewToken", scopeToken)
	current := f.call("GET", "/api/resources/view", params, admin.Raw, nil, nil)
	previewCheckStatus(t, current, http.StatusOK)
	if current.Body.String() != "newfile-text" || current.Header().Get("ETag") == original.Header().Get("ETag") {
		t.Fatalf("replacement was not reflected in the ETag/body: %v %q", current.Header(), current.Body)
	}
	f.now = f.now.Add(previewTokenLifetime)
	previewCheckStatus(t, f.call("GET", "/api/resources/view", params, admin.Raw, nil, nil), http.StatusForbidden)
}

func TestP2PreviewWildcardTracksLiveScope(t *testing.T) {
	f := newPreviewFixture(t)
	f.addUser(t, "2", "viewer", policy.View)
	viewer := f.session(t, "2")
	private := url.Values{"source": {"Demo"}, "file": {"/note.txt"}, "viewToken": {f.issue(t, viewer)}}
	bound := previewTestJSON[browseEntry](t, f.call("GET", "/api/resources",
		url.Values{"source": {"Demo"}, "path": {"/note.txt"}, "viewTokens": {"true"}}, viewer.Raw, nil, nil)).ViewToken

	f.exec(t, `INSERT INTO shares(hash,user_id,source,path) VALUES ('scope-share','2','Demo','/shared')`)
	public := url.Values{"hash": {"scope-share"}, "file": {"/note.txt"}}
	grant := previewTestJSON[previewTokenResponse](t, f.call("POST", "/public/api/resources/view-token", public, "", nil, nil))
	public.Set("viewToken", grant.ViewToken)

	if err := os.WriteFile(filepath.Join(f.root, "shared", "new-sibling.txt"), []byte("new sibling"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		name    string
		content string
	}{
		{"/note.txt", "fixture-text"},
		{"/new-sibling.txt", "new sibling"},
	} {
		private.Set("file", item.name)
		public.Set("file", item.name)
		for _, response := range []*httptest.ResponseRecorder{
			f.call("GET", "/api/resources/view", private, viewer.Raw, nil, nil),
			f.call("GET", "/public/api/resources/view", public, "", nil, nil),
		} {
			previewCheckStatus(t, response, http.StatusOK)
			if response.Body.String() != item.content {
				t.Fatalf("scope grant returned wrong bytes for %s: %q", item.name, response.Body)
			}
		}
	}

	// A listing token still belongs only to its original file generation.
	previewCheckStatus(t, f.call("GET", "/api/resources/view",
		url.Values{"source": {"Demo"}, "file": {"/new-sibling.txt"}, "viewToken": {bound}}, viewer.Raw, nil, nil), http.StatusForbidden)
	previewCheckStatus(t, f.call("GET", "/api/resources/view",
		url.Values{"source": {"Demo"}, "file": {"/note.txt"}, "viewToken": {bound}}, viewer.Raw, nil, nil), http.StatusOK)

	f.exec(t, `UPDATE path_acls SET rights=0 WHERE user_id='2' AND source='Demo' AND is_scope=1`)
	previewCheckStatus(t, f.call("GET", "/api/resources/view", private, viewer.Raw, nil, nil), http.StatusForbidden)
	previewCheckStatus(t, f.call("GET", "/public/api/resources/view", public, "", nil, nil), http.StatusForbidden)
}

func (f *previewFixture) downloadCount(t *testing.T, hash string) int {
	t.Helper()
	var count int
	if err := f.app.db.Reader.QueryRow(`SELECT downloads FROM shares WHERE hash=?`, hash).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestP2PreviewPublicShareReadsAndCounts(t *testing.T) {
	f := newPreviewFixture(t)
	f.addUser(t, "2", "share-owner", policy.View|policy.Download)
	f.exec(t, `INSERT INTO path_acls(source,path,user_id,rights,deny)
		VALUES('Demo','/shared/secret.txt','2',?,1)`, policy.View|policy.Download)
	passwordHash, err := hashPassword("sample+% password!")
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `INSERT INTO shares(hash,user_id,source,path,password_hash,expire,share_settings)
		VALUES ('fixture-share','2','Demo','/shared',?,?,'{"title":"Fixture share","shareType":"normal"}'),
		       ('other-share','2','Demo','/shared',?,0,'{}'),
		       ('blocked-download','2','Demo','/shared',NULL,0,'{"disableDownload":true}'),
		       ('blocked-view','2','Demo','/shared',NULL,0,'{"disableFileViewer":true}'),
		       ('single-file','2','Demo','/shared/note.txt',NULL,0,'{}'),
		       ('disabled','2','Demo','/shared',NULL,0,'{}')`,
		passwordHash, f.now.Add(time.Minute).Unix(), passwordHash)
	f.exec(t, `INSERT INTO finder_disabled_shares(hash) VALUES ('disabled')`)

	public := url.Values{"hash": {"fixture-share"}}
	info := previewTestJSON[map[string]any](t, f.call("GET", "/public/api/share/info", public, "", nil, nil))
	if info["title"] != "Fixture share" || info["hasPassword"] != true ||
		info["shareURL"] != "https://finder.example.invalid/finder/public/share/fixture-share/" {
		t.Fatalf("share info: %v", info)
	}
	previewCheckStatus(t, f.call("GET", "/public/api/resources", public, "", nil, nil), http.StatusUnauthorized)
	previewCheckStatus(t, f.call("GET", "/public/api/resources", public, "", nil, map[string]string{"X-SHARE-PASSWORD": "wrong"}), http.StatusUnauthorized)

	listing := f.call("GET", "/public/api/resources", public, "", nil, map[string]string{"X-SHARE-PASSWORD": "sample%2B%25%20password%21"})
	result := previewTestJSON[struct {
		Folders []struct{ Name string }
		Files   []struct{ Name string }
	}](t, listing)
	var listed []string
	for _, file := range result.Files {
		listed = append(listed, file.Name)
	}
	if len(result.Folders) != 1 || result.Folders[0].Name != "nested" || len(listed) != 2 ||
		!slices.Contains(listed, "note.txt") || !slices.Contains(listed, "wide.png") {
		t.Fatalf("share listing crossed ACL/link boundary: %+v", result)
	}
	cookies := listing.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != previewShareCookieName || cookies[0].Path != "/finder/" ||
		!cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("share cookie: %v", cookies)
	}
	cookie := cookies[0]
	badPath := url.Values{"hash": {"fixture-share"}, "path": {"/../shared-lookalike.txt"}}
	previewCheckStatus(t, f.call("GET", "/public/api/resources", badPath, "", cookie, nil), http.StatusBadRequest)
	badPath.Set("path", "/secret.txt")
	previewCheckStatus(t, f.call("GET", "/public/api/resources", badPath, "", cookie, nil), http.StatusForbidden)
	public.Set("hash", "other-share")
	previewCheckStatus(t, f.call("GET", "/public/api/resources", public, "", cookie, nil), http.StatusUnauthorized)
	public.Set("hash", "fixture-share")
	grant := previewTestJSON[previewTokenResponse](t, f.call("POST", "/public/api/resources/view-token", public, "", cookie, nil))
	if grant.ExpiresAt != f.now.Add(time.Minute).Unix() {
		t.Fatalf("token outlives its share: %d", grant.ExpiresAt)
	}
	public.Set("file", "/note.txt")
	public.Set("viewToken", grant.ViewToken)
	previewCheckStatus(t, f.call("GET", "/public/api/resources/view", public, "", nil, nil), http.StatusUnauthorized)
	previewCheckStatus(t, f.call("GET", "/public/api/resources/view", public, "", cookie, map[string]string{"Range": "bytes=0-3"}), http.StatusPartialContent)
	if f.downloadCount(t, "fixture-share") != 0 {
		t.Fatal("listing or view increased download count")
	}
	dl := f.call("HEAD", "/public/api/resources/download", public, "", cookie, nil)
	previewCheckStatus(t, dl, http.StatusOK)
	previewCheckStatus(t, f.call("GET", "/public/api/resources/download", public, "", cookie, map[string]string{"If-None-Match": dl.Header().Get("ETag")}), http.StatusNotModified)
	previewCheckStatus(t, f.call("GET", "/public/api/resources/download", public, "", cookie, map[string]string{"Range": "bytes=50-60"}), http.StatusRequestedRangeNotSatisfiable)
	if f.downloadCount(t, "fixture-share") != 0 {
		t.Fatal("request without a download body increased count")
	}
	dl = f.call("GET", "/public/api/resources/download", public, "", cookie, map[string]string{"Range": "bytes=0-3"})
	previewCheckStatus(t, dl, http.StatusPartialContent)
	if dl.Body.String() != "fixt" || f.downloadCount(t, "fixture-share") != 1 {
		t.Fatalf("download body/count: %q, %d", dl.Body, f.downloadCount(t, "fixture-share"))
	}
	public.Set("hash", "blocked-download")
	previewCheckStatus(t, f.call("GET", "/public/api/resources/download", public, "", nil, nil), http.StatusForbidden)
	public.Set("hash", "blocked-view")
	previewCheckStatus(t, f.call("POST", "/public/api/resources/view-token", public, "", nil, nil), http.StatusForbidden)
	public.Set("hash", "disabled")
	previewCheckStatus(t, f.call("GET", "/public/api/share/info", public, "", nil, nil), http.StatusNotFound)

	public.Set("hash", "fixture-share")
	f.exec(t, `UPDATE shares SET version=version+1 WHERE hash='fixture-share'`)
	previewCheckStatus(t, f.call("GET", "/public/api/resources/view", public, "", cookie, nil), http.StatusUnauthorized)
	f.now = f.now.Add(time.Minute)
	previewCheckStatus(t, f.call("GET", "/public/api/share/info", public, "", nil, nil), http.StatusNotFound)
	public.Set("hash", "single-file")
	single := previewTestJSON[browseEntry](t, f.call("GET", "/public/api/resources", public, "", nil, nil))
	if single.Name != "note.txt" || single.Type == "directory" {
		t.Fatalf("file-root share listing changed the filename: %+v", single)
	}
	public.Set("path", "/secret.txt")
	previewCheckStatus(t, f.call("GET", "/public/api/resources", public, "", nil, nil), http.StatusNotFound)
}

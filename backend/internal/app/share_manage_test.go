package app

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"finder.local/backend/internal/policy"
)

func fixtureShareOwner(id string) shareAuthority {
	return func(context.Context, *sql.Tx) (policy.Principal, error) {
		return policy.Principal{UserID: id}, nil
	}
}

func allowFixtureSharing(f *uploadFixture, id string) {
	f.sql(`UPDATE users SET user_data='{"profile":{"account":{"permissions":{"share":true}}}}' WHERE id=?`, id)
}

func TestShareManagementLifecycle(t *testing.T) {
	f := newUploadFixture(t)
	ctx := t.Context()
	owner, other := fixtureShareOwner("21"), fixtureShareOwner("22")
	disk, rootPath, enabled, limit := "Demo", "/", true, int64(8)
	patch := sharePatch{Source: &disk, Path: &rootPath, AllowUpload: &enabled, UploadOnly: &enabled, MaxUploadSize: &limit}
	if _, err := f.app.createShare(ctx, owner, patch); !errors.Is(err, errForbidden) {
		t.Fatalf("share created without account permission: %v", err)
	}
	allowFixtureSharing(f, "21")
	allowFixtureSharing(f, "22")

	// Web uses a scope-relative path. Verify both its response and the cap
	// enforced by the public receiver.
	f.request("first", "POST", "/api/share", []byte(`{"source":"Demo","shareType":"upload"}`), http.StatusBadRequest)
	response := f.request("first", "POST", "/api/share",
		[]byte(`{"source":"Demo","path":"/","shareType":"upload","password":"fixture first!","maxUploadSize":8}`), http.StatusOK)
	created := previewTestJSON[struct{ Hash, ShareURL string }](t, response)
	if want := "http://finder.test/public/share/" + created.Hash + "/"; created.Hash == "" || created.ShareURL != want {
		t.Fatalf("unexpected create response: %+v", created)
	}
	route := fixturePublicUploadRoute(created.Hash, "/accepted.txt")
	f.request("", "GET", route, nil, http.StatusForbidden)
	f.request("", "POST", route, []byte("accepted"), http.StatusUnauthorized)
	accepted := f.request("", "POST", route, []byte("accepted"), http.StatusOK, "X-SHARE-PASSWORD", url.PathEscape("fixture first!"))
	f.assertFile("first/accepted.txt", []byte("accepted"))
	var passwordCookie string
	for _, cookie := range accepted.Result().Cookies() {
		if cookie.Name == previewShareCookieName {
			passwordCookie = cookie.String()
			break
		}
	}
	if passwordCookie == "" {
		t.Fatal("password handoff omitted the share session cookie")
	}
	limit = 4
	lifetime, password := 2*time.Hour, "fixture second!"
	patch = sharePatch{Password: &password, MaxUploadSize: &limit, ExpiresIn: &lifetime}
	if _, err := f.app.updateShare(ctx, other, created.Hash, patch); !errors.Is(err, errNotFound) {
		t.Fatalf("other owner changed share: %v", err)
	}
	if err := f.app.revokeShare(ctx, other, created.Hash); !errors.Is(err, errNotFound) {
		t.Fatalf("other owner revoked share: %v", err)
	}

	updated, err := f.app.updateShare(ctx, owner, created.Hash, patch)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Path != "/" || updated.Source != disk || updated.Hash != created.Hash || updated.Version != 2 ||
		!updated.AllowUpload || !updated.UploadOnly || updated.MaxUploadSize != limit || updated.Expires <= f.app.clock().Unix() {
		t.Fatalf("unexpected share update: %+v", updated)
	}
	restartPublicUploadFixture(t, f)
	route = fixturePublicUploadRoute(created.Hash, "/after-update.txt")
	f.request("", "POST", route, []byte("next"), http.StatusUnauthorized, "Cookie", passwordCookie)
	f.request("", "POST", route, []byte("next"), http.StatusUnauthorized, "X-SHARE-PASSWORD", url.PathEscape("fixture first!"))
	f.request("", "POST", route, []byte("extra"), http.StatusRequestEntityTooLarge, "X-SHARE-PASSWORD", url.PathEscape(password))
	f.request("", "POST", route, []byte("next"), http.StatusOK, "X-SHARE-PASSWORD", url.PathEscape(password))
	f.assertFile("first/after-update.txt", []byte("next"))

	if err := f.app.revokeShare(ctx, owner, created.Hash); err != nil {
		t.Fatal(err)
	}
	restartPublicUploadFixture(t, f)
	if err := f.app.revokeShare(ctx, owner, created.Hash); err != nil {
		t.Fatalf("repeat revoke: %v", err)
	}
	if _, err := f.app.updateShare(ctx, owner, created.Hash, patch); !errors.Is(err, errNotFound) {
		t.Fatalf("revoked share was reopened by update: %v", err)
	}
	f.request("", "GET", "/public/api/share/info?hash="+created.Hash, nil, http.StatusNotFound)
	f.request("", "POST", fixturePublicUploadRoute(created.Hash, "/revoked.txt"), []byte("novo"), http.StatusNotFound,
		"X-SHARE-PASSWORD", url.PathEscape(password))
}

func TestReadableUploadShareKeepsItsRoot(t *testing.T) {
	f := newUploadFixture(t)
	allowFixtureSharing(f, "21")
	disk, rootPath, enabled, uploadOnly := "Demo", "/", true, false
	record, err := f.app.createShare(t.Context(), fixtureShareOwner("21"), sharePatch{
		Source: &disk, Path: &rootPath, AllowUpload: &enabled, UploadOnly: &uploadOnly,
	})
	if err != nil {
		t.Fatal(err)
	}
	route := fixturePublicUploadRoute(record.Hash, "/")
	f.request("", "GET", route, nil, http.StatusOK)
	original := filepath.Join(f.files, "first")
	if err := os.Rename(original, filepath.Join(f.files, "retired")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(original, 0700); err != nil {
		t.Fatal(err)
	}
	f.request("", "GET", route, nil, http.StatusNotFound)
	f.request("", "POST", fixturePublicUploadRoute(record.Hash, "/new.txt"), []byte("content"), http.StatusConflict)
	if _, err := f.app.updateShare(t.Context(), fixtureShareOwner("21"), record.Hash, sharePatch{}); !errors.Is(err, errPublicUploadConflict) {
		t.Fatalf("unrelated update rebound changed root: %v", err)
	}
	disabled := false
	if _, err := f.app.updateShare(t.Context(), fixtureShareOwner("21"), record.Hash, sharePatch{AllowUpload: &disabled}); !errors.Is(err, errPublicUploadConflict) {
		t.Fatalf("disable upload rebound changed root: %v", err)
	}
}

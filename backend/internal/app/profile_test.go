package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"testing"
)

// Build 17 loopback responses from revision 5825c2d, canonicalized by the
// unmodified NativeAccess.fingerprint and Foundation's sorted-key serializer.
const (
	profileAdminBytes = `{"disablePreviewExt":"","disableViewingExt":"","permissions":{"admin":true,"api":true,"realtime":false,"share":true},"requirePasswordChange":false,"scopes":[{"name":"Demo","permissions":{"create":true,"delete":true,"download":true,"modify":true,"view":true},"scope":"\/"}],"username":"admin"}`
	profileAdminHash  = "8db5c00a82e91e26947c6c844dcaad3e185abc99c4e7b50dc5286a7151c9d2d2"

	profileMemberBytes = `{"disablePreviewExt":"","disableViewingExt":"","permissions":{"admin":false,"api":false,"realtime":false,"share":false},"requirePasswordChange":false,"scopes":[{"name":"Demo","permissions":{"configured":true,"create":false,"delete":false,"download":true,"modify":false,"view":true},"scope":"\/limited"}],"username":"member"}`
	profileMemberHash  = "1dd468d3680cbfe31aeb57be49fdacf15c7dd037639133bdef1326db1bc7169a"

	profileMemberDefaultsBytes = `{"disablePreviewExt":"","disableViewingExt":"","permissions":{"admin":false,"api":false,"realtime":false,"share":false},"requirePasswordChange":false,"scopes":[{"name":"Demo","permissions":{"create":false,"delete":false,"download":true,"modify":false,"view":true},"scope":"\/limited"}],"username":"member"}`
	profileMemberDefaultsHash  = "932977a522ea7fc5127fc51c9f6ec39519a9ac091814e00d877eb76b150d8224"

	profileImportedBytes = `{"disablePreviewExt":".pdf","disableViewingExt":".MOV, .AVI","permissions":{"admin":false,"api":false,"realtime":false,"share":true},"requirePasswordChange":true,"scopes":[{"name":"Demo","permissions":{"configured":true,"create":false,"delete":false,"download":true,"modify":false,"view":true},"scope":"\/limited"}],"username":"member"}`
	profileImportedHash  = "575d48b68cfb3246d90fce888250f2f7025ec96c93b0a3d0725079f7c96d0ff0"

	profileAdminOverrideBytes = `{"disablePreviewExt":"","disableViewingExt":"","permissions":{"admin":false,"api":false,"realtime":true,"share":true},"requirePasswordChange":false,"scopes":[{"name":"Demo","permissions":{"create":true,"delete":true,"download":true,"modify":true,"view":true},"scope":"\/"}],"username":"admin"}`
	profileAdminOverrideHash  = "71bbfee4bedd79e282397b3c07abfb69a546a656f2dc3bf2f78eb7458fe9c337"
)

func TestProfileBuild17Fingerprints(t *testing.T) {
	root := t.TempDir()
	files := filepath.Join(root, "files")
	writeSearchFiles(t, files, "limited/test.txt")
	f := openSearchFixture(t, Config{
		Database: filepath.Join(root, "finder.sqlite"),
		Sources:  []SourceConfig{{Name: "Demo", Files: files, Trash: filepath.Join(root, "trash")}},
	})
	ctx := t.Context()
	if _, err := f.app.db.Writer.ExecContext(ctx, `
INSERT INTO users(id,username,password_hash)
SELECT '2', 'member', password_hash FROM users WHERE id='1';
INSERT INTO path_acls (source,path,user_id,rights,is_scope) VALUES ('Demo','/limited','2',3,1);
`); err != nil {
		t.Fatal(err)
	}
	admin, _ := f.login(t, "admin", "native")
	member, _ := f.login(t, "member", "native")
	_, memberCookie := f.login(t, "member", "finder-web")
	assertProfileFingerprint(t, requestProfile(t, f, admin, nil), profileAdminBytes, profileAdminHash)
	assertProfileFingerprint(t, requestProfile(t, f, member, nil), profileMemberBytes, profileMemberHash)
	assertProfileFingerprint(t, requestProfile(t, f, "", memberCookie), profileMemberBytes, profileMemberHash)

	// Keep the stored legacy preferences and the normalized local password
	// change flag. Source privileges in the JSON are deliberately broader
	// than the live ACL, and an imported admin bit cannot elevate the user.
	if _, err := f.app.db.Writer.ExecContext(ctx, `
UPDATE users SET change_required=1, user_data=json_object(
  'profile', json_object(
    'account', json_object('permissions', json('{"api":false,"admin":true,"share":true,"realtime":false}')),
    'fileViewer', json('{"disableViewingExt":".MOV, .AVI"}'),
    'preview', json('{"disablePreviewExt":".pdf"}')),
  'settings', json('{"disableViewingExt":"old","disablePreviewExt":"old"}'),
  'backendScopes', json_array(json_object('path', ?, 'scope', '/limited',
    'permissions', json('{"configured":true,"view":true,"download":true,"create":true,"modify":true,"delete":true}'))),
  'totpSecret', 'synthetic-secret-should-never-be-returned'
) WHERE id='2'
`, files); err != nil {
		t.Fatal(err)
	}
	payload := requestProfile(t, f, member, nil)
	if bytes.Contains(payload, []byte("synthetic-secret")) || bytes.Contains(payload, []byte(files)) {
		t.Fatalf("profile exposed a private stored preference: %s", payload)
	}
	assertProfileFingerprint(t, payload, profileImportedBytes, profileImportedHash)

	if _, err := f.app.db.Writer.ExecContext(ctx, `
UPDATE users SET change_required=0, user_data=json_object(
  'profile', json('{}'),
  'settings', json('{"disableViewingExt":"old","disablePreviewExt":"old"}'),
  'backendScopes', json_array(json_object('path', ?, 'scope', '/limited',
    'permissions', json('{"configured":false}')))
) WHERE id='2'
`, files); err != nil {
		t.Fatal(err)
	}
	assertProfileFingerprint(t, requestProfile(t, f, member, nil), profileMemberDefaultsBytes, profileMemberDefaultsHash)

	if _, err := f.app.db.Writer.ExecContext(ctx, `
UPDATE users SET change_required=0, user_data=json_object(
  'profile', json_object(
    'account', json_object('permissions', json('{"api":true,"admin":true,"share":false,"realtime":true}'))),
  'settings', json('{"disableViewingExt":"old","disablePreviewExt":"old"}')
) WHERE id='2'
`); err != nil {
		t.Fatal(err)
	}
	var stored profile
	if err := json.Unmarshal(requestProfile(t, f, member, nil), &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Permissions != (profilePermissions{API: true, Realtime: true}) ||
		stored.RequirePasswordChange || stored.DisableViewingExt != "" || stored.DisablePreviewExt != "" {
		t.Fatalf("wrong account preference projection: %+v", stored)
	}

	if _, err := f.app.db.Writer.ExecContext(ctx, `
UPDATE users SET user_data=json('{"profile":{"account":{"permissions":{"api":false,"admin":false,"share":false,"realtime":true}}}}')
WHERE id='1'
`); err != nil {
		t.Fatal(err)
	}
	assertProfileFingerprint(t, requestProfile(t, f, admin, nil), profileAdminOverrideBytes, profileAdminOverrideHash)
}

func requestProfile(t *testing.T, f searchFixture, token string, cookie *http.Cookie) []byte {
	t.Helper()
	values := url.Values{"username": {"self"}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.server.URL+"/finder/api/users?"+values.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	res, err := f.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("self returned %d: %s, %v", res.StatusCode, body, err)
	}
	return body
}

func assertProfileFingerprint(t *testing.T, payload []byte, expectedBytes, expectedHash string) {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatal(err)
	}
	scopes, ok := decoded["scopes"].([]any)
	if !ok {
		t.Fatalf("wrong scopes shape: %s", payload)
	}
	slices.SortFunc(scopes, func(a, b any) int {
		aName := a.(map[string]any)["name"].(string)
		bName := b.(map[string]any)["name"].(string)
		if aName < bName {
			return -1
		}
		if aName > bName {
			return 1
		}
		return 0
	})
	access := map[string]any{"username": decoded["username"], "scopes": scopes}
	for _, field := range []string{"id", "permissions", "requirePasswordChange", "disableViewingExt", "disablePreviewExt"} {
		if value, ok := decoded[field]; ok {
			access[field] = value
		}
	}
	canonical, err := json.Marshal(access)
	if err != nil {
		t.Fatal(err)
	}
	// Foundation's sorted-key JSONSerialization escapes forward slashes.
	canonical = bytes.ReplaceAll(canonical, []byte("/"), []byte(`\/`))
	hash := fmt.Sprintf("%x", sha256.Sum256(canonical))
	if string(canonical) != expectedBytes || hash != expectedHash {
		t.Fatalf("fingerprint bytes/hash\n got %s\n     %s\nwant %s\n     %s", canonical, hash, expectedBytes, expectedHash)
	}
}

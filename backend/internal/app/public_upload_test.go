package app

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/upload"
)

func fixturePublicUploadRoute(hash, path string) string {
	return "/public/api/resources?" + url.Values{"hash": {hash}, "path": {path}}.Encode()
}

func restartPublicUploadFixture(t *testing.T, f *uploadFixture) {
	t.Helper()
	if err := f.app.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
}

func fixtureUploadShare(t *testing.T, f *uploadFixture, cap int64) shareRecord {
	t.Helper()
	allowFixtureSharing(f, "21")
	disk, rootPath, enabled := "Demo", "/", true
	record, err := f.app.createShare(t.Context(), fixtureShareOwner("21"), sharePatch{
		Source: &disk, Path: &rootPath, AllowUpload: &enabled, UploadOnly: &enabled, MaxUploadSize: &cap,
	})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func fixturePublicChunk(f *uploadFixture, hash, path, session string, offset, total int,
	body []byte, status int) publicUploadReceipt {
	f.t.Helper()
	response := f.request("", "POST", fixturePublicUploadRoute(hash, path), body, status,
		"X-File-Upload-Session", session, "X-File-Chunk-Offset", strconv.Itoa(offset), "X-File-Total-Size", strconv.Itoa(total))
	if status != http.StatusOK {
		return publicUploadReceipt{}
	}
	return previewTestJSON[publicUploadReceipt](f.t, response)
}

func assertPublicUploadAbsent(t *testing.T, f *uploadFixture, path string) {
	t.Helper()
	_, err := os.Lstat(filepath.Join(f.files, path))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected %s to be absent: %v", path, err)
	}
}

func TestPublicUploadRetryAndRevocationAcrossRestart(t *testing.T) {
	f := newUploadFixture(t)
	first := bytes.Repeat([]byte{'A'}, upload.ChunkSize)
	tail := []byte("last chunk")
	total := len(first) + len(tail)
	hash := fixtureUploadShare(t, f, int64(total)).Hash
	owner := fixtureShareOwner("21")
	route := fixturePublicUploadRoute(hash, "/whole.bin")
	whole := append(bytes.Clone(first), tail...)
	f.request("", "POST", route, whole, http.StatusOK)
	published := f.app.sources["Demo"]
	before, err := published.StatRead("first/whole.bin")
	if err != nil {
		t.Fatal(err)
	}
	f.request("", "POST", route, whole, http.StatusConflict)
	after, err := published.StatRead("first/whole.bin")
	if err != nil || !samePreviewShareRevision(before, after) {
		t.Fatalf("whole retry changed the published file: %v", err)
	}
	f.assertFile("first/whole.bin", whole)
	f.request("", "POST", fixturePublicUploadRoute(hash, "/second.bin"), whole, http.StatusOK)
	f.request("", "POST", fixturePublicUploadRoute(hash, "/too-large.bin"), append(whole, '!'), http.StatusRequestEntityTooLarge)
	assertPublicUploadAbsent(t, f, "first/too-large.bin")
	fixturePublicChunk(f, hash, "/too-large.bin", "oversize", 0, total+1, first, http.StatusRequestEntityTooLarge)

	const name, session = "/received.bin", "reconnect"
	chunk := func(offset int, body []byte, status int) publicUploadReceipt {
		return fixturePublicChunk(f, hash, name, session, offset, total, body, status)
	}
	prefix := publicUploadReceipt{Offset: int64(len(first)), Total: int64(total)}
	finished := publicUploadReceipt{Offset: int64(total), Total: int64(total), Complete: true}
	if got := chunk(0, first, http.StatusOK); got != prefix {
		t.Fatalf("first receipt = %+v", got)
	}
	assertPublicUploadAbsent(t, f, "first/received.bin")
	restartPublicUploadFixture(t, f)
	if got := chunk(0, first, http.StatusOK); got != prefix {
		t.Fatalf("prefix replay after restart = %+v", got)
	}
	mismatch := bytes.Clone(first)
	mismatch[0] = 'B'
	chunk(0, mismatch, http.StatusConflict)
	if got := chunk(len(first), tail, http.StatusOK); got != finished {
		t.Fatalf("final receipt = %+v", got)
	}
	f.assertFile("first/received.bin", whole)
	restartPublicUploadFixture(t, f)
	if got := chunk(len(first), tail, http.StatusOK); got != finished {
		t.Fatalf("final replay after restart = %+v", got)
	}
	if got := chunk(0, first, http.StatusOK); got != prefix {
		t.Fatalf("completed upload changed original prefix acknowledgement: %+v", got)
	}

	// Updating the link invalidates both pending ranges and completed receipts.
	fixturePublicChunk(f, hash, "/pending.bin", "pending", 0, total, first, http.StatusOK)
	limit := int64(total + 1)
	if _, err := f.app.updateShare(t.Context(), owner, hash, sharePatch{MaxUploadSize: &limit}); err != nil {
		t.Fatal(err)
	}
	restartPublicUploadFixture(t, f)
	chunk(len(first), tail, http.StatusConflict)
	fixturePublicChunk(f, hash, "/pending.bin", "pending", len(first), total, tail, http.StatusConflict)
	fixturePublicChunk(f, hash, "/pending.bin", "replacement-session", 0, total, first, http.StatusOK)
	fixturePublicChunk(f, hash, "/last.bin", "last-session", 0, len(tail), tail, http.StatusOK)
	if err := f.app.revokeShare(t.Context(), owner, hash); err != nil {
		t.Fatal(err)
	}
	restartPublicUploadFixture(t, f)
	fixturePublicChunk(f, hash, "/pending.bin", "replacement-session", len(first), total, tail, http.StatusNotFound)
	fixturePublicChunk(f, hash, "/last.bin", "last-session", 0, len(tail), tail, http.StatusNotFound)
	f.request("", "POST", route, whole, http.StatusNotFound)
	assertPublicUploadAbsent(t, f, "first/pending.bin")
	f.assertFile("first/last.bin", tail)
}

func TestPublicUploadDestinationAndOwnerGeneration(t *testing.T) {
	f := newUploadFixture(t)
	hash := fixtureUploadShare(t, f, 8).Hash
	send := func(path, session, body string, offset, status int) {
		fixturePublicChunk(f, hash, path, session, offset, 4, []byte(body), status)
	}
	send("/complete.txt", "complete", "done", 0, http.StatusOK)
	file := filepath.Join(f.files, "first", "complete.txt")
	if err := os.Rename(file, file+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("new!"), 0600); err != nil {
		t.Fatal(err)
	}
	send("/complete.txt", "complete", "done", 0, http.StatusConflict)
	f.assertFile("first/complete.txt", []byte("new!"))

	nested := filepath.Join(f.files, "first", "nested")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	send("/nested/pending.txt", "pending", "ab", 0, http.StatusOK)
	if err := os.Rename(nested, nested+".retired"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	send("/nested/pending.txt", "pending", "ab", 0, http.StatusConflict)
	send("/nested/pending.txt", "pending", "cd", 2, http.StatusConflict)
	assertPublicUploadAbsent(t, f, "first/nested/pending.txt")
	assertPublicUploadAbsent(t, f, "first/nested.retired/pending.txt")

	send("/collision.txt", "collision", "ab", 0, http.StatusOK)
	if err := os.WriteFile(filepath.Join(f.files, "first", "collision.txt"), []byte("kept"), 0600); err != nil {
		t.Fatal(err)
	}
	send("/collision.txt", "collision", "ab", 0, http.StatusConflict)
	send("/collision.txt", "collision", "cd", 2, http.StatusConflict)
	f.assertFile("first/collision.txt", []byte("kept"))

	send("/owner.txt", "owner", "ab", 0, http.StatusOK)
	f.sql("UPDATE path_acls SET rights=? WHERE user_id='21'", policy.View)
	send("/owner.txt", "owner", "cd", 2, http.StatusForbidden)
	f.sql("UPDATE path_acls SET rights=? WHERE user_id='21'", policy.All)
	f.sql("UPDATE users SET auth_version=auth_version+1 WHERE id='21'")
	send("/owner.txt", "owner", "cd", 2, http.StatusConflict)
	assertPublicUploadAbsent(t, f, "first/owner.txt")
	send("/owner.txt", "new-session", "okay", 0, http.StatusOK)
	f.assertFile("first/owner.txt", []byte("okay"))
}

func TestPublicUploadRecoversPublishedIntent(t *testing.T) {
	f := newUploadFixture(t)
	hash := fixtureUploadShare(t, f, 6).Hash
	const name, session = "/recover.txt", "recover"
	fixturePublicChunk(f, hash, name, session, 0, 6, []byte("ab"), http.StatusOK)
	// Lose the transaction after writing a middle chunk to the private file.
	f.sql(`CREATE TRIGGER fixture_fail_public_append BEFORE UPDATE OF received ON finder_public_uploads
		WHEN NEW.received=4 BEGIN SELECT raise(ABORT,'fixture partial write failure'); END`)
	fixturePublicChunk(f, hash, name, session, 2, 6, []byte("cd"), http.StatusInternalServerError)
	assertPublicUploadAbsent(t, f, "first/recover.txt")
	f.sql("DROP TRIGGER fixture_fail_public_append")
	fixturePublicChunk(f, hash, name, session, 2, 6, []byte("CD"), http.StatusOK)

	// Interrupt the receipt transaction after the staged file was published.
	f.sql(`CREATE TRIGGER fixture_fail_public_commit BEFORE UPDATE OF final_revision ON finder_public_uploads
		WHEN NEW.state='complete' BEGIN SELECT raise(ABORT,'fixture receipt write failure'); END`)
	fixturePublicChunk(f, hash, name, session, 4, 6, []byte("ef"), http.StatusInternalServerError)
	f.assertFile("first/recover.txt", []byte("abCDef"))
	var state string
	var received, parts int
	readState := func() {
		t.Helper()
		err := f.app.db.Reader.QueryRowContext(t.Context(), `SELECT state,received,
			(SELECT count(*) FROM json_each(receipts)) FROM finder_public_uploads
			WHERE share_hash=? AND session_digest=?`, hash, digest([]byte(session))).Scan(&state, &received, &parts)
		if err != nil {
			t.Fatal(err)
		}
	}
	readState()
	if state != "publishing" || received != 6 || parts != 3 {
		t.Fatalf("state after interruption = %s, %d bytes, %d ranges", state, received, parts)
	}
	before, err := f.app.sources["Demo"].StatRead("first/recover.txt")
	if err != nil {
		t.Fatal(err)
	}
	f.sql("DROP TRIGGER fixture_fail_public_commit")
	restartPublicUploadFixture(t, f)
	got := fixturePublicChunk(f, hash, name, session, 4, 6, []byte("ef"), http.StatusOK)
	if want := (publicUploadReceipt{Offset: 6, Total: 6, Complete: true}); got != want {
		t.Fatalf("recovered receipt = %+v", got)
	}
	readState()
	if state != "complete" || received != 6 || parts != 3 {
		t.Fatalf("recovered state = %s, %d bytes, %d ranges", state, received, parts)
	}
	after, err := f.app.sources["Demo"].StatRead("first/recover.txt")
	if err != nil || !samePreviewShareRevision(before, after) {
		t.Fatalf("receipt recovery changed the published file: %v", err)
	}
}

func TestPublicWholeUploadRechecksBeforePublishing(t *testing.T) {
	f := newUploadFixture(t)
	hash := fixtureUploadShare(t, f, 5).Hash
	route := fixturePublicUploadRoute(hash, "/interrupted.txt")
	request := func(route string, length int, body io.Reader, want int) {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), "POST", "http://finder.test"+route, body)
		r.ContentLength = int64(length)
		w := httptest.NewRecorder()
		f.app.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("whole upload got %d, want %d: %s", w.Code, want, w.Body)
		}
	}
	request(route, 5, strings.NewReader("ab"), http.StatusBadRequest)
	assertPublicUploadAbsent(t, f, "first/interrupted.txt")
	request(route, -1, strings.NewReader("abcdef"), http.StatusRequestEntityTooLarge)
	assertPublicUploadAbsent(t, f, "first/interrupted.txt")
	request(route, -1, strings.NewReader("abcde"), http.StatusOK)
	f.assertFile("first/interrupted.txt", []byte("abcde"))

	body := &publicUploadCallbackReader{read: func(p []byte) (int, error) {
		if err := f.app.revokeShare(t.Context(), fixtureShareOwner("21"), hash); err != nil {
			t.Fatal(err)
		}
		return copy(p, "abcde"), io.EOF
	}}
	request(fixturePublicUploadRoute(hash, "/revoked-mid-body.txt"), 5, body, http.StatusNotFound)
	assertPublicUploadAbsent(t, f, "first/revoked-mid-body.txt")
	stage, err := f.app.sources["Demo"].OpenWriteDir(source.StageArea, ".")
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()
	names, err := stage.ReadNames()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if strings.HasPrefix(name, "public-upload-") {
			t.Errorf("whole upload left a temporary file: %s", name)
		}
	}
}

type publicUploadCallbackReader struct {
	read func([]byte) (int, error)
}

func (r *publicUploadCallbackReader) Read(p []byte) (int, error) { return r.read(p) }

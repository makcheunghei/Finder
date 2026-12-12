package identityproof

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

const (
	testOrigin = "https://finder.example.invalid:8443"
	testBobID  = "18446744073709551615"
)

type fixture struct {
	db      *sql.DB
	service *Service
	handler *http.ServeMux
	now     time.Time
}

func newFixture(t *testing.T, totpKey, legacyKey []byte) *fixture {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "proof.sqlite")+"?_txlock=immediate&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	migration, err := os.ReadFile("../store/migrations/002_identityproof.sql")
	if err != nil {
		t.Fatal(err)
	}
	exec(t, db, `CREATE TABLE users (
		id TEXT PRIMARY KEY NOT NULL, username TEXT UNIQUE NOT NULL, user_data TEXT NOT NULL DEFAULT '{}'
	);
	INSERT INTO users (id, username, user_data) VALUES
		('1', 'alice', '{"canary":{"keep":true}}'), (?, 'bob', '{}');`, testBobID)
	exec(t, db, string(migration))
	f := &fixture{db: db, handler: http.NewServeMux(), now: time.Unix(1760000000, 0)}
	passwordAt := f.now
	f.service, err = New(db, Config{
		Origin: func(r *http.Request) (string, error) { return "https://" + r.Host, nil },
		CurrentUser: func(r *http.Request) (Session, error) {
			id := r.Header.Get("X-Test-Session")
			session := Session{ID: id, UserID: "1", IssuedAt: passwordAt}
			switch id {
			case "alice-native-password":
				session.Audiences = []string{AudienceNative, AudiencePassword}
			case "alice-native", "alice-native-next":
				session.Audiences = []string{AudienceNative}
			case "bob-native":
				session.UserID = testBobID
				session.Audiences = []string{AudienceNative}
			case "alice-web-password", "alice-web-password-next":
				session.Audiences = []string{AudienceWeb, AudiencePassword}
			case "alice-web":
				session.Audiences = []string{AudienceWeb}
			case "bob-web":
				session.UserID = testBobID
				session.Audiences = []string{AudienceWeb}
			case "bob-web-password":
				session.UserID = testBobID
				session.Audiences = []string{AudienceWeb, AudiencePassword}
			case "alice-native-future":
				session.Audiences = []string{AudienceNative, AudiencePassword}
				session.IssuedAt = passwordAt.Add(time.Minute)
			default:
				return Session{}, ErrUnauthorized
			}
			return session, nil
		},
		IssueSession: func(w http.ResponseWriter, _ *http.Request, issue SessionIssue) error {
			w.Header().Set("X-Test-Issued", issue.UserID)
			w.Header().Set("X-Test-Rotated", issue.RotateSessionID)
			if issue.Audience == AudienceWeb {
				http.SetCookie(w, &http.Cookie{Name: "fixture", Value: "test-only", HttpOnly: true})
				w.WriteHeader(http.StatusNoContent)
			} else {
				w.Header().Set("Content-Type", "text/plain")
				fmt.Fprint(w, "synthetic.jwt")
			}
			return nil
		},
		CheckPassword: func(_ *http.Request, username, password string) (string, error) {
			if username == "alice" && password == "test+% password" {
				return "1", nil
			}
			if username == "bob" && password == "test+% password" {
				return testBobID, nil
			}
			return "", ErrUnauthorized
		},
		TOTPKey:       totpKey,
		LegacyTOTPKey: legacyKey,
		Now:           func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	f.service.Mount(f.handler)
	return f
}

func exec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) request(method, base, path, session string, body any, headers map[string]string) *httptest.ResponseRecorder {
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			panic(err)
		}
	}
	r := httptest.NewRequest(method, base+"/api/auth/"+path, bytes.NewReader(payload))
	r.Header.Set("X-Test-Session", session)
	for k, value := range headers {
		r.Header.Set(k, value)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

func (f *fixture) post(path, session string, body any) *httptest.ResponseRecorder {
	return f.request(http.MethodPost, testOrigin, path, session, body, nil)
}

func expectStatus(t *testing.T, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status = %d, want %d, body: %s", w.Code, status, w.Body)
	}
}

func responseJSON[T any](t *testing.T, w *httptest.ResponseRecorder, status int) T {
	t.Helper()
	expectStatus(t, w, status)
	var response T
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	return response
}

type nativeOptions struct {
	SessionID string `json:"sessionID"`
	Challenge string `json:"challenge"`
}

func signNative(t *testing.T, key *ecdsa.PrivateKey, options nativeOptions) nativeProofRequest {
	t.Helper()
	challenge, err := rawURL.DecodeString(options.Challenge)
	if err != nil || len(challenge) != 32 {
		t.Fatalf("invalid challenge: %v", err)
	}
	digest := sha256.Sum256(challenge)
	return nativeProofRequest{SessionID: options.SessionID, Signature: rawURL.EncodeToString(signDigest(t, key, digest[:]))}
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func signDigest(t *testing.T, key *ecdsa.PrivateKey, digest []byte) []byte {
	t.Helper()
	signature, err := ecdsa.SignASN1(rand.Reader, key, digest)
	if err != nil {
		t.Fatal(err)
	}
	return signature
}

func TestNativeProofAndSessionBinding(t *testing.T) {
	f := newFixture(t, nil, nil)
	key := newKey(t)
	pub, err := key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	beginRegistration := map[string]string{"publicKey": rawURL.EncodeToString(pub)}
	expectStatus(t, f.post("native/begin-register", "alice-web-password", beginRegistration), http.StatusForbidden)
	expectStatus(t, f.post("native/begin-register", "alice-native", beginRegistration), http.StatusForbidden)
	expectStatus(t, f.post("native/begin-register", "alice-native-future", beginRegistration), http.StatusForbidden)
	expectStatus(t, f.post("native/begin-register", "alice-native-password", map[string]string{"publicKey": "AQID"}), http.StatusBadRequest)
	options := responseJSON[nativeOptions](t, f.post("native/begin-register", "alice-native-password", beginRegistration), http.StatusOK)
	proof := signNative(t, key, options)
	expectStatus(t, f.request("POST", "https://other.example.invalid", "native/finish-register", "alice-native-password", proof, nil), http.StatusUnauthorized)
	expectStatus(t, f.post("native/finish-register", "alice-native", proof), http.StatusForbidden)
	credential := responseJSON[map[string]string](t, f.post("native/finish-register", "alice-native-password", proof), http.StatusOK)
	id := credential["credentialID"]
	digest := sha256.Sum256(pub)
	if id != rawURL.EncodeToString(digest[:]) {
		t.Fatal("native credential ID differs from public key digest")
	}
	expectStatus(t, f.post("native/finish-register", "alice-native-password", proof), http.StatusUnauthorized)

	beginLogin := map[string]string{"username": "alice", "credentialID": id}
	expectStatus(t, f.post("native/begin-login?reauth=current", "bob-native", beginLogin), http.StatusForbidden)
	expectStatus(t, f.post("native/begin-login?reauth=current", "alice-web", beginLogin), http.StatusForbidden)
	expectStatus(t, f.post("native/begin-login?reauth=current&reauth=current", "alice-native", beginLogin), http.StatusBadRequest)
	options = responseJSON[nativeOptions](t, f.post("native/begin-login?reauth=current", "alice-native", beginLogin), http.StatusOK)
	proof = signNative(t, key, options)
	expectStatus(t, f.post("native/finish-login", "alice-native", proof), http.StatusUnauthorized)
	expectStatus(t, f.post("native/finish-login?reauth=current", "alice-native-next", proof), http.StatusUnauthorized)
	expectStatus(t, f.post("native/finish-login?reauth=current", "bob-native", proof), http.StatusUnauthorized)
	renewal := f.post("native/finish-login?reauth=current", "alice-native", proof)
	expectStatus(t, renewal, http.StatusOK)
	if renewal.Header().Get("X-Test-Issued") != "1" || renewal.Header().Get("X-Test-Rotated") != "alice-native" ||
		renewal.Body.String() != "synthetic.jwt" || renewal.Header().Get("Set-Cookie") != "" {
		t.Fatalf("unexpected native renewal: %v %q", renewal.Header(), renewal.Body)
	}

	options = responseJSON[nativeOptions](t, f.post("native/begin-login", "", beginLogin), http.StatusOK)
	proof = signNative(t, key, options)
	expiredRegistration := responseJSON[nativeOptions](t, f.post("native/begin-register", "alice-native-password", beginRegistration), http.StatusOK)
	f.now = f.now.Add(5 * time.Minute)
	expectStatus(t, f.post("native/finish-login", "", proof), http.StatusUnauthorized)
	expectStatus(t, f.post("native/finish-register", "alice-native-password", signNative(t, key, expiredRegistration)), http.StatusForbidden)
	expectStatus(t, f.post("native/begin-register", "alice-native-password", beginRegistration), http.StatusForbidden)

	options = responseJSON[nativeOptions](t, f.post("native/begin-login", "", beginLogin), http.StatusOK)
	proof = signNative(t, key, options)
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { responses <- f.post("native/finish-login", "", proof) }()
	}
	statuses := map[int]int{}
	for range 2 {
		statuses[(<-responses).Code]++
	}
	if statuses[http.StatusOK] != 1 || statuses[http.StatusUnauthorized] != 1 {
		t.Fatalf("concurrent redemption returned %v", statuses)
	}

	options = responseJSON[nativeOptions](t, f.post("native/begin-login", "", beginLogin), http.StatusOK)
	expectStatus(t, f.post("native/finish-login", "", signNative(t, newKey(t), options)), http.StatusUnauthorized)
	expectStatus(t, f.post("native/finish-login", "", signNative(t, key, options)), http.StatusUnauthorized)
	options = responseJSON[nativeOptions](t, f.post("native/begin-login", "", beginLogin), http.StatusOK)
	expectStatus(t, f.request("DELETE", testOrigin, "native/credentials/"+id, "bob-native", nil, nil), http.StatusNotFound)
	expectStatus(t, f.request("DELETE", testOrigin, "native/credentials/"+id, "alice-native", nil, nil), http.StatusNoContent)
	expectStatus(t, f.post("native/finish-login", "", signNative(t, key, options)), http.StatusUnauthorized)
	exists, err := f.service.HasPlatform(context.Background(), "1", nativeScope)
	if exists || err != nil {
		t.Fatalf("native key counted as WebAuthn credential: %v %v", exists, err)
	}
}

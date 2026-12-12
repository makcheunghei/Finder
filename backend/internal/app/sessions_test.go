package app

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const sessionFixturePassword = "P1+test !"
const highUserID = "18446744073709551615"

type httpClock struct {
	nanos atomic.Int64
}

func (c *httpClock) set(now time.Time) { c.nanos.Store(now.UnixNano()) }
func (c *httpClock) now() time.Time    { return time.Unix(0, c.nanos.Load()) }

type sessionFixture struct {
	app    *App
	server *httptest.Server
	clock  *httpClock
	cfg    Config
	deps   Dependencies
}

func newSessionFixture(t *testing.T, base string) sessionFixture {
	t.Helper()
	clock := new(httpClock)
	clock.set(time.Unix(1800000000, 0))
	cfg := Config{
		BaseURL: base, Database: filepath.Join(t.TempDir(), "finder.sqlite"),
		BootstrapAdmin: BootstrapAdmin{Username: "admin", PasswordEnv: "FIXTURE_PASSWORD"},
	}
	deps := Dependencies{Now: clock.now, LookupEnv: func(name string) (string, bool) {
		return sessionFixturePassword, name == "FIXTURE_PASSWORD"
	}}
	a, err := Open(t.Context(), cfg, deps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	server := httptest.NewServer(a)
	t.Cleanup(server.Close)
	return sessionFixture{a, server, clock, cfg, deps}
}

type httpReply struct {
	header  http.Header
	data    []byte
	cookies []*http.Cookie
}

func (f sessionFixture) request(t *testing.T, method, route, token string, input any, headers map[string]string, cookies []*http.Cookie, status int) httpReply {
	t.Helper()
	var body io.Reader
	if input != nil {
		b, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, f.server.URL+f.cfg.BaseURL+"api/"+route, body)
	if err != nil {
		t.Fatal(err)
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	res, err := f.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != status {
		t.Fatalf("%s %s: status %d, want %d, body %s", method, route, res.StatusCode, status, data)
	}
	return httpReply{res.Header, data, res.Cookies()}
}

func (f sessionFixture) login(t *testing.T, name, mode string, status int) httpReply {
	t.Helper()
	return f.request(t, http.MethodPost, "auth/login?username="+url.QueryEscape(name)+"&session="+mode,
		"", nil, map[string]string{"X-Password": url.PathEscape(sessionFixturePassword)}, nil, status)
}

func (f sessionFixture) addHighUser(t *testing.T) {
	t.Helper()
	if _, err := f.app.db.Writer.ExecContext(t.Context(), `
INSERT INTO users(id,username,password_hash)
SELECT ?, 'high-user', password_hash FROM users WHERE id='1'`, highUserID); err != nil {
		t.Fatal(err)
	}
}

func readFixtureJSON[T any](t *testing.T, b []byte) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(b, &value); err != nil {
		t.Fatalf("invalid response JSON %q: %v", b, err)
	}
	return value
}

func jwtPayload(t *testing.T, token string) claims {
	t.Helper()
	fields := strings.Split(token, ".")
	if len(fields) != 3 {
		t.Fatal("expected bare JWT")
	}
	data, err := base64.RawURLEncoding.DecodeString(fields[1])
	if err != nil {
		t.Fatal(err)
	}
	return readFixtureJSON[claims](t, data)
}

type nativeChallenge struct {
	SessionID string `json:"sessionID"`
	Challenge string `json:"challenge"`
}

func challengeResponse(t *testing.T, challenge nativeChallenge, key *ecdsa.PrivateKey) map[string]string {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(challenge.Challenge)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(raw)
	sig, err := ecdsa.SignASN1(rand.Reader, key, hash[:])
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{"sessionID": challenge.SessionID, "signature": base64.RawURLEncoding.EncodeToString(sig)}
}

func TestHTTPFixedExpiryRenewalAndRevocation(t *testing.T) {
	f := newSessionFixture(t, "/finder/")
	f.addHighUser(t)
	first := f.login(t, "high-user", "native", 200)
	old := string(first.data)
	other := string(f.login(t, "high-user", "native", 200).data)
	c := jwtPayload(t, old)
	if c.Subject != highUserID || c.Issuer != "FileBrowser Quantum" || c.Expires-c.Issued != 1209600 ||
		strings.Join(c.Audience, ",") != "finder-native,finder-password" || len(first.cookies) != 0 {
		t.Fatalf("native login contract: %+v", c)
	}
	if generic := f.login(t, "high-user", "", 200); len(generic.cookies) != 1 ||
		jwtPayload(t, string(generic.data)).Expires-jwtPayload(t, string(generic.data)).Issued != 7200 ||
		len(jwtPayload(t, string(generic.data)).Audience) != 0 {
		t.Fatal("generic login contract changed")
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	b := f.request(t, "POST", "auth/native/begin-register", old,
		map[string]string{"publicKey": base64.RawURLEncoding.EncodeToString(pub)}, nil, nil, 200)
	challenge := readFixtureJSON[nativeChallenge](t, b.data)
	reg := f.request(t, "POST", "auth/native/finish-register", old, challengeResponse(t, challenge, key), nil, nil, 200)
	credential := readFixtureJSON[struct{ CredentialID string }](t, reg.data)
	begin := "auth/native/begin-login?reauth=current"
	finish := "auth/native/finish-login?reauth=current"
	login := map[string]string{"username": "high-user", "credentialID": credential.CredentialID}
	self := "users?username=self"

	expiry := time.Unix(c.Expires, 0)
	f.clock.set(expiry.Add(-time.Nanosecond))
	result := f.request(t, "GET", self, old, nil, nil, nil, 200)
	if len(result.cookies) != 0 || readFixtureJSON[profile](t, result.data).Username != "high-user" {
		t.Fatal("self should remain valid until the fixed deadline")
	}

	// Renew a live second session. An authenticated session stops working
	// immediately when it is replaced, even though its exp is in the future.
	b = f.request(t, "POST", begin, other, login, nil, nil, 200)
	challenge = readFixtureJSON[nativeChallenge](t, b.data)
	rotated := string(f.request(t, "POST", finish, other, challengeResponse(t, challenge, key), nil, nil, 200).data)
	f.request(t, "GET", self, other, nil, nil, nil, 401)
	f.request(t, "GET", self, rotated, nil, nil, nil, 200)

	f.clock.set(expiry)
	f.request(t, "GET", self, old, nil, nil, nil, 401)
	f.request(t, "POST", "auth/native/begin-register", old,
		map[string]string{"publicKey": base64.RawURLEncoding.EncodeToString(pub)}, nil, nil, 401)
	b = f.request(t, "POST", begin, old, login, nil, nil, 200)
	rejectedAtBoundary := readFixtureJSON[nativeChallenge](t, b.data)

	f.clock.set(expiry.Add(2*time.Minute - time.Nanosecond))
	f.request(t, "POST", begin, old, login, nil, nil, 200)
	// Finish using the older challenge at the start of the same grace window.
	f.clock.set(expiry.Add(2 * time.Minute))
	f.request(t, "POST", finish, old, challengeResponse(t, rejectedAtBoundary, key), nil, nil, 401)
	f.request(t, "POST", begin, old, login, nil, nil, 401)

	// Use a fresh session to exercise a successful finish at that session's
	// final instant without rewinding the clock.
	f.clock.set(expiry.Add(2*time.Minute + time.Second))
	late := string(f.login(t, "high-user", "native", 200).data)
	lateExpiry := time.Unix(jwtPayload(t, late).Expires, 0)
	f.clock.set(lateExpiry.Add(2*time.Minute - time.Nanosecond))
	b = f.request(t, "POST", begin, late, login, nil, nil, 200)
	challenge = readFixtureJSON[nativeChallenge](t, b.data)
	newToken := string(f.request(t, "POST", finish, late, challengeResponse(t, challenge, key), nil, nil, 200).data)
	newClaims := jwtPayload(t, newToken)
	if newClaims.Subject != highUserID || strings.Join(newClaims.Audience, ",") != "finder-native" ||
		newClaims.Expires-newClaims.Issued != 1209600 {
		t.Fatalf("renewed JWT: %+v", newClaims)
	}
	f.request(t, "GET", self, newToken, nil, nil, nil, 200)
	f.request(t, "POST", "auth/logout", newToken, nil, nil, nil, 200)
	f.request(t, "GET", self, newToken, nil, nil, nil, 401)
	f.request(t, "POST", begin, newToken, login, nil, nil, 401)
}

func TestHTTPWebHighBitCookieAndAccountSwitch(t *testing.T) {
	f := newSessionFixture(t, "/finder/")
	f.addHighUser(t)
	admin := f.login(t, "admin", "finder-web", 204)
	bob := f.login(t, "high-user", "finder-web", 204)
	find := func(response httpReply, name string) *http.Cookie {
		t.Helper()
		for _, c := range response.cookies {
			if c.Name == name {
				if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Domain != "" || c.MaxAge != 1209600 {
					t.Fatalf("wrong cookie flags: %v", c)
				}
				return c
			}
		}
		t.Fatalf("missing cookie %q", name)
		return nil
	}
	bobRemembered := find(bob, "finder_account_ffffffffffffffff")
	adminRemembered := find(admin, "finder_account_1")
	adminMain := find(admin, mainCookie)
	if bobRemembered.Path != "/finder/api/auth/accounts" || adminMain.Path != "/" ||
		jwtPayload(t, bobRemembered.Value).Subject != highUserID {
		t.Fatal("subpath or high-bit identity was lost")
	}
	cookies := []*http.Cookie{adminMain, adminRemembered, bobRemembered}
	list := f.request(t, "GET", "auth/accounts", "", nil, nil, cookies, 200)
	if n := len(readFixtureJSON[struct{ Accounts []accountListItem }](t, list.data).Accounts); n != 2 {
		t.Fatalf("listed %d accounts", n)
	}
	input := map[string]string{"username": "high-user"}
	f.request(t, "POST", "auth/accounts/switch", "", input,
		map[string]string{"Origin": "https://unrelated.example"}, cookies, 403)
	changed := f.request(t, "POST", "auth/accounts/switch", "", input,
		map[string]string{"Origin": f.server.URL}, cookies, 204)
	bobMain := find(changed, mainCookie)
	self := f.request(t, "GET", "users?username=self", "", nil, nil, []*http.Cookie{bobMain}, 200)
	if readFixtureJSON[profile](t, self.data).Username != "high-user" {
		t.Fatal("switch selected the wrong account")
	}
	out := f.request(t, "POST", "auth/logout", "", nil, nil, []*http.Cookie{bobMain}, 200)
	for _, c := range out.cookies {
		if c.Value != "" || c.MaxAge >= 0 || c.Name != mainCookie && c.Name != bobRemembered.Name {
			t.Fatalf("unexpected logout cookie: %v", c)
		}
	}
	f.request(t, "POST", "auth/accounts/switch", "", input,
		map[string]string{"Origin": f.server.URL}, cookies, 401)
	f.request(t, "GET", "users?username=self", "", nil, nil, []*http.Cookie{adminMain}, 200)
}

func TestHTTPSimultaneousAppIsolation(t *testing.T) {
	left := newSessionFixture(t, "/finder/")
	right := newSessionFixture(t, "/")
	leftToken := string(left.login(t, "admin", "native", 200).data)
	rightToken := string(right.login(t, "admin", "native", 200).data)
	route := "users?username=self"
	left.request(t, "GET", route, rightToken, nil, nil, nil, 401)
	right.request(t, "GET", route, leftToken, nil, nil, nil, 401)
	left.request(t, "PATCH", "users", leftToken, map[string]any{
		"which": []string{"showHidden"}, "data": map[string]bool{"showHidden": true},
	}, nil, nil, 204)
	a := left.request(t, "GET", route, leftToken, nil, nil, nil, 200)
	b := right.request(t, "GET", route, rightToken, nil, nil, nil, 200)
	if !readFixtureJSON[profile](t, a.data).ShowHidden || readFixtureJSON[profile](t, b.data).ShowHidden {
		t.Fatal("App instances shared user preferences")
	}
	left.clock.set(time.Unix(jwtPayload(t, leftToken).Expires, 0))
	left.request(t, "GET", route, leftToken, nil, nil, nil, 401)
	right.request(t, "GET", route, rightToken, nil, nil, nil, 200)
}

func setFixtureKey(t *testing.T, ctx context.Context, db *sql.DB, encoded string, key []byte) {
	t.Helper()
	if _, err := db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key='auth.signingKey'", encoded); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key='auth.signingKeyDigest'", digest(key)); err != nil {
		t.Fatal(err)
	}
}

func TestSigningKeyRejectsCorruptionAndKeepsLegacyDecode(t *testing.T) {
	for _, fixture := range []struct {
		name, encoded string
		want          string
	}{
		{"short raw string", `"legacy-short!"`, "legacy-short!"},
		{"noncanonical padding bits", `"Zh=="`, "f"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			f := newSessionFixture(t, "/")
			if len(f.app.key) != 32 {
				t.Fatal("fresh signing key is not 32 bytes")
			}
			setFixtureKey(t, t.Context(), f.app.db.Writer, fixture.encoded, []byte(fixture.want))
			reopened, err := Open(t.Context(), f.cfg, f.deps)
			if err != nil {
				t.Fatal(err)
			}
			if string(reopened.key) != fixture.want {
				t.Fatal("legacy decode differed from the fixture")
			}
			_ = reopened.Close()
			for _, corrupt := range []string{`"Zm9v"`, `""`, `["f"]`} {
				if _, err := f.app.db.Writer.ExecContext(t.Context(), "UPDATE settings SET value=? WHERE key='auth.signingKey'", corrupt); err != nil {
					t.Fatal(err)
				}
				opened, err := Open(t.Context(), f.cfg, f.deps)
				if err == nil {
					_ = opened.Close()
					t.Fatal("startup accepted a corrupt signing key")
				}
				var persisted string
				if err := f.app.db.Reader.QueryRowContext(t.Context(), "SELECT value FROM settings WHERE key='auth.signingKey'").Scan(&persisted); err != nil || persisted != corrupt {
					t.Fatalf("startup mutated corrupt signing key: %q, %v", persisted, err)
				}
			}
		})
	}
}

func TestHTTPLegacyJWTOwnerComesFromMarkedDigest(t *testing.T) {
	// Independent fixed HS256 Build 17-shaped fixtures. Key literal is
	// synthetic. The header fields are ordered differently from the new signer.
	const native = "eyJ0eXAiOiJKV1QiLCJhbGciOiJIUzI1NiJ9.eyJpc3MiOiJGaWxlQnJvd3NlciBRdWFudHVtIiwiYXVkIjpbImZpbmRlci1uYXRpdmUiLCJmaW5kZXItcGFzc3dvcmQiXSwiZXhwIjoxODAxMjA5NjAwLCJpYXQiOjE4MDAwMDAwMDAsImp0aSI6InN5bnRoZXRpYy1wMC1idWlsZDE3LWZpbmRlci1uYXRpdmUifQ.vpp-4uwmbTDGrwE-n6U6MyOzF_V_yCw4q0PTvaTZfmM"
	const nativeDigest = "f514c7c683869772e593b7e090e0912c563790195277fc396132bcd9f723d849"
	const web = "eyJ0eXAiOiJKV1QiLCJhbGciOiJIUzI1NiJ9.eyJpc3MiOiJGaWxlQnJvd3NlciBRdWFudHVtIiwiYXVkIjpbImZpbmRlci13ZWIiLCJmaW5kZXItcGFzc3dvcmQiXSwiZXhwIjoxODAxMjA5NjAwLCJpYXQiOjE4MDAwMDAwMDAsImp0aSI6InN5bnRoZXRpYy1wMC1idWlsZDE3LWZpbmRlci13ZWIifQ.AWJwBdBOKgEY27Rxo7Tq5-KxZ7Za8fhfXPvfnwvqnyg"
	const webDigest = "e1bd3c391b55513f8f90fa7860f57dbedfa7b388c624b8bab4d039c74e8632c5"

	f := newSessionFixture(t, "/")
	f.addHighUser(t)
	setFixtureKey(t, t.Context(), f.app.db.Writer, `"legacy-short!"`, []byte("legacy-short!"))
	a, err := Open(t.Context(), f.cfg, f.deps)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	f.app = a
	f.server = httptest.NewServer(a)
	defer f.server.Close()
	self := "users?username=self"
	f.request(t, "GET", self, native, nil, nil, nil, 401)
	if _, err := a.db.Writer.ExecContext(t.Context(), `
INSERT INTO sessions(digest,user_id,audience,expires_at,legacy) VALUES (?, ?, '', 1801209600, 0), (?, ?, '', 1801209600, 1)`,
		nativeDigest, highUserID, webDigest, highUserID); err != nil {
		t.Fatal(err)
	}
	f.request(t, "GET", self, native, nil, nil, nil, 401)
	if _, err := a.db.Writer.ExecContext(t.Context(), "UPDATE sessions SET legacy=1 WHERE digest=?", nativeDigest); err != nil {
		t.Fatal(err)
	}
	check := func(result httpReply) {
		t.Helper()
		if readFixtureJSON[profile](t, result.data).Username != "high-user" {
			t.Fatal("legacy digest did not resolve to its high-bit owner")
		}
	}
	check(f.request(t, "GET", self, native, nil, nil, nil, 200))
	check(f.request(t, "GET", self, "", nil, nil, []*http.Cookie{{Name: mainCookie, Value: web}}, 200))
	f.request(t, "GET", self, web, nil, nil, nil, 401)
	f.request(t, "GET", self, "", nil, nil, []*http.Cookie{{Name: mainCookie, Value: native}}, 401)
	f.request(t, "POST", "auth/logout", native, nil, nil, nil, 200)
	f.request(t, "GET", self, native, nil, nil, nil, 401)
	cookie := []*http.Cookie{{Name: mainCookie, Value: web}}
	f.clock.set(time.Unix(1801209600, 0))
	f.request(t, "GET", self, "", nil, nil, cookie, 401)
}

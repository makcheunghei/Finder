package identityproof

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/fxamacker/cbor/v2"
	"github.com/go-webauthn/webauthn/webauthn"
)

const testRPID = "finder.example.invalid"

type platformOptions struct {
	SessionID string `json:"sessionID"`
	PublicKey struct {
		Challenge string `json:"challenge"`
		RP        struct {
			ID string `json:"id"`
		} `json:"rp"`
		RPID             string `json:"rpId"`
		UserVerification string `json:"userVerification"`
		User             struct {
			ID string `json:"id"`
		} `json:"user"`
	} `json:"publicKey"`
}

func syntheticClientData(t *testing.T, kind, origin, challenge string) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"type": kind, "origin": origin, "challenge": challenge, "crossOrigin": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func syntheticAuthData(flags byte, count uint32) []byte {
	hash := sha256.Sum256([]byte(testRPID))
	data := append(hash[:], flags)
	return binary.BigEndian.AppendUint32(data, count)
}

func syntheticRegistration(t *testing.T, key *ecdsa.PrivateKey, id []byte, origin string, options platformOptions) map[string]any {
	t.Helper()
	cose, err := cbor.Marshal(map[int]any{
		1: 2, 3: -7, -1: 1, -2: key.X.FillBytes(make([]byte, 32)), -3: key.Y.FillBytes(make([]byte, 32)),
	})
	if err != nil {
		t.Fatal(err)
	}
	data := syntheticAuthData(0x45, 0) // UP, UV and attested credential data.
	data = append(data, make([]byte, 16)...)
	data = binary.BigEndian.AppendUint16(data, uint16(len(id)))
	data = append(data, id...)
	data = append(data, cose...)
	attestation, err := cbor.Marshal(map[string]any{
		"fmt": "none", "authData": data, "attStmt": map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return syntheticCredential(id, map[string]any{
		"clientDataJSON":    rawURL.EncodeToString(syntheticClientData(t, "webauthn.create", origin, options.PublicKey.Challenge)),
		"attestationObject": rawURL.EncodeToString(attestation),
		"transports":        []string{"internal"},
	})
}

func syntheticAssertion(t *testing.T, key *ecdsa.PrivateKey, id []byte, userID, origin string, options platformOptions, count uint32) map[string]any {
	t.Helper()
	data := syntheticAuthData(0x05, count) // UP and UV.
	clientData := syntheticClientData(t, "webauthn.get", origin, options.PublicKey.Challenge)
	clientHash := sha256.Sum256(clientData)
	digest := sha256.Sum256(append(data, clientHash[:]...))
	return syntheticCredential(id, map[string]any{
		"clientDataJSON":    rawURL.EncodeToString(clientData),
		"authenticatorData": rawURL.EncodeToString(data),
		"signature":         rawURL.EncodeToString(signDigest(t, key, digest[:])),
		"userHandle":        rawURL.EncodeToString([]byte(userID)),
	})
}

func syntheticCredential(id []byte, response map[string]any) map[string]any {
	return map[string]any{
		"id": rawURL.EncodeToString(id), "rawId": rawURL.EncodeToString(id), "type": "public-key",
		"authenticatorAttachment": "platform", "clientExtensionResults": map[string]any{}, "response": response,
	}
}

func TestWebAuthnRegistrationAndLogin(t *testing.T) {
	f := newFixture(t, nil, nil)
	key := newKey(t)
	id := []byte("synthetic-platform-credential")
	idText := rawURL.EncodeToString(id)
	expectStatus(t, f.post("platform/begin-register?username=bob", "alice-web-password", nil), http.StatusForbidden)

	options := responseJSON[platformOptions](t, f.post("platform/begin-register?username=bob", "bob-web-password", nil), http.StatusOK)
	if options.PublicKey.User.ID != rawURL.EncodeToString([]byte(testBobID)) || options.PublicKey.RP.ID != testRPID {
		t.Fatalf("wrong registration options: %+v", options)
	}
	finish := "platform/finish-register?session_id=" + options.SessionID
	expectStatus(t, f.post(finish, "alice-web-password", syntheticRegistration(t, key, id, testOrigin, options)), http.StatusUnauthorized)
	expectStatus(t, f.post(finish, "bob-web-password", syntheticRegistration(t, key, id, "https://other.example.invalid", options)), http.StatusUnauthorized)
	expectStatus(t, f.post(finish, "bob-web-password", syntheticRegistration(t, key, id, testOrigin, options)), http.StatusUnauthorized)

	options = responseJSON[platformOptions](t, f.post("platform/begin-register?username=bob", "bob-web-password", nil), http.StatusOK)
	finish = "platform/finish-register?session_id=" + options.SessionID
	response := responseJSON[map[string]string](t, f.post(finish, "bob-web-password", syntheticRegistration(t, key, id, testOrigin, options)), http.StatusOK)
	if response["credentialID"] != idText {
		t.Fatalf("wrong registration response: %v", response)
	}
	available, err := f.service.HasPlatform(context.Background(), testBobID, testOrigin)
	if err != nil || !available {
		t.Fatalf("credential missing at origin: %v %v", available, err)
	}
	available, err = f.service.HasPlatform(context.Background(), testBobID, "https://finder.example.invalid")
	if err != nil || available {
		t.Fatalf("credential available at other origin: %v %v", available, err)
	}
	expectStatus(t, f.request("POST", testOrigin, "platform/begin-login?username=bob", "", nil,
		map[string]string{"Origin": "https://other.example.invalid"}), http.StatusForbidden)

	assertion := responseJSON[platformOptions](t, f.post("platform/begin-login?username=bob", "", nil), http.StatusOK)
	if assertion.PublicKey.RPID != testRPID || assertion.PublicKey.UserVerification != "required" {
		t.Fatalf("wrong assertion options: %+v", assertion)
	}
	attempt := "platform/finish-login?session_id=" + assertion.SessionID
	expectStatus(t, f.post(attempt, "alice-web", syntheticAssertion(t, key, id, testBobID, testOrigin, assertion, 1)), http.StatusUnauthorized)
	expectStatus(t, f.post(attempt, "", syntheticAssertion(t, key, id, "1", testOrigin, assertion, 1)), http.StatusUnauthorized)

	assertion = responseJSON[platformOptions](t, f.post("platform/begin-login?username=bob", "", nil), http.StatusOK)
	attempt = "platform/finish-login?session_id=" + assertion.SessionID
	proof := syntheticAssertion(t, key, id, testBobID, testOrigin, assertion, 1)
	login := f.post(attempt, "", proof)
	expectStatus(t, login, http.StatusNoContent)
	if login.Body.Len() != 0 || login.Header().Get("Set-Cookie") == "" ||
		login.Header().Get("X-Test-Issued") != testBobID || login.Header().Get("X-Test-Rotated") != "" {
		t.Fatalf("unexpected Web login: %v %q", login.Header(), login.Body)
	}
	expectStatus(t, f.post(attempt, "", proof), http.StatusUnauthorized)
	recordBefore := readWebRecord(t, f, idText, 1)

	expectStatus(t, f.post("platform/begin-login?username=bob&reauth=current", "alice-web", nil), http.StatusForbidden)
	assertion = responseJSON[platformOptions](t, f.post("platform/begin-login?username=bob&reauth=current", "bob-web", nil), http.StatusOK)
	attempt = "platform/finish-login?reauth=current&session_id=" + assertion.SessionID
	renewal := f.post(attempt, "bob-web", syntheticAssertion(t, key, id, testBobID, testOrigin, assertion, 2))
	expectStatus(t, renewal, http.StatusNoContent)
	if renewal.Header().Get("X-Test-Rotated") != "bob-web" {
		t.Fatalf("rotation lost original session binding: %v", renewal.Header())
	}
	recordAfter := readWebRecord(t, f, idText, 2)
	if err := f.service.replaceCredential(context.Background(), testBobID, testOrigin, idText, recordBefore, recordBefore); !errors.Is(err, errConflict) {
		t.Fatalf("a stale credential record overwrote the counter: %v", err)
	}
	assertion = responseJSON[platformOptions](t, f.post("platform/begin-login?username=bob", "", nil), http.StatusOK)
	expectStatus(t, f.post("platform/finish-login?session_id="+assertion.SessionID, "",
		syntheticAssertion(t, key, id, testBobID, testOrigin, assertion, 2)), http.StatusUnauthorized)
	if string(readWebRecord(t, f, idText, 2)) != string(recordAfter) {
		t.Fatal("rejected assertion altered the stored credential")
	}

	assertion = responseJSON[platformOptions](t, f.post("platform/begin-login?username=bob", "alice-web", nil), http.StatusOK)
	attempt = "platform/finish-login?session_id=" + assertion.SessionID
	proof = syntheticAssertion(t, key, id, testBobID, testOrigin, assertion, 3)
	switchAccount := f.post(attempt, "alice-web", proof)
	expectStatus(t, switchAccount, http.StatusNoContent)
	if switchAccount.Header().Get("X-Test-Issued") != testBobID || switchAccount.Header().Get("X-Test-Rotated") != "" {
		t.Fatalf("proof for Bob affected Alice's session: %v", switchAccount.Header())
	}

	expectStatus(t, f.request("DELETE", testOrigin, "platform/credentials/"+idText, "alice-web", nil, nil), http.StatusNotFound)
	expectStatus(t, f.request("DELETE", "https://other.example.invalid", "platform/credentials/"+idText, "bob-web", nil, nil), http.StatusNotFound)
	expectStatus(t, f.request("DELETE", testOrigin, "platform/credentials/"+idText, "bob-web", nil, nil), http.StatusNoContent)
	expectStatus(t, f.post("platform/begin-login?username=bob", "", nil), http.StatusUnauthorized)
}

func readWebRecord(t *testing.T, f *fixture, id string, counter uint32) []byte {
	t.Helper()
	record, err := f.service.credential(context.Background(), testBobID, testOrigin, id)
	if err != nil {
		t.Fatal(err)
	}
	var credential webauthn.Credential
	if err := json.Unmarshal(record, &credential); err != nil {
		t.Fatal(err)
	}
	if credential.Authenticator.SignCount != counter {
		t.Fatalf("signCount = %d, want %d", credential.Authenticator.SignCount, counter)
	}
	return record
}

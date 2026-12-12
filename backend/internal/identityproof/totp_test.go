package identityproof

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"
)

func TestLegacyTOTP(t *testing.T) {
	ctx := context.Background()
	aesKey := bytes.Repeat([]byte{0x45}, 32)
	f := newFixture(t, aesKey, nil)
	f.now = time.Unix(59, 0)
	// RFC 6238 test seed and time. Finder uses the final six digits here.
	const seed = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	const code = "287082"
	if err := f.service.VerifyTOTP(ctx, "1", code); !errors.Is(err, ErrTOTPNotConfigured) {
		t.Fatalf("missing legacy seed returned %v", err)
	}
	exec(t, f.db, `UPDATE users SET user_data = json_object('totpSecret', ?) WHERE id = '1'`, seed)
	if err := f.service.VerifyTOTP(ctx, "1", code); err != nil {
		t.Fatalf("plaintext legacy seed failed with AES configured: %v", err)
	}
	if err := f.service.VerifyTOTP(ctx, "1", "invalid"); !errors.Is(err, ErrTOTPInvalid) {
		t.Fatalf("invalid OTP returned %v", err)
	}

	block, err := aes.NewCipher(aesKey)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := bytes.Repeat([]byte{0x23}, gcm.NonceSize())
	ciphertext := gcm.Seal(nil, nonce, []byte(seed), nil)
	encodedNonce := base64.StdEncoding.EncodeToString(nonce)
	exec(t, f.db, `UPDATE users SET user_data = json_object('totpSecret', ?, 'totpNonce', ?) WHERE id = ?`,
		base64.StdEncoding.EncodeToString(ciphertext), encodedNonce, testBobID)
	if err := f.service.VerifyTOTP(ctx, testBobID, code); err != nil {
		t.Fatalf("legacy AES-GCM seed failed: %v", err)
	}
	f.now = time.Unix(60, 0)
	if err := f.service.VerifyTOTP(ctx, testBobID, code); err != nil {
		t.Fatalf("adjacent step failed: %v", err)
	}
	f.now = time.Unix(90, 0)
	if err := f.service.VerifyTOTP(ctx, testBobID, code); !errors.Is(err, ErrTOTPInvalid) {
		t.Fatalf("old time step returned %v", err)
	}
	ciphertext[len(ciphertext)-1] ^= 0x80
	exec(t, f.db, `UPDATE users SET user_data = json_object('totpSecret', ?, 'totpNonce', ?) WHERE id = ?`,
		base64.StdEncoding.EncodeToString(ciphertext), encodedNonce, testBobID)
	if err := f.service.VerifyTOTP(ctx, testBobID, code); !errors.Is(err, errTOTPStorage) {
		t.Fatalf("altered AES-GCM tag returned %v", err)
	}
	exec(t, f.db, `UPDATE users SET user_data = json_object('totpSecret', ?, 'totpNonce', 42) WHERE id = '1'`, seed)
	if err := f.service.VerifyTOTP(ctx, "1", code); !errors.Is(err, errTOTPStorage) {
		t.Fatalf("malformed legacy configuration returned %v", err)
	}
}

func TestTOTPEnrollment(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		key  []byte
	}{
		{name: "legacy-no-key"},
		{name: "configured-aes", key: bytes.Repeat([]byte{0xf1}, 32)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.key, nil)
			const generate = "otp/generate?username=alice&session=finder-web"
			const verify = "otp/verify?username=alice&session=finder-web"
			headers := map[string]string{"X-Password": "test%2B%25%20password"}
			expectStatus(t, f.post(generate, "", nil), http.StatusUnauthorized)
			expectStatus(t, f.request("POST", testOrigin, generate, "", nil, map[string]string{
				"X-Password": "wrong",
			}), http.StatusUnauthorized)
			expectStatus(t, f.request("POST", testOrigin, generate, "bob-web", nil, headers), http.StatusForbidden)

			f.request("POST", testOrigin, generate, "", nil, headers)
			f.now = f.now.Add(5 * time.Minute)
			expectStatus(t, f.request("POST", testOrigin, verify, "", nil, headers), http.StatusUnauthorized)

			generated := responseJSON[map[string]string](t, f.request("POST", testOrigin, generate, "", nil, headers), http.StatusOK)
			uri, err := url.Parse(generated["url"])
			if err != nil || uri.Scheme != "otpauth" || uri.Host != "totp" || uri.Path != "/Finder:alice" {
				t.Fatalf("wrong pairing URL shape: %v", err)
			}
			seed := uri.Query().Get("secret")
			key, err := totpBase32.DecodeString(seed)
			if err != nil || len(key) != 20 {
				t.Fatalf("wrong seed shape: %v", err)
			}
			if err := f.service.VerifyTOTP(ctx, "1", "000000"); !errors.Is(err, ErrTOTPNotConfigured) {
				t.Fatalf("pending seed became an active factor: %v", err)
			}
			headers["X-Secret"] = "abcdef"
			expectStatus(t, f.request("POST", testOrigin, verify, "", nil, headers), http.StatusUnauthorized)
			headers["X-Secret"] = totpCode(key, uint64(f.now.Unix()/30))
			expectStatus(t, f.request("POST", "https://other.example.invalid", verify, "", nil, headers), http.StatusUnauthorized)
			expectStatus(t, f.request("POST", testOrigin, "otp/verify?username=alice&session=native", "", nil, headers), http.StatusUnauthorized)
			expectStatus(t, f.request("POST", testOrigin, "otp/verify?username=bob&session=finder-web", "", nil, headers), http.StatusUnauthorized)
			expectStatus(t, f.request("POST", testOrigin, verify, "alice-web", nil, headers), http.StatusUnauthorized)
			expectStatus(t, f.request("POST", testOrigin, verify, "", nil, headers), http.StatusOK)
			expectStatus(t, f.request("POST", testOrigin, verify, "", nil, headers), http.StatusForbidden)
			expectStatus(t, f.request("POST", testOrigin, generate, "", nil, headers), http.StatusForbidden)
			if err := f.service.VerifyTOTP(ctx, "1", headers["X-Secret"]); err != nil {
				t.Fatalf("verified enrollment cannot log in: %v", err)
			}
			var document []byte
			if err := f.db.QueryRow(`SELECT user_data FROM users WHERE id = '1'`).Scan(&document); err != nil {
				t.Fatal(err)
			}
			var record struct {
				totpFields
				Canary struct{ Keep bool }
			}
			if err := json.Unmarshal(document, &record); err != nil || !record.Canary.Keep {
				t.Fatalf("enrollment did not preserve the account document: %v", err)
			}
			if len(tc.key) == 0 && (record.Secret != seed || record.Nonce != "") {
				t.Fatal("legacy deployment did not store a compatible plaintext seed")
			}
			if len(tc.key) != 0 && (record.Secret == "" || record.Secret == seed || record.Nonce == "") {
				t.Fatal("configured deployment did not store encrypted seed and nonce")
			}
		})
	}
}

func TestLegacyTOTPKey(t *testing.T) {
	key, err := LegacyTOTPKey("")
	if err != nil || key != nil {
		t.Fatalf("empty setting should disable the legacy key, got len=%d, err=%v", len(key), err)
	}

	for _, size := range []int{16, 24, 32} {
		t.Run(fmt.Sprintf("base64-%d", size), func(t *testing.T) {
			raw := bytes.Repeat([]byte{0xfb}, size)
			decoded, err := LegacyTOTPKey(base64.StdEncoding.EncodeToString(raw))
			if err != nil || !bytes.Equal(decoded, raw) {
				t.Fatalf("valid AES key was not decoded directly: %v", err)
			}
		})
	}

	// This is valid Base64 for three bytes. It must derive a key from the
	// setting text, not the decoded value.
	key, err = LegacyTOTPKey("YWJj")
	if err != nil || hex.EncodeToString(key) != "659d57bade0ca21d6fd5c91130767a3cd8240ba77f2caea7fb9dfd3d7427d22e" {
		t.Fatalf("non-AES Base64 did not use PBKDF2: %v", err)
	}
}

func TestLegacyTOTPCiphertextWithCurrentEnrollment(t *testing.T) {
	const (
		// Generated independently with Python hashlib.pbkdf2_hmac and
		// cryptography AESGCM using the RFC 6238 test seed.
		oldSetting = "舊 Finder TOTP + secret "
		oldKeyHex  = "3df4a8d7c2e2fc2e0e2bb824d986ae186cbffae0bfbd8daf047d10e1b5f063d8"
		oldRecord  = `{"totpSecret":"mlQLKVXziMgeDu6K+m6xnzCK6eLx8dwF8/iNgNPa/K/qbXueIZbsb3zrGVg/ghlg", "totpNonce":"BxrVMq6tTdVZwcAi", "keep":true}`
		oldCode    = "287082"
	)
	legacyKey, err := LegacyTOTPKey(oldSetting)
	if err != nil || hex.EncodeToString(legacyKey) != oldKeyHex {
		t.Fatalf("legacy UTF-8 PBKDF2 vector failed: %v", err)
	}

	currentKey := bytes.Repeat([]byte{0x64}, 32)
	f := newFixture(t, currentKey, legacyKey)
	f.now = time.Unix(59, 0)
	ctx := context.Background()
	exec(t, f.db, `UPDATE users SET user_data = ? WHERE id = ?`, oldRecord, testBobID)

	if err := f.service.VerifyTOTP(ctx, testBobID, oldCode); err != nil {
		t.Fatalf("stored legacy ciphertext did not verify: %v", err)
	}
	if err := f.service.VerifyTOTP(ctx, testBobID, "abcdef"); !errors.Is(err, ErrTOTPInvalid) {
		t.Fatalf("invalid OTP returned %v", err)
	}

	headers := map[string]string{"X-Password": "test%2B%25%20password"}
	generate := f.request("POST", testOrigin, "otp/generate?username=alice", "", nil, headers)
	pairing := responseJSON[map[string]string](t, generate, http.StatusOK)
	uri, err := url.Parse(pairing["url"])
	if err != nil {
		t.Fatal(err)
	}
	seed, err := totpBase32.DecodeString(uri.Query().Get("secret"))
	if err != nil {
		t.Fatal(err)
	}
	headers["X-Secret"] = totpCode(seed, uint64(f.now.Unix()/30))
	expectStatus(t, f.request("POST", testOrigin, "otp/verify?username=alice", "", nil, headers), http.StatusOK)

	currentConfig := f.service.config
	currentConfig.TOTPKey = currentKey
	currentOnly, err := New(f.db, currentConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := currentOnly.VerifyTOTP(ctx, "1", headers["X-Secret"]); err != nil {
		t.Fatalf("enrollment did not use the current key: %v", err)
	}
	if err := currentOnly.VerifyTOTP(ctx, testBobID, oldCode); !errors.Is(err, errTOTPStorage) {
		t.Fatalf("legacy ciphertext without a legacy key returned %v", err)
	}

	var after string
	if err := f.db.QueryRow(`SELECT user_data FROM users WHERE id = ?`, testBobID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != oldRecord {
		t.Fatal("verifying the legacy record changed the stored bytes")
	}
}

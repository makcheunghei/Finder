package identityproof

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var (
	ErrTOTPNotConfigured = errors.New("OTP not configured")
	ErrTOTPInvalid       = errors.New("invalid OTP code")

	errTOTPStorage = errors.New("invalid stored TOTP configuration")
	totpBase32     = base32.StdEncoding.WithPadding(base32.NoPadding)
)

// LegacyTOTPKey decodes the original TOTP encryption setting. An empty setting
// disables the legacy key. Passphrases are derived from their original bytes.
func LegacyTOTPKey(setting string) ([]byte, error) {
	if setting == "" {
		return nil, nil
	}
	if key, err := base64.StdEncoding.DecodeString(setting); err == nil {
		switch len(key) {
		case 16, 24, 32:
			return key, nil
		}
	}
	const legacySalt = "\xda\x90\x45\xc3\x06\xb5\x99\x9f\xb6\xae\xfc\x14\xef\x27\x6e\x6a"
	return pbkdf2.Key(sha256.New, setting, []byte(legacySalt), 4096, 32)
}

func newTOTPCipher(key []byte) (cipher.AEAD, error) {
	if len(key) == 0 {
		return nil, nil
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

type totpFields struct {
	Secret string `json:"totpSecret"`
	Nonce  string `json:"totpNonce"`
}

type userDataReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func storedTOTP(ctx context.Context, db userDataReader, userID string) (totpFields, error) {
	var fields totpFields
	var secretType, nonceType, secret, nonce sql.NullString
	err := db.QueryRowContext(ctx, `SELECT json_type(user_data, '$.totpSecret'),
		json_type(user_data, '$.totpNonce'), json_extract(user_data, '$.totpSecret'),
		json_extract(user_data, '$.totpNonce') FROM users WHERE id = ? AND json_type(user_data) = 'object'`, userID).
		Scan(&secretType, &nonceType, &secret, &nonce)
	if errors.Is(err, sql.ErrNoRows) {
		return fields, ErrUnauthorized
	}
	if err != nil {
		return fields, err
	}
	if (secretType.Valid && secretType.String != "text") ||
		(nonceType.Valid && nonceType.String != "text") {
		return fields, errTOTPStorage
	}
	return totpFields{Secret: secret.String, Nonce: nonce.String}, nil
}

func (s *Service) encodeTOTPSeed(seed string) totpFields {
	if s.totpCipher == nil {
		return totpFields{Secret: seed}
	}
	nonce := randomBytes(s.totpCipher.NonceSize())
	ciphertext := s.totpCipher.Seal(nil, nonce, []byte(seed), nil)
	return totpFields{
		Secret: base64.StdEncoding.EncodeToString(ciphertext),
		Nonce:  base64.StdEncoding.EncodeToString(nonce),
	}
}

func (s *Service) decodeTOTPSeed(fields totpFields) ([]byte, error) {
	if fields.Secret == "" && fields.Nonce == "" {
		return nil, ErrTOTPNotConfigured
	}
	seed := fields.Secret
	if fields.Nonce != "" {
		var err error
		seed, err = s.decryptTOTPSeed(fields)
		if err != nil {
			return nil, err
		}
	}
	seed = strings.TrimRight(strings.ToUpper(strings.TrimSpace(seed)), "=")
	key, err := totpBase32.DecodeString(seed)
	if err != nil || len(key) == 0 {
		return nil, errTOTPStorage
	}
	return key, nil
}

func (s *Service) decryptTOTPSeed(fields totpFields) (string, error) {
	nonce, nonceErr := base64.StdEncoding.Strict().DecodeString(fields.Nonce)
	ciphertext, cipherErr := base64.StdEncoding.Strict().DecodeString(fields.Secret)
	if nonceErr != nil || cipherErr != nil {
		return "", errTOTPStorage
	}
	for _, aead := range [...]cipher.AEAD{s.totpCipher, s.legacyTOTPCipher} {
		if aead != nil && len(nonce) == aead.NonceSize() {
			if plaintext, err := aead.Open(nil, nonce, ciphertext, nil); err == nil {
				return string(plaintext), nil
			}
		}
	}
	return "", errTOTPStorage
}

// VerifyTOTP checks the existing account seed for the password login flow.
// Callers distinguish missing enrollment from an invalid code via errors.Is.
func (s *Service) VerifyTOTP(ctx context.Context, userID, code string) error {
	fields, err := storedTOTP(ctx, s.db, userID)
	if err != nil {
		return err
	}
	return s.verifyTOTP(fields, code, s.config.Now())
}

func (s *Service) verifyTOTP(fields totpFields, code string, now time.Time) error {
	key, err := s.decodeTOTPSeed(fields)
	if err != nil {
		return err
	}
	if len(code) != 6 {
		return ErrTOTPInvalid
	}
	step := now.Unix() / 30
	valid := 0
	for offset := int64(-1); offset <= 1; offset++ {
		if step+offset >= 0 {
			candidate := totpCode(key, uint64(step+offset))
			valid |= subtle.ConstantTimeCompare([]byte(code), []byte(candidate))
		}
	}
	if valid == 0 {
		return ErrTOTPInvalid
	}
	return nil
}

// TOTP retains the 30-second, six-digit HMAC-SHA1 format of the stored seeds.
func totpCode(key []byte, step uint64) string {
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], step)
	mac := hmac.New(sha1.New, key)
	mac.Write(counter[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	value := binary.BigEndian.Uint32(sum[offset:]) & 0x7fffffff
	return fmt.Sprintf("%06d", value%1_000_000)
}

type otpEnrollment struct {
	id       string
	userID   string
	username string
	binding  string
}

func (s *Service) otpEnrollment(r *http.Request, origin string) (otpEnrollment, error) {
	query := r.URL.Query()
	username := query.Get("username")
	mode := query.Get("session")
	if username == "" || (mode != "" && mode != AudienceWeb && mode != "native") {
		return otpEnrollment{}, errMalformed
	}
	encoded := r.Header.Get("X-Password")
	if encoded == "" {
		return otpEnrollment{}, ErrUnauthorized
	}
	password, err := url.PathUnescape(encoded)
	if err != nil {
		return otpEnrollment{}, errMalformed
	}
	userID, err := s.config.CheckPassword(r, username, password)
	if err != nil {
		return otpEnrollment{}, err
	}
	if userID == "" {
		return otpEnrollment{}, ErrUnauthorized
	}
	session, err := s.currentSession(r)
	if err != nil {
		return otpEnrollment{}, err
	}
	if session.ID != "" && session.UserID != userID {
		return otpEnrollment{}, ErrForbidden
	}
	binding := mode + ":" + session.ID
	hash := sha256.Sum256([]byte(strings.Join([]string{otpEnroll, origin, userID, binding}, "\x00")))
	return otpEnrollment{rawURL.EncodeToString(hash[:]), userID, username, binding}, nil
}

func (s *Service) otpGenerate(w http.ResponseWriter, r *http.Request, origin string) error {
	enrollment, err := s.otpEnrollment(r, origin)
	if err != nil {
		return err
	}
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.requireUnconfiguredTOTP(ctx, tx, enrollment.userID); err != nil {
		return err
	}
	now := s.config.Now()
	if err := pruneExpired(ctx, tx, now); err != nil {
		return err
	}
	seed := totpBase32.EncodeToString(randomBytes(20))
	payload, err := json.Marshal(s.encodeTOTPSeed(seed))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO finder_identity_challenges
		(id, purpose, origin, user_id, binding, payload, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET payload = excluded.payload, expires_at = excluded.expires_at`,
		enrollment.id, otpEnroll, origin, enrollment.userID, enrollment.binding, payload, now.Add(ceremonyLifetime).UnixMilli())
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	uri := url.URL{
		Scheme: "otpauth", Host: "totp", Path: "/Finder:" + enrollment.username,
		RawQuery: url.Values{"secret": {seed}, "issuer": {"Finder"}}.Encode(),
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"url": uri.String(), "message": "OTP secret generated successfully.",
	})
	return nil
}

func (s *Service) otpVerify(w http.ResponseWriter, r *http.Request, origin string) error {
	enrollment, err := s.otpEnrollment(r, origin)
	if err != nil {
		return err
	}
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.requireUnconfiguredTOTP(ctx, tx, enrollment.userID); err != nil {
		return err
	}
	now := s.config.Now()
	var payload []byte
	err = tx.QueryRowContext(ctx, `SELECT payload FROM finder_identity_challenges
		WHERE id = ? AND purpose = ? AND origin = ? AND user_id = ? AND binding = ? AND expires_at > ?`,
		enrollment.id, otpEnroll, origin, enrollment.userID, enrollment.binding, now.UnixMilli()).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTOTPNotConfigured
	}
	if err != nil {
		return err
	}
	var fields totpFields
	if err := json.Unmarshal(payload, &fields); err != nil {
		return err
	}
	if err := s.verifyTOTP(fields, r.Header.Get("X-Secret"), now); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE users SET user_data =
		json_set(user_data, '$.totpSecret', ?, '$.totpNonce', ?) WHERE id = ?`,
		fields.Secret, fields.Nonce, enrollment.userID)
	if err := expectChanged(result, err, ErrUnauthorized); err != nil {
		return err
	}
	// Once configured, there is no pending enrollment for this user on any origin.
	if _, err := tx.ExecContext(ctx, `DELETE FROM finder_identity_challenges
		WHERE purpose = ? AND user_id = ?`, otpEnroll, enrollment.userID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "OTP enabled"})
	return nil
}

func (s *Service) requireUnconfiguredTOTP(ctx context.Context, tx *sql.Tx, userID string) error {
	fields, err := storedTOTP(ctx, tx, userID)
	if err != nil {
		return err
	}
	if fields.Secret != "" || fields.Nonce != "" {
		return ErrForbidden
	}
	return nil
}

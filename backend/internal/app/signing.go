package app

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
)

const issuer = "FileBrowser Quantum"

type keyReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

const signingKeyName, signingDigestName = "auth.signingKey", "auth.signingKeyDigest"

func (a *App) initializeSigningKey(ctx context.Context, tx *sql.Tx, empty bool) error {
	if !empty {
		return a.loadSigningKey(ctx, tx)
	}
	err := a.loadSigningKey(ctx, tx)
	if !errors.Is(err, errNoSigningKey) {
		return err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	data, err := json.Marshal(base64.StdEncoding.EncodeToString(key))
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES (?,?),(?,?)",
		signingKeyName, string(data), signingDigestName, digest(key)); err != nil {
		return err
	}
	a.key = key
	return nil
}

var errNoSigningKey = errors.New("signing key and its integrity record are missing")

func (a *App) loadSigningKey(ctx context.Context, db keyReader) error {
	var encoded, check string
	keyErr := db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = ?", signingKeyName).Scan(&encoded)
	checkErr := db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = ?", signingDigestName).Scan(&check)
	if errors.Is(keyErr, sql.ErrNoRows) && errors.Is(checkErr, sql.ErrNoRows) {
		return errNoSigningKey
	}
	if keyErr != nil || checkErr != nil {
		return errors.Join(errors.New("signing key or its integrity record is missing or unreadable"), keyErr, checkErr)
	}
	var text string
	if err := json.Unmarshal([]byte(encoded), &text); err != nil || text == "" {
		return errors.New("invalid signing key encoding")
	}
	key, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		// Version P5 may import older raw JSON string keys. The integrity
		// record must still match the exact decoded key bytes.
		key = []byte(text)
	}
	if len(key) == 0 || !hmac.Equal([]byte(digest(key)), []byte(check)) {
		return errors.New("invalid signing key or integrity record")
	}
	a.key = key
	return nil
}

type claims struct {
	Issuer   string   `json:"iss"`
	Subject  string   `json:"sub,omitempty"`
	Audience []string `json:"aud,omitempty"`
	Issued   int64    `json:"iat"`
	Expires  int64    `json:"exp"`
	ID       string   `json:"jti"`
}

func digest(value []byte) string {
	hash := sha256.Sum256(value)
	return hex.EncodeToString(hash[:])
}

func (a *App) mac(data string) []byte {
	mac := hmac.New(sha256.New, a.key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func (a *App) sign(c claims) (string, error) {
	encoded, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	base := jwtHeader() + "." + base64.RawURLEncoding.EncodeToString(encoded)
	return base + "." + base64.RawURLEncoding.EncodeToString(a.mac(base)), nil
}

func jwtHeader() string {
	return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
}

func (a *App) verify(raw string) (claims, error) {
	var c claims
	if len(raw) > 4096 {
		return c, errUnauthorized
	}
	header, suffix, ok := strings.Cut(raw, ".")
	payload, sig, split := strings.Cut(suffix, ".")
	if !ok || !split {
		return c, errUnauthorized
	}
	actual, err := base64.RawURLEncoding.Strict().DecodeString(sig)
	if err != nil || !hmac.Equal(actual, a.mac(header+"."+payload)) {
		return c, errUnauthorized
	}
	var algorithm struct {
		Name     string          `json:"alg"`
		Critical json.RawMessage `json:"crit"`
		Base64   json.RawMessage `json:"b64"`
	}
	headerBytes, err := base64.RawURLEncoding.Strict().DecodeString(header)
	if err != nil || json.Unmarshal(headerBytes, &algorithm) != nil || algorithm.Name != "HS256" ||
		algorithm.Critical != nil || algorithm.Base64 != nil {
		return c, errUnauthorized
	}
	body, err := base64.RawURLEncoding.Strict().DecodeString(payload)
	if err != nil || json.Unmarshal(body, &c) != nil || c.Issuer != issuer || c.ID == "" ||
		c.Issued <= 0 || c.Issued > a.clock().Unix() || c.Expires <= c.Issued || !validAudiences(c.Audience) {
		return c, errUnauthorized
	}
	if c.Subject == "" {
		var subject struct {
			Value json.RawMessage `json:"sub"`
		}
		if json.Unmarshal(body, &subject) != nil || subject.Value != nil {
			return c, errUnauthorized
		}
		return c, nil
	}
	if _, err := userID(c.Subject); err != nil ||
		c.Expires-c.Issued != int64(lifetime(audience(c.Audience)).Seconds()) {
		return c, errUnauthorized
	}
	return c, nil
}

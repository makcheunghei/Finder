package identityproof

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"time"
)

const (
	nativeScope      = "native"
	nativeRegister   = "native-register"
	nativeLogin      = "native-login"
	platformRegister = "platform-register"
	platformLogin    = "platform-login"
	otpEnroll        = "otp-enroll"
)

type account struct {
	id       string
	username string
}

func (s *Service) accountByName(ctx context.Context, username string) (account, error) {
	if username == "" {
		return account{}, errMalformed
	}
	return scanAccount(s.db.QueryRowContext(ctx, `SELECT id, username FROM users WHERE username = ?`, username))
}

func (s *Service) accountByID(ctx context.Context, id string) (account, error) {
	return scanAccount(s.db.QueryRowContext(ctx, `SELECT id, username FROM users WHERE id = ?`, id))
}

func scanAccount(row *sql.Row) (account, error) {
	var user account
	err := row.Scan(&user.id, &user.username)
	if errors.Is(err, sql.ErrNoRows) {
		return account{}, ErrUnauthorized
	}
	return user, err
}

type pendingProof struct {
	userID  string
	payload []byte
}

func randomBytes(size int) []byte {
	out := make([]byte, size)
	rand.Read(out)
	return out
}

func (s *Service) startProof(ctx context.Context, purpose, origin, userID, binding string, payload []byte) (string, error) {
	id := rawURL.EncodeToString(randomBytes(32))
	now := s.config.Now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := pruneExpired(ctx, tx, now); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO finder_identity_challenges
		(id, purpose, origin, user_id, binding, payload, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, id, purpose, origin, userID, binding,
		payload, now.Add(ceremonyLifetime).UnixMilli()); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

func pruneExpired(ctx context.Context, tx *sql.Tx, now time.Time) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM finder_identity_challenges WHERE expires_at <= ?`, now.UnixMilli())
	return err
}

// takeProof removes the challenge before verification. A matching caller gets
// one attempt even if its signature, WebAuthn response, or session issuance fails.
func (s *Service) takeProof(ctx context.Context, id, purpose, origin, binding string) (pendingProof, error) {
	if id == "" {
		return pendingProof{}, errMalformed
	}
	var pending pendingProof
	err := s.db.QueryRowContext(ctx, `DELETE FROM finder_identity_challenges
		WHERE id = ? AND purpose = ? AND origin = ? AND binding = ? AND expires_at > ?
		RETURNING user_id, payload`, id, purpose, origin, binding, s.config.Now().UnixMilli()).
		Scan(&pending.userID, &pending.payload)
	if errors.Is(err, sql.ErrNoRows) {
		return pendingProof{}, ErrUnauthorized
	}
	return pending, err
}

func (s *Service) addCredential(ctx context.Context, userID, scope, credentialID string, record []byte) error {
	result, err := s.db.ExecContext(ctx, `INSERT INTO finder_credentials (user_id, scope, credential_id, record)
		VALUES (?, ?, ?, ?) ON CONFLICT (scope, credential_id) DO NOTHING`, userID, scope, credentialID, record)
	return expectChanged(result, err, errConflict)
}

func (s *Service) credential(ctx context.Context, userID, scope, id string) ([]byte, error) {
	var record []byte
	err := s.db.QueryRowContext(ctx, `SELECT record FROM finder_credentials
		WHERE user_id = ? AND scope = ? AND credential_id = ?`, userID, scope, id).Scan(&record)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnauthorized
	}
	return record, err
}

func (s *Service) replaceCredential(ctx context.Context, userID, scope, id string, before, after []byte) error {
	result, err := s.db.ExecContext(ctx, `UPDATE finder_credentials SET record = ?
		WHERE user_id = ? AND scope = ? AND credential_id = ? AND CAST(record AS BLOB) = ?`,
		after, userID, scope, id, before)
	return expectChanged(result, err, errConflict)
}

func (s *Service) deleteCredential(ctx context.Context, userID, scope, id string) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM finder_credentials
		WHERE user_id = ? AND scope = ? AND credential_id = ?`, userID, scope, id)
	return expectChanged(result, err, errNotFound)
}

func expectChanged(result sql.Result, err, unchanged error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count != 1 {
		return unchanged
	}
	return err
}

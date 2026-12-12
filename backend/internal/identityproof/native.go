package identityproof

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/json"
	"net/http"
)

type nativeChallenge struct {
	Challenge []byte
	Key       []byte
}

type nativeProofRequest struct {
	SessionID string `json:"sessionID"`
	Signature string `json:"signature"`
}

func (s *Service) nativeBeginRegister(w http.ResponseWriter, r *http.Request, origin string) error {
	session, err := s.requireSession(r, AudienceNative, true)
	if err != nil {
		return err
	}
	var req struct {
		PublicKey string `json:"publicKey"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	key, err := rawURL.DecodeString(req.PublicKey)
	if err != nil {
		return errMalformed
	}
	if _, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), key); err != nil {
		return errMalformed
	}
	return s.beginNative(w, r, nativeRegister, origin, session.UserID, session.ID, key)
}

func (s *Service) nativeFinishRegister(w http.ResponseWriter, r *http.Request, origin string) error {
	session, err := s.requireSession(r, AudienceNative, true)
	if err != nil {
		return err
	}
	pending, key, err := s.finishNative(r, nativeRegister, origin, session.ID)
	if err != nil {
		return err
	}
	if pending.userID != session.UserID {
		return ErrForbidden
	}
	id := nativeCredentialID(key)
	if err := s.addCredential(r.Context(), session.UserID, nativeScope, id, key); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]string{"credentialID": id})
	return nil
}

func (s *Service) nativeBeginLogin(w http.ResponseWriter, r *http.Request, origin string) error {
	binding, err := s.loginBinding(r, AudienceNative)
	if err != nil {
		return err
	}
	var req struct {
		Username     string `json:"username"`
		CredentialID string `json:"credentialID"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if req.CredentialID == "" {
		return errMalformed
	}
	user, err := s.accountByName(r.Context(), req.Username)
	if err != nil {
		return err
	}
	if err := binding.checkUser(user.id); err != nil {
		return err
	}
	key, err := s.credential(r.Context(), user.id, nativeScope, req.CredentialID)
	if err != nil {
		return err
	}
	if nativeCredentialID(key) != req.CredentialID {
		return ErrUnauthorized
	}
	return s.beginNative(w, r, nativeLogin, origin, user.id, binding.key(), key)
}

func (s *Service) nativeFinishLogin(w http.ResponseWriter, r *http.Request, origin string) error {
	binding, err := s.loginBinding(r, AudienceNative)
	if err != nil {
		return err
	}
	pending, key, err := s.finishNative(r, nativeLogin, origin, binding.key())
	if err != nil {
		return err
	}
	id := nativeCredentialID(key)
	record, err := s.credential(r.Context(), pending.userID, nativeScope, id)
	if err != nil {
		return err
	}
	if nativeCredentialID(record) != id {
		return ErrUnauthorized
	}
	return s.issueLogin(w, r, binding, pending.userID, AudienceNative)
}

func (s *Service) beginNative(w http.ResponseWriter, r *http.Request, purpose, origin, userID, binding string, key []byte) error {
	challenge := randomBytes(32)
	payload, err := json.Marshal(nativeChallenge{Challenge: challenge, Key: key})
	if err != nil {
		return err
	}
	id, err := s.startProof(r.Context(), purpose, origin, userID, binding, payload)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"sessionID": id,
		"challenge": rawURL.EncodeToString(challenge),
	})
	return nil
}

func (s *Service) finishNative(r *http.Request, purpose, origin, binding string) (pendingProof, []byte, error) {
	var req nativeProofRequest
	if err := readJSON(r, &req); err != nil {
		return pendingProof{}, nil, err
	}
	pending, err := s.takeProof(r.Context(), req.SessionID, purpose, origin, binding)
	if err != nil {
		return pendingProof{}, nil, err
	}
	var data nativeChallenge
	if err := json.Unmarshal(pending.payload, &data); err != nil {
		return pendingProof{}, nil, err
	}
	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), data.Key)
	if err != nil {
		return pendingProof{}, nil, ErrUnauthorized
	}
	signature, err := rawURL.DecodeString(req.Signature)
	digest := sha256.Sum256(data.Challenge)
	if err != nil || len(data.Challenge) != 32 || !ecdsa.VerifyASN1(key, digest[:], signature) {
		return pendingProof{}, nil, ErrUnauthorized
	}
	return pending, data.Key, nil
}

func nativeCredentialID(key []byte) string {
	digest := sha256.Sum256(key)
	return rawURL.EncodeToString(digest[:])
}

func (s *Service) removeNative(w http.ResponseWriter, r *http.Request, _ string) error {
	return s.removeCredential(w, r, AudienceNative, nativeScope)
}

func (s *Service) removeCredential(w http.ResponseWriter, r *http.Request, audience, scope string) error {
	session, err := s.requireSession(r, audience, false)
	if err != nil {
		return err
	}
	if err := s.deleteCredential(r.Context(), session.UserID, scope, r.PathValue("id")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

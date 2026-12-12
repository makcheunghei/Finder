package identityproof

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

type platformUser struct {
	account
	credentials []webauthn.Credential
}

func (u platformUser) WebAuthnID() []byte                         { return []byte(u.id) }
func (u platformUser) WebAuthnName() string                       { return u.username }
func (u platformUser) WebAuthnDisplayName() string                { return u.username }
func (u platformUser) WebAuthnCredentials() []webauthn.Credential { return u.credentials }

func relyingParty(origin string) (*webauthn.WebAuthn, error) {
	// requestOrigin has already validated the scheme and host.
	u, err := url.Parse(origin)
	if err != nil {
		return nil, err
	}
	return webauthn.New(&webauthn.Config{
		RPID:          u.Hostname(),
		RPDisplayName: "Finder",
		RPOrigins:     []string{origin},
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			AuthenticatorAttachment: protocol.Platform,
			UserVerification:        protocol.VerificationRequired,
		},
	})
}

func (s *Service) platformBeginRegister(w http.ResponseWriter, r *http.Request, origin string) error {
	session, err := s.requireSession(r, AudienceWeb, true)
	if err != nil {
		return err
	}
	user, err := s.accountByName(r.Context(), r.URL.Query().Get("username"))
	if err != nil {
		return err
	}
	if user.id != session.UserID {
		return ErrForbidden
	}
	platform, _, err := s.loadPlatformUser(r.Context(), user, origin)
	if err != nil {
		return err
	}
	rp, err := relyingParty(origin)
	if err != nil {
		return err
	}
	exclusions := make([]protocol.CredentialDescriptor, 0, len(platform.credentials))
	for _, credential := range platform.credentials {
		exclusions = append(exclusions, credential.Descriptor())
	}
	creation, data, err := rp.BeginRegistration(platform, webauthn.WithExclusions(exclusions))
	if err != nil {
		return err
	}
	return s.beginPlatform(w, r, platformRegister, origin, user.id, session.ID, data, creation.Response)
}

func (s *Service) platformFinishRegister(w http.ResponseWriter, r *http.Request, origin string) error {
	session, err := s.requireSession(r, AudienceWeb, true)
	if err != nil {
		return err
	}
	pending, data, err := s.platformProof(r, platformRegister, origin, session.ID)
	if err != nil {
		return err
	}
	if pending.userID != session.UserID {
		return ErrForbidden
	}
	user, err := s.accountByID(r.Context(), pending.userID)
	if err != nil {
		return err
	}
	rp, err := relyingParty(origin)
	if err != nil {
		return err
	}
	parsed, err := protocol.ParseCredentialCreationResponseBody(r.Body)
	if err != nil {
		return errMalformed
	}
	credential, err := rp.CreateCredential(platformUser{account: user}, data, parsed)
	if err != nil || !bytes.Equal(parsed.RawID, credential.ID) ||
		parsed.ID != rawURL.EncodeToString(credential.ID) {
		return ErrUnauthorized
	}
	record, err := json.Marshal(credential)
	if err != nil {
		return err
	}
	id := rawURL.EncodeToString(credential.ID)
	if err := s.addCredential(r.Context(), user.id, origin, id, record); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]string{"credentialID": id})
	return nil
}

func (s *Service) platformBeginLogin(w http.ResponseWriter, r *http.Request, origin string) error {
	binding, err := s.loginBinding(r, AudienceWeb)
	if err != nil {
		return err
	}
	user, err := s.accountByName(r.Context(), r.URL.Query().Get("username"))
	if err != nil {
		return err
	}
	if err := binding.checkUser(user.id); err != nil {
		return err
	}
	platform, _, err := s.loadPlatformUser(r.Context(), user, origin)
	if err != nil {
		return err
	}
	if len(platform.credentials) == 0 {
		return ErrUnauthorized
	}
	rp, err := relyingParty(origin)
	if err != nil {
		return err
	}
	assertion, data, err := rp.BeginLogin(platform)
	if err != nil {
		return err
	}
	return s.beginPlatform(w, r, platformLogin, origin, user.id, binding.key(), data, assertion.Response)
}

func (s *Service) platformFinishLogin(w http.ResponseWriter, r *http.Request, origin string) error {
	binding, err := s.loginBinding(r, AudienceWeb)
	if err != nil {
		return err
	}
	pending, data, err := s.platformProof(r, platformLogin, origin, binding.key())
	if err != nil {
		return err
	}
	if err := binding.checkUser(pending.userID); err != nil {
		return err
	}
	parsed, err := protocol.ParseCredentialRequestResponseBody(r.Body)
	if err != nil {
		return errMalformed
	}
	id := rawURL.EncodeToString(parsed.RawID)
	if parsed.ID != id {
		return ErrUnauthorized
	}
	user, err := s.accountByID(r.Context(), pending.userID)
	if err != nil {
		return err
	}
	platform, records, err := s.loadPlatformUser(r.Context(), user, origin)
	if err != nil {
		return err
	}
	if records[id] == nil {
		return ErrUnauthorized
	}
	rp, err := relyingParty(origin)
	if err != nil {
		return err
	}
	credential, err := rp.ValidateLogin(platform, data, parsed)
	if err != nil || credential.Authenticator.CloneWarning {
		return ErrUnauthorized
	}
	record, err := json.Marshal(credential)
	if err != nil {
		return err
	}
	if err := s.replaceCredential(r.Context(), user.id, origin, id, records[id], record); err != nil {
		return err
	}
	return s.issueLogin(w, r, binding, user.id, AudienceWeb)
}

func (s *Service) beginPlatform(w http.ResponseWriter, r *http.Request, purpose, origin, userID, binding string, data *webauthn.SessionData, publicKey any) error {
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	id, err := s.startProof(r.Context(), purpose, origin, userID, binding, payload)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessionID": id, "publicKey": publicKey})
	return nil
}

func (s *Service) platformProof(r *http.Request, purpose, origin, binding string) (pendingProof, webauthn.SessionData, error) {
	var data webauthn.SessionData
	pending, err := s.takeProof(r.Context(), r.URL.Query().Get("session_id"), purpose, origin, binding)
	if err != nil {
		return pendingProof{}, data, err
	}
	err = json.Unmarshal(pending.payload, &data)
	return pending, data, err
}

func (s *Service) loadPlatformUser(ctx context.Context, user account, origin string) (platformUser, map[string][]byte, error) {
	platform := platformUser{account: user}
	records := make(map[string][]byte)
	rows, err := s.db.QueryContext(ctx, `SELECT credential_id, record FROM finder_credentials
		WHERE user_id = ? AND scope = ? ORDER BY credential_id`, user.id, origin)
	if err != nil {
		return platform, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var record []byte
		if err := rows.Scan(&id, &record); err != nil {
			return platform, nil, err
		}
		var credential webauthn.Credential
		if json.Unmarshal(record, &credential) != nil || len(credential.ID) == 0 ||
			len(credential.PublicKey) == 0 || rawURL.EncodeToString(credential.ID) != id {
			continue
		}
		platform.credentials = append(platform.credentials, credential)
		records[id] = record
	}
	return platform, records, rows.Err()
}

func (s *Service) removePlatform(w http.ResponseWriter, r *http.Request, origin string) error {
	return s.removeCredential(w, r, AudienceWeb, origin)
}

// HasPlatform is used by the browser account list for the active origin.
func (s *Service) HasPlatform(ctx context.Context, userID, origin string) (bool, error) {
	if origin == nativeScope {
		return false, nil
	}
	platform, _, err := s.loadPlatformUser(ctx, account{id: userID}, origin)
	return len(platform.credentials) > 0, err
}

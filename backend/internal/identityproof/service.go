// Package identityproof verifies Finder's interactive login proofs. The caller
// owns password authentication, request rate limits and session issuance.
package identityproof

import (
	"crypto/cipher"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"time"
)

const (
	// MigrationName identifies internal/store/migrations/002_identityproof.sql.
	MigrationName = "p1_identityproof"

	AudienceWeb      = "finder-web"
	AudienceNative   = "finder-native"
	AudiencePassword = "finder-password"

	ceremonyLifetime = 5 * time.Minute
	maxProofBody     = 128 << 10
)

var (
	ErrUnauthorized = errors.New("authentication failed")
	ErrForbidden    = errors.New("request not allowed")
	ErrRateLimited  = errors.New("too many attempts")

	errMalformed = errors.New("invalid request")
	errConflict  = errors.New("credential state changed")
	errNotFound  = errors.New("credential not found")

	rawURL = base64.RawURLEncoding.Strict()
)

// Session describes a verified incoming session. ID is an opaque stable token
// digest. The zero value represents an unauthenticated request.
type Session struct {
	UserID    string
	ID        string
	Audiences []string
	IssuedAt  time.Time
}

// SessionIssue requests a new proof session. A nonempty RotateSessionID requires
// the issuer to atomically validate and revoke that session for this user and
// audience. Proof sessions are issued without the password audience.
type SessionIssue struct {
	UserID          string
	Audience        string
	RotateSessionID string
}

type Config struct {
	// Origin provides the trusted external scheme://host[:port] for the request.
	Origin func(*http.Request) (string, error)
	// CurrentUser verifies session claims and revocation. Renewal grace applies
	// only to begin/finish-login with reauth=current.
	CurrentUser func(*http.Request) (Session, error)
	// IssueSession writes the success response. It must return without writing
	// on error. Web returns 204 with cookies and native returns a bare JWT.
	IssueSession func(http.ResponseWriter, *http.Request, SessionIssue) error
	// CheckPassword receives a username and a decoded password. It verifies
	// eligibility for OTP enrollment and returns the stable decimal user ID.
	CheckPassword func(*http.Request, string, string) (string, error)
	// TOTPKey encrypts newly enrolled seeds and decrypts existing seeds.
	TOTPKey []byte
	// LegacyTOTPKey is the optional, decoded AES key for older ciphertext.
	LegacyTOTPKey []byte
	// Now defaults to time.Now.
	Now func() time.Time
}

type Service struct {
	db               *sql.DB
	config           Config
	totpCipher       cipher.AEAD
	legacyTOTPCipher cipher.AEAD
}

func New(db *sql.DB, cfg Config) (*Service, error) {
	if db == nil || cfg.Origin == nil || cfg.CurrentUser == nil ||
		cfg.IssueSession == nil || cfg.CheckPassword == nil {
		return nil, errors.New("identityproof: missing dependency")
	}
	totpCipher, err := newTOTPCipher(cfg.TOTPKey)
	if err != nil {
		return nil, err
	}
	legacyTOTPCipher, err := newTOTPCipher(cfg.LegacyTOTPKey)
	if err != nil {
		return nil, err
	}
	cfg.TOTPKey, cfg.LegacyTOTPKey = nil, nil
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{db: db, config: cfg, totpCipher: totpCipher, legacyTOTPCipher: legacyTOTPCipher}, nil
}

// Mount registers routes on the mux that receives base-relative Finder paths.
func (s *Service) Mount(mux *http.ServeMux) {
	routes := map[string]proofHandler{
		"POST /api/auth/native/begin-register":       s.nativeBeginRegister,
		"POST /api/auth/native/finish-register":      s.nativeFinishRegister,
		"POST /api/auth/native/begin-login":          s.nativeBeginLogin,
		"POST /api/auth/native/finish-login":         s.nativeFinishLogin,
		"DELETE /api/auth/native/credentials/{id}":   s.removeNative,
		"POST /api/auth/platform/begin-register":     s.platformBeginRegister,
		"POST /api/auth/platform/finish-register":    s.platformFinishRegister,
		"POST /api/auth/platform/begin-login":        s.platformBeginLogin,
		"POST /api/auth/platform/finish-login":       s.platformFinishLogin,
		"DELETE /api/auth/platform/credentials/{id}": s.removePlatform,
		"POST /api/auth/otp/generate":                s.otpGenerate,
		"POST /api/auth/otp/verify":                  s.otpVerify,
	}
	for pattern, route := range routes {
		mux.HandleFunc(pattern, s.serve(route))
	}
}

type proofHandler func(http.ResponseWriter, *http.Request, string) error

func (s *Service) serve(handler proofHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		r.Body = http.MaxBytesReader(w, r.Body, maxProofBody)
		origin, err := s.requestOrigin(r)
		if err == nil {
			err = handler(w, r, origin)
		}
		if err != nil {
			writeError(w, err)
		}
	}
}

func (s *Service) requestOrigin(r *http.Request) (string, error) {
	origin, err := s.config.Origin(r)
	if err != nil {
		return "", ErrForbidden
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") ||
		u.Hostname() == "" || origin != u.Scheme+"://"+u.Host {
		return "", ErrForbidden
	}
	origins := r.Header.Values("Origin")
	site := r.Header.Get("Sec-Fetch-Site")
	if len(origins) > 1 || (len(origins) == 1 && origins[0] != origin) ||
		site == "cross-site" || site == "same-site" {
		return "", ErrForbidden
	}
	return origin, nil
}

func (s *Service) currentSession(r *http.Request) (Session, error) {
	session, err := s.config.CurrentUser(r)
	if errors.Is(err, ErrUnauthorized) {
		return Session{}, nil
	}
	if err == nil && (session.ID == "") != (session.UserID == "") {
		return Session{}, ErrUnauthorized
	}
	return session, err
}

func (s *Service) requireSession(r *http.Request, audience string, recentPassword bool) (Session, error) {
	session, err := s.currentSession(r)
	if err != nil {
		return Session{}, err
	}
	if session.UserID == "" {
		return Session{}, ErrUnauthorized
	}
	if !slices.Contains(session.Audiences, audience) {
		return Session{}, ErrForbidden
	}
	if recentPassword {
		age := s.config.Now().Sub(session.IssuedAt)
		if !slices.Contains(session.Audiences, AudiencePassword) || age < 0 || age >= ceremonyLifetime {
			return Session{}, ErrForbidden
		}
	}
	return session, nil
}

type loginBinding struct {
	session Session
	renew   bool
}

func (s *Service) loginBinding(r *http.Request, audience string) (loginBinding, error) {
	var binding loginBinding
	if values, ok := r.URL.Query()["reauth"]; ok {
		if len(values) != 1 || values[0] != "current" {
			return binding, errMalformed
		}
		binding.renew = true
		session, err := s.requireSession(r, audience, false)
		binding.session = session
		return binding, err
	}
	session, err := s.currentSession(r)
	binding.session = session
	return binding, err
}

func (b loginBinding) key() string {
	if b.renew {
		return "renew:" + b.session.ID
	}
	return "login:" + b.session.ID
}

func (b loginBinding) checkUser(userID string) error {
	if b.renew && b.session.UserID != userID {
		return ErrForbidden
	}
	return nil
}

func (s *Service) issueLogin(w http.ResponseWriter, r *http.Request, b loginBinding, userID, audience string) error {
	if err := b.checkUser(userID); err != nil {
		return err
	}
	issue := SessionIssue{UserID: userID, Audience: audience}
	if b.renew {
		issue.RotateSessionID = b.session.ID
	}
	return s.config.IssueSession(w, r, issue)
}

func readJSON(r *http.Request, dst any) error {
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		return errMalformed
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return errMalformed
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, err error) {
	status, message := http.StatusInternalServerError, "Authentication service failed"
	switch {
	case errors.Is(err, errMalformed):
		status, message = http.StatusBadRequest, errMalformed.Error()
	case errors.Is(err, ErrTOTPNotConfigured):
		status, message = http.StatusUnauthorized, ErrTOTPNotConfigured.Error()
	case errors.Is(err, ErrTOTPInvalid):
		status, message = http.StatusUnauthorized, ErrTOTPInvalid.Error()
	case errors.Is(err, ErrUnauthorized):
		status, message = http.StatusUnauthorized, ErrUnauthorized.Error()
	case errors.Is(err, ErrForbidden):
		status, message = http.StatusForbidden, ErrForbidden.Error()
	case errors.Is(err, errNotFound):
		status, message = http.StatusNotFound, errNotFound.Error()
	case errors.Is(err, errConflict):
		status, message = http.StatusConflict, errConflict.Error()
	case errors.Is(err, ErrRateLimited):
		status, message = http.StatusTooManyRequests, ErrRateLimited.Error()
	}
	writeJSON(w, status, map[string]string{"message": message})
}

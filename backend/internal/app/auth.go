package app

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"finder.local/backend/internal/identityproof"
	"finder.local/backend/internal/store"
	"golang.org/x/crypto/bcrypt"
)

// A bcrypt hash of a public dummy input keeps unknown-account checks on the
// same password verification path without adding a startup hash operation.
const dummyPasswordHash = "$2a$10$7qYHgUG2zlY/dG/M7ld8V.HQ0WOcMjwn3ud92AavITZH9N4cHCta2"

var errChangeRequired = errors.New("password change required")

func (a *App) reservePassword(r *http.Request, username string) (func(), bool) {
	now := a.clock()
	ip, account := "password-ip:"+a.clientIP(r), "password-user:"+username
	if !a.limiter.allow(ip, 25, time.Minute, now) {
		return nil, false
	}
	if !a.limiter.allow(account, 12, time.Minute, now) {
		a.limiter.release(ip, now)
		return nil, false
	}
	return func() {
		a.limiter.release(ip, now)
		a.limiter.release(account, now)
	}, true
}

func (a *App) comparePassword(hash, password string) error {
	if password == "" || len(password) > 72 {
		return errUnauthorized
	}
	select {
	case a.passwordSlots <- struct{}{}:
		defer func() { <-a.passwordSlots }()
	default:
		return errRateLimit
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)); err != nil {
		return errUnauthorized
	}
	return nil
}

func (a *App) checkPassword(r *http.Request, username, password string) (user, func(), error) {
	if !validateUsername(username) || password == "" || len(password) > 72 {
		return user{}, nil, errUnauthorized
	}
	release, allowed := a.reservePassword(r, username)
	if !allowed {
		return user{}, nil, errRateLimit
	}
	u, err := scanUser(a.db.Reader.QueryRowContext(r.Context(), "SELECT "+userColumns+" FROM users u WHERE username=?", username))
	if errors.Is(err, sql.ErrNoRows) {
		if err := a.comparePassword(dummyPasswordHash, password); errors.Is(err, errRateLimit) {
			release()
			return user{}, nil, err
		}
		return user{}, nil, errUnauthorized
	}
	if err != nil {
		release()
		return user{}, nil, err
	}
	err = a.comparePassword(u.PasswordHash, password)
	if errors.Is(err, errRateLimit) {
		release()
	}
	return u, release, err
}

func (a *App) requireAdmin(w http.ResponseWriter, r *http.Request, confirm bool) (session, bool) {
	s, ok := a.requireSession(w, r)
	if !ok {
		return session{}, false
	}
	if !s.User.Admin {
		a.failure(w, errForbidden)
		return session{}, false
	}
	if confirm && s.User.PasswordHash != "" {
		password, err := headerPassword(r)
		if err != nil {
			a.failure(w, errUnauthorized)
			return session{}, false
		}
		release, allowed := a.reservePassword(r, s.User.Username)
		if !allowed {
			a.failure(w, errRateLimit)
			return session{}, false
		}
		err = a.comparePassword(s.User.PasswordHash, password)
		if err == nil || errors.Is(err, errRateLimit) {
			release()
		}
		if err != nil {
			a.failure(w, err)
			return session{}, false
		}
	}
	return s, true
}

func (a *App) passwordLogin(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	var aud string
	switch query.Get("session") {
	case "":
	case "finder-web":
		aud = webAudience
	case "native":
		aud = nativeAudience
	default:
		fail(w, http.StatusBadRequest, "invalid session type")
		return
	}
	password, err := headerPassword(r)
	if err != nil || !validateUsername(query.Get("username")) {
		fail(w, http.StatusBadRequest, "invalid login request")
		return
	}
	u, release, err := a.checkPassword(r, query.Get("username"), password)
	if err != nil {
		a.failure(w, err)
		return
	}
	change := r.URL.Path == "/api/auth/password/change-required"
	if !change && u.ChangeRequired {
		release()
		fail(w, http.StatusUnauthorized, errChangeRequired.Error())
		return
	}
	if change && !u.ChangeRequired {
		release()
		a.failure(w, errForbidden)
		return
	}
	err = a.proof.VerifyTOTP(r.Context(), u.UserID, r.Header.Get("X-Secret"))
	switch {
	case err == nil:
		release()
	case errors.Is(err, identityproof.ErrTOTPNotConfigured):
		release()
		if u.RequireTOTP {
			fail(w, http.StatusUnauthorized, err.Error())
			return
		}
	case errors.Is(err, identityproof.ErrTOTPInvalid):
		fail(w, http.StatusUnauthorized, err.Error())
		return
	default:
		release()
		a.failure(w, err)
		return
	}
	var newHash string
	if change {
		var input struct {
			Password        string `json:"password"`
			PasswordConfirm string `json:"passwordConfirm"`
		}
		if !readJSON(w, r, &input) {
			return
		}
		if input.Password != input.PasswordConfirm || input.Password == password || input.Password == "" || len(input.Password) > 72 {
			fail(w, http.StatusBadRequest, "new passwords must match and differ from the current password")
			return
		}
		select {
		case a.passwordSlots <- struct{}{}:
			newHash, err = hashPassword(input.Password)
			<-a.passwordSlots
		default:
			err = errRateLimit
		}
		if err != nil {
			a.failure(w, err)
			return
		}
	}
	s, err := a.issuePassword(r.Context(), u, aud, newHash)
	if err != nil {
		a.failure(w, err)
		return
	}
	a.writeIssued(w, r, s)
}

func (a *App) issuePassword(ctx context.Context, u user, aud, newHash string) (session, error) {
	var s session
	err := store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		var current int
		err := tx.QueryRowContext(ctx, "SELECT 1 FROM users WHERE id=? AND auth_version=? AND user_data=?",
			u.UserID, u.AuthVersion, u.UserData).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return errUnauthorized
		}
		if err != nil {
			return err
		}
		if newHash != "" {
			if _, err := tx.ExecContext(ctx, "UPDATE users SET password_hash=?,auth_version=auth_version+1,change_required=0 WHERE id=?", newHash, u.UserID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id=?", u.UserID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM finder_identity_challenges WHERE user_id=?", u.UserID); err != nil {
				return err
			}
		}
		s, err = a.mint(ctx, tx, u.UserID, aud, true, session{})
		return err
	})
	return s, err
}

func (a *App) proofCurrentUser(r *http.Request) (identityproof.Session, error) {
	var grace time.Duration
	reauth := r.URL.Query()["reauth"]
	if r.Method == http.MethodPost && len(reauth) == 1 && reauth[0] == "current" {
		switch r.URL.Path {
		case "/api/auth/native/begin-login", "/api/auth/native/finish-login",
			"/api/auth/platform/begin-login", "/api/auth/platform/finish-login":
			grace = bearerGrace
		}
	}
	s, err := a.requestSession(r, grace)
	if errors.Is(err, errUnauthorized) {
		return identityproof.Session{}, nil
	}
	if err != nil {
		return identityproof.Session{}, err
	}
	return identityproof.Session{
		UserID: s.User.UserID, ID: s.Digest, Audiences: s.Claims.Audience,
		IssuedAt: time.Unix(s.Claims.Issued, 0),
	}, nil
}

func (a *App) proofIssueSession(w http.ResponseWriter, r *http.Request, req identityproof.SessionIssue) error {
	ctx := r.Context()
	var rotate session
	if req.RotateSessionID != "" {
		current, err := a.requestSession(r, bearerGrace)
		switch {
		case errors.Is(err, errUnauthorized):
			return identityproof.ErrUnauthorized
		case err != nil:
			return err
		case current.Digest != req.RotateSessionID:
			return identityproof.ErrUnauthorized
		}
		rotate = current
	}
	var s session
	err := store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		var required bool
		if err := tx.QueryRowContext(ctx, "SELECT change_required FROM users WHERE id=?", req.UserID).Scan(&required); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return errUnauthorized
			}
			return err
		}
		if required {
			return errUnauthorized
		}
		var err error
		s, err = a.mint(ctx, tx, req.UserID, req.Audience, false, rotate)
		return err
	})
	if errors.Is(err, errUnauthorized) {
		return identityproof.ErrUnauthorized
	}
	if err != nil {
		return err
	}
	a.writeIssued(w, r, s)
	return nil
}

func (a *App) proofCheckPassword(r *http.Request, name, password string) (string, error) {
	u, release, err := a.checkPassword(r, name, password)
	switch {
	case err == nil:
		release()
		return u.UserID, nil
	case errors.Is(err, errUnauthorized):
		return "", identityproof.ErrUnauthorized
	case errors.Is(err, errRateLimit):
		return "", identityproof.ErrRateLimited
	default:
		return "", err
	}
}

func webAuthnOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := u.Hostname()
	addr := net.ParseIP(host)
	return u.Scheme == "https" || host == "localhost" || strings.HasSuffix(host, ".localhost") || addr != nil && addr.IsLoopback()
}

package web

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/golang-jwt/jwt/v4"
	"github.com/gtsteffaniak/filebrowser/backend/internal/auth"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

var errVerification = errors.New("verification failed or expired")
var finderEncoding = base64.RawURLEncoding

func registerFinderAuthRoutes(api *http.ServeMux) {
	// The saved target cookie is itself the credential. It may still be valid
	// when the active account has expired or has been explicitly signed out.
	api.HandleFunc("GET /auth/accounts", withoutUser(withRateLimitChain(AuthRateLimitModerate, finderBrowserAccounts)))
	api.HandleFunc("POST /auth/accounts/switch", withoutUser(withRateLimitChain(AuthRateLimitModerate, switchFinderAccount)))
	for _, route := range []struct {
		path      string
		protected bool
		handler   handleFunc
	}{
		{"POST /auth/native/begin-register", true, nativeBeginRegister},
		{"POST /auth/native/finish-register", true, nativeFinishRegister},
		{"POST /auth/native/begin-login", false, nativeBeginLogin},
		{"POST /auth/native/finish-login", false, nativeFinishLogin},
		{"DELETE /auth/native/credentials/{id}", true, nativeRemove},
		{"POST /auth/platform/begin-register", true, platformBeginRegister},
		{"POST /auth/platform/finish-register", true, platformFinishRegister},
		{"POST /auth/platform/begin-login", false, platformBeginLogin},
		{"POST /auth/platform/finish-login", false, platformFinishLogin},
		{"DELETE /auth/platform/credentials/{id}", true, platformRemove},
	} {
		if route.protected {
			api.HandleFunc(route.path, withUser(withRateLimitChain(AuthRateLimitAuthenticated, route.handler)))
		} else {
			api.HandleFunc(route.path, withoutUser(withRateLimitChain(AuthRateLimitCredential, interactiveLogin(route.handler))))
		}
	}
}

// Registration is bound to one recently password-authenticated session. Login
// is bound to a user and can complete independently of a prior session.
type finderCeremony struct {
	purpose      string
	owner        uint64
	binding      [32]byte
	expires      time.Time
	origin       string
	webSession   *webauthn.SessionData
	nativeKey    []byte
	credentialID string
	challenge    []byte
}

const ceremonyLifetime = 5 * time.Minute

var finderCeremonies sync.Map

func saveCeremony(c finderCeremony) string {
	id := rand.Text()
	c.expires = time.Now().Add(ceremonyLifetime)
	finderCeremonies.Store(id, c)
	time.AfterFunc(ceremonyLifetime, func() { finderCeremonies.Delete(id) })
	return id
}

func takeCeremony(id, purpose string) (finderCeremony, bool) {
	value, ok := finderCeremonies.LoadAndDelete(id)
	if !ok {
		return finderCeremony{}, false
	}
	c, valid := value.(finderCeremony)
	return c, valid && c.purpose == purpose && time.Now().Before(c.expires)
}

func eligibleForBiometric(u *users.User) bool {
	return settings.Config.Auth.Methods.PasswordAuth.Enabled && !settings.Config.Auth.Methods.NoAuth && u != nil && u.LoginMethod == users.LoginMethodPassword && !u.RequirePasswordChange &&
		(!settings.Config.Auth.Methods.PasswordAuth.EnforcedOtp || u.TOTPSecret != "") &&
		(!u.HasPasskeyMFA() || u.TOTPSecret != "")
}

func finderSessionAllowed(d *Context, audience string, freshPassword bool) bool {
	if !eligibleForBiometric(d.User) || d.Token == "" {
		return false
	}
	var claims jwt.RegisteredClaims
	t, err := jwt.ParseWithClaims(d.Token, &claims, auth.JWTSigningKeyFunc())
	if err != nil || !t.Valid || !claims.VerifyAudience(audience, true) {
		return false
	}
	return !freshPassword || (claims.VerifyAudience(finderPasswordAudience, true) && claims.IssuedAt != nil && time.Since(claims.IssuedAt.Time) < ceremonyLifetime)
}

func (c finderCeremony) matchesSession(d *Context) bool {
	return c.owner == d.User.ID && c.binding == sha256.Sum256([]byte(d.Token))
}

func readFinderAuthBody(w http.ResponseWriter, r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(v)
}

// Ordinary login is independent of an old session. Explicit early reauthentication
// requires the current session on both legs and binds the proof to that token.
func interactiveLogin(next handleFunc) handleFunc {
	return func(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
		if r.URL.Query().Get("reauth") == "current" {
			return withUserHelper(next)(w, r, d)
		}
		return next(w, r, d)
	}
}

func beginLoginBinding(d *Context, owner uint64, audience string) ([32]byte, bool) {
	if d.Token == "" {
		return [32]byte{}, true
	}
	return sha256.Sum256([]byte(d.Token)), finderSessionAllowed(d, audience, false) && d.User.ID == owner
}

func (c finderCeremony) matchesLogin(d *Context) bool {
	if d.Token == "" {
		return c.binding == [32]byte{}
	}
	return d.User != nil && c.matchesSession(d)
}

// Modified by Web Finder contributors in 2026 from FileBrowser Quantum v2.1.0-stable.

package web

import (
	"fmt"
	"net/http"

	"github.com/golang-jwt/jwt/v4"
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/internal/auth"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
	"github.com/gtsteffaniak/filebrowser/backend/internal/logger"
)

const nativeSessionAudience = "finder-native"
const finderWebAudience = "finder-web"
const finderPasswordAudience = "finder-password"

func wantsFinderWebSession(r *http.Request) bool {
	return r.URL.Query().Get("session") == finderWebAudience
}

func fixedFinderSession(t *users.AuthToken) bool {
	return t.VerifyAudience(nativeSessionAudience, true) || t.VerifyAudience(finderWebAudience, true)
}

const nativeSessionLifetime = 14 * 24 * time.Hour

func wantsNativeSession(r *http.Request) bool { return r.URL.Query().Get("session") == "native" }

// mintAndRegisterSessionToken creates a minimal session JWT and registers its hash for auth lookup.
func mintAndRegisterSessionToken(user *users.User) (string, error) {
	return registerSession(user, time.Hour*time.Duration(settings.Config.Auth.TokenExpirationHours), nil)
}

func registerSession(user *users.User, lifetime time.Duration, audience jwt.ClaimStrings) (string, error) {
	return registerEligibleSession(user, lifetime, audience, nil)
}

func registerEligibleSession(user *users.User, lifetime time.Duration, audience jwt.ClaimStrings, eligible func(*users.User) bool) (string, error) {
	if user == nil || user.ID == 0 {
		return "", fmt.Errorf("invalid user for session token")
	}
	tokenString, err := auth.MakeSignedSessionToken(user, lifetime, audience)
	if err != nil {
		return "", err
	}
	if err := state.RegisterSessionTokenIf(tokenString, user.ID, eligible); err != nil {
		return "", err
	}
	return tokenString, nil
}

// replaceSessionToken mints and registers the replacement before retiring the
// prior token. If minting or registration fails the current session is left
// untouched. The prior token is retired with a grace window (not revoked
// immediately) so requests already in flight with the old cookie stay valid.
func replaceSessionToken(oldToken string, user *users.User) (string, error) {
	newToken, err := mintAndRegisterSessionToken(user)
	if err != nil {
		return "", err
	}
	if oldToken == "" || oldToken == newToken {
		return newToken, nil
	}
	if err := state.RetireSessionToken(oldToken); err != nil {
		if cleanupErr := state.RemoveApiToken(newToken); cleanupErr != nil {
			logger.Errorf("failed to roll back replacement session token: %v", cleanupErr)
		}
		return "", err
	}
	return newToken, nil
}

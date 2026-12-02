package web

import (
	"crypto/sha256"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/gtsteffaniak/filebrowser/backend/internal/activity"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

// Each request gets an immutable relying party. Never append a request Origin
// to shared global configuration. A self-hosted default uses the exact host
// and port and scopes credentials to that origin.
func platformRP(r *http.Request) (*webauthn.WebAuthn, string, error) {
	origin := webAuthnRequestOrigin(r)
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Hostname() == "" || u.Path != "" || r.Header.Get("Origin") != origin {
		return nil, "", errVerification
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || ip.IsLoopback())) {
		return nil, "", errVerification
	}
	cfg := settings.Config.Auth.Methods.PasskeyAuth
	origins := cfg.RPOrigins
	if len(origins) == 0 && settings.Config.Http.ExternalUrl != "" {
		external, parseErr := url.Parse(settings.Config.Http.ExternalUrl)
		if parseErr != nil {
			return nil, "", errVerification
		}
		origins = []string{external.Scheme + "://" + external.Host}
	}
	if len(origins) > 0 && !slices.Contains(origins, origin) {
		return nil, "", errVerification
	}
	rpID := u.Hostname()
	if cfg.RPID != "" {
		if rpID != cfg.RPID && (len(origins) == 0 || !strings.HasSuffix(rpID, "."+cfg.RPID)) {
			return nil, "", errVerification
		}
		rpID = cfg.RPID
	}
	wa, err := webauthn.New(&webauthn.Config{RPID: rpID, RPDisplayName: "Finder", RPOrigins: []string{origin}, AttestationPreference: protocol.PreferNoAttestation, AuthenticatorSelection: protocol.AuthenticatorSelection{
		AuthenticatorAttachment: protocol.Platform, UserVerification: protocol.VerificationRequired, ResidentKey: protocol.ResidentKeyRequirementPreferred,
	}})
	return wa, origin, err
}

type platformUser struct {
	*users.User
	credentials []webauthn.Credential
	records     map[string][]byte
}

func (u platformUser) WebAuthnCredentials() []webauthn.Credential { return u.credentials }

func loadPlatformUser(user *users.User, origin string) (platformUser, error) {
	u := platformUser{User: user}
	records, err := state.FinderCredentials(user.ID, origin)
	if err != nil {
		return u, err
	}
	u.records = records
	for _, b := range records {
		var credential webauthn.Credential
		if err = json.Unmarshal(b, &credential); err != nil {
			return u, err
		}
		u.credentials = append(u.credentials, credential)
	}
	return u, nil
}

func platformBeginRegister(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	if !finderSessionAllowed(d, finderWebAudience, true) || r.URL.Query().Get("username") != d.User.Username {
		return 403, errVerification
	}
	wa, origin, err := platformRP(r)
	if err != nil {
		return 403, errVerification
	}
	u, err := loadPlatformUser(d.User, origin)
	if err != nil {
		return 500, err
	}
	var exclude []protocol.CredentialDescriptor
	for _, cred := range u.credentials {
		exclude = append(exclude, cred.Descriptor())
	}
	creation, session, err := wa.BeginRegistration(u, webauthn.WithExclusions(exclude))
	if err != nil {
		return 500, err
	}
	id := saveCeremony(finderCeremony{purpose: "platform-register", owner: u.ID, origin: origin, webSession: session, binding: sha256.Sum256([]byte(d.Token))})
	w.Header().Set("Cache-Control", "no-store")
	return RenderJSON(w, r, map[string]any{"sessionID": id, "publicKey": creation.Response})
}

func platformFinishRegister(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	if !finderSessionAllowed(d, finderWebAudience, true) {
		return 403, errVerification
	}
	c, ok := takeCeremony(r.URL.Query().Get("session_id"), "platform-register")
	wa, origin, err := platformRP(r)
	if !ok || err != nil || origin != c.origin || !c.matchesSession(d) {
		return 403, errVerification
	}
	u, err := loadPlatformUser(d.User, origin)
	if err != nil {
		return 500, err
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	cred, err := wa.FinishRegistration(u, *c.webSession, r)
	if err != nil || !cred.Flags.UserVerified || cred.Authenticator.Attachment == protocol.CrossPlatform {
		return 403, errVerification
	}
	encoded, err := json.Marshal(cred)
	if err != nil {
		return 500, err
	}
	id := finderEncoding.EncodeToString(cred.ID)
	if err = state.AddFinderCredential(u.ID, origin, id, encoded); err != nil {
		return 409, err
	}
	return RenderJSON(w, r, map[string]string{"credentialID": id})
}

func platformBeginLogin(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	wa, origin, err := platformRP(r)
	if err != nil {
		return 403, errVerification
	}
	user, err := state.GetUserByUsername(r.URL.Query().Get("username"))
	if err != nil || !eligibleForBiometric(&user) {
		return 403, errVerification
	}
	u, err := loadPlatformUser(&user, origin)
	if err != nil {
		return 500, err
	}
	if len(u.credentials) == 0 {
		return 403, errVerification
	}
	assertion, session, err := wa.BeginLogin(u, webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return 500, err
	}
	binding, allowed := beginLoginBinding(d, u.ID, finderWebAudience)
	if !allowed {
		return 403, errVerification
	}
	id := saveCeremony(finderCeremony{purpose: "platform-login", binding: binding, owner: u.ID, origin: origin, webSession: session})
	w.Header().Set("Cache-Control", "no-store")
	return RenderJSON(w, r, map[string]any{"sessionID": id, "publicKey": assertion.Response})
}

func platformFinishLogin(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	c, ok := takeCeremony(r.URL.Query().Get("session_id"), "platform-login")
	wa, origin, err := platformRP(r)
	if !ok || !c.matchesLogin(d) || err != nil || origin != c.origin {
		return 403, errVerification
	}
	user, err := state.GetUserByID(c.owner)
	if err != nil || !eligibleForBiometric(&user) {
		return 403, errVerification
	}
	u, err := loadPlatformUser(&user, origin)
	if err != nil {
		return 500, err
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	cred, err := wa.FinishLogin(u, *c.webSession, r)
	if err != nil || !cred.Flags.UserVerified || cred.Authenticator.CloneWarning {
		return 403, errVerification
	}
	record, err := json.Marshal(cred)
	if err != nil {
		return 500, err
	}
	id := finderEncoding.EncodeToString(cred.ID)
	if err = state.AdvanceFinderCredential(u.ID, origin, id, u.records[id], record); err != nil {
		return 403, errVerification
	}
	status, err := issueFinderSession(w, r, &user, finderWebAudience, false, d.Token)
	if err == nil {
		activity.RecordLogin(r, &user)
	}
	return status, err
}

func platformRemove(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	if !finderSessionAllowed(d, finderWebAudience, false) {
		return 403, errVerification
	}
	_, origin, err := platformRP(r)
	if err != nil {
		return 403, errVerification
	}
	if err = state.RemoveFinderCredential(d.User.ID, origin, r.PathValue("id")); err != nil {
		return 500, err
	}
	return 204, nil
}

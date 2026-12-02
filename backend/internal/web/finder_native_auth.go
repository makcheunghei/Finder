package web

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"net/http"

	"github.com/gtsteffaniak/filebrowser/backend/internal/activity"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
)

type nativeProof struct {
	SessionID string `json:"sessionID"`
	Signature string `json:"signature"`
}

func nativeChallenge(w http.ResponseWriter, r *http.Request, c finderCeremony) (int, error) {
	c.challenge = make([]byte, 32)
	rand.Read(c.challenge)
	w.Header().Set("Cache-Control", "no-store")
	return RenderJSON(w, r, map[string]string{"sessionID": saveCeremony(c), "challenge": finderEncoding.EncodeToString(c.challenge)})
}

func nativeBeginRegister(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	if !finderSessionAllowed(d, nativeSessionAudience, true) {
		return 403, errVerification
	}
	var body struct{ PublicKey string }
	if err := readFinderAuthBody(w, r, &body); err != nil {
		return 400, errVerification
	}
	key, err := finderEncoding.DecodeString(body.PublicKey)
	if err != nil {
		return 400, errVerification
	}
	if _, err = ecdsa.ParseUncompressedPublicKey(elliptic.P256(), key); err != nil {
		return 400, errVerification
	}
	digest := sha256.Sum256(key)
	return nativeChallenge(w, r, finderCeremony{purpose: "native-register", owner: d.User.ID, binding: sha256.Sum256([]byte(d.Token)), nativeKey: key, credentialID: finderEncoding.EncodeToString(digest[:])})
}

func verifiedNativeProof(w http.ResponseWriter, r *http.Request, purpose string) (finderCeremony, bool) {
	var proof nativeProof
	if err := readFinderAuthBody(w, r, &proof); err != nil {
		return finderCeremony{}, false
	}
	c, ok := takeCeremony(proof.SessionID, purpose)
	if !ok {
		return c, false
	}
	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), c.nativeKey)
	if err != nil {
		return c, false
	}
	signature, err := finderEncoding.DecodeString(proof.Signature)
	hash := sha256.Sum256(c.challenge)
	return c, err == nil && ecdsa.VerifyASN1(key, hash[:], signature)
}

func nativeFinishRegister(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	if !finderSessionAllowed(d, nativeSessionAudience, true) {
		return 403, errVerification
	}
	c, ok := verifiedNativeProof(w, r, "native-register")
	if !ok || !c.matchesSession(d) {
		return 403, errVerification
	}
	if err := state.AddFinderCredential(c.owner, "native", c.credentialID, c.nativeKey); err != nil {
		return 409, err
	}
	return RenderJSON(w, r, map[string]string{"credentialID": c.credentialID})
}

func nativeBeginLogin(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	var body struct{ Username, CredentialID string }
	if err := readFinderAuthBody(w, r, &body); err != nil {
		return 400, errVerification
	}
	user, err := state.GetUserByUsername(body.Username)
	if err != nil || !eligibleForBiometric(&user) {
		return 403, errVerification
	}
	records, err := state.FinderCredentials(user.ID, "native")
	if err != nil {
		return 500, err
	}
	key, ok := records[body.CredentialID]
	if !ok {
		return 403, errVerification
	}
	binding, allowed := beginLoginBinding(d, user.ID, nativeSessionAudience)
	if !allowed {
		return 403, errVerification
	}
	return nativeChallenge(w, r, finderCeremony{purpose: "native-login", binding: binding, owner: user.ID, credentialID: body.CredentialID, nativeKey: key})
}

func nativeFinishLogin(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	c, ok := verifiedNativeProof(w, r, "native-login")
	if !ok || !c.matchesLogin(d) {
		return 403, errVerification
	}
	user, err := state.GetUserByID(c.owner)
	if err != nil || !eligibleForBiometric(&user) {
		return 403, errVerification
	}
	records, err := state.FinderCredentials(c.owner, "native")
	if err != nil {
		return 500, err
	}
	if !bytes.Equal(records[c.credentialID], c.nativeKey) {
		return 403, errVerification
	}
	status, err := issueFinderSession(w, r, &user, nativeSessionAudience, false, d.Token)
	if err == nil {
		activity.RecordLogin(r, &user)
	}
	return status, err
}

func nativeRemove(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	if !finderSessionAllowed(d, nativeSessionAudience, false) {
		return 403, errVerification
	}
	if err := state.RemoveFinderCredential(d.User.ID, "native", r.PathValue("id")); err != nil {
		return 500, err
	}
	return 204, nil
}

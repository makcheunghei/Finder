package app

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"finder.local/backend/internal/source"
)

const previewTokenLifetime = 5 * time.Minute

const (
	privatePreviewPurpose = "private-view"
	publicPreviewPurpose  = "public-view"
	shareCookiePurpose    = "share-session"
)

type previewClaims struct {
	Source     string `json:"s"`
	Root       string `json:"r"`
	Session    string `json:"u"`
	Path       string `json:"p,omitempty"`
	Generation string `json:"g,omitempty"`
	Expires    int64  `json:"e"`
}

type previewTokenResponse struct {
	ViewToken string `json:"viewToken"`
	ExpiresAt int64  `json:"expiresAt"`
}

func (a *App) sealPreview(purpose string, claims any) (string, error) {
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	aead, err := a.previewAEAD(purpose)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(aead.Seal(nil, nil, payload, nil)), nil
}

func (a *App) previewAEAD(purpose string) (cipher.AEAD, error) {
	mac := hmac.New(sha256.New, a.key)
	mac.Write([]byte("finder/preview/" + purpose))
	block, err := aes.NewCipher(mac.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (a *App) openPreview(purpose, token string, dst any) bool {
	if len(token) == 0 || len(token) > 16384 {
		return false
	}
	box, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil {
		return false
	}
	aead, err := a.previewAEAD(purpose)
	if err != nil {
		return false
	}
	// Keep canonical source paths and identities opaque to share recipients.
	payload, err := aead.Open(nil, nil, box, nil)
	return err == nil && json.Unmarshal(payload, dst) == nil
}

// issueBrowseViewToken binds the listing's token to this exact file generation.
func (a *App) issueBrowseViewToken(s session, sourceName, canonical string, meta source.Metadata) (string, error) {
	return a.sealPreview(privatePreviewPurpose, previewClaims{
		Source: sourceName, Root: canonical, Session: s.Digest, Path: canonical,
		Generation: previewGeneration(meta), Expires: a.clock().Add(previewTokenLifetime).Unix(),
	})
}

func (a *App) previewIssueView(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	sourceName := r.URL.Query().Get("source")
	if sourceName == "" {
		fail(w, http.StatusBadRequest, "source is required")
		return
	}
	acl, err := a.policy.Snapshot(r.Context(), s.User.Principal)
	if err != nil {
		a.failure(w, err)
		return
	}
	scope, ok := acl.Scope(sourceName)
	if !ok || !scope.Permissions.View {
		a.failure(w, errForbidden)
		return
	}
	a.writePreviewToken(w, privatePreviewPurpose, previewClaims{
		Source: sourceName, Root: scope.Path, Session: s.Digest,
		Expires: a.clock().Add(previewTokenLifetime).Unix(),
	})
}

func (a *App) writePreviewToken(w http.ResponseWriter, purpose string, claims previewClaims) {
	token, err := a.sealPreview(purpose, claims)
	if err != nil {
		a.failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, previewTokenResponse{ViewToken: token, ExpiresAt: claims.Expires})
}

func (a *App) readPreviewToken(r *http.Request, purpose, sourceName, binding string) (previewClaims, error) {
	var claims previewClaims
	if !a.openPreview(purpose, r.URL.Query().Get("viewToken"), &claims) ||
		claims.Expires <= a.clock().Unix() || claims.Source != sourceName || claims.Session != binding {
		return previewClaims{}, errForbidden
	}
	return claims, nil
}

func previewContains(root, target string) bool {
	return root == "/" || target == root || strings.HasPrefix(target, root+"/")
}

func previewGeneration(meta source.Metadata) string {
	// Birth time and inode distinguish a replacement with restored mtime and
	// size. ctime also sees in-place edits and metadata changes.
	return strings.Join([]string{
		strconv.FormatUint(meta.Identity.Device, 10),
		strconv.FormatUint(meta.Identity.Inode, 10),
		meta.Identity.BirthTime.Format(time.RFC3339Nano),
		strconv.FormatUint(meta.Identity.Generation, 10),
		strconv.FormatInt(meta.Size, 10),
		meta.Modified.Format(time.RFC3339Nano),
		meta.Changed.Format(time.RFC3339Nano),
	}, "|")
}

func checkPreviewTarget(target *readTarget, claims previewClaims) error {
	if !previewContains(claims.Root, target.Path) {
		return errForbidden
	}
	// Scope-wide tokens authorize the current scope. Only a token issued for
	// one file carries a generation that must match at redemption.
	if claims.Path != "" && (target.Path != claims.Path || claims.Generation != previewGeneration(target.Metadata)) {
		return errForbidden
	}
	return nil
}

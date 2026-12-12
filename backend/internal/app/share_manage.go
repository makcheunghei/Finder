package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/store"
)

const (
	defaultUploadShareLifetime = 24 * time.Hour
	maxUploadShareLifetime     = 7 * defaultUploadShareLifetime
)

var errShareOptions = errors.New("invalid share settings")

// The Web adapter checks a browser session. P4 can check a grant in the
// same write transaction without moving ownership checks out of this service.
type shareAuthority func(context.Context, *sql.Tx) (policy.Principal, error)

type sharePatch struct {
	Source, Path                     *string
	Password                         *string
	ExpiresIn                        *time.Duration
	MaxUploadSize, MaxDownloads      *int64
	AllowUpload, UploadOnly          *bool
	DisableDownload, DisableFileView *bool
}

type shareRecord struct {
	Hash, Source, Path           string
	Expires                      int64
	MaxUploadSize, MaxDownloads  int64
	AllowUpload, UploadOnly      bool
	DisableDownload, DisableView bool
	Version                      int64
}

func (a *App) mountShareWrites(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/share", a.postShare)
	mux.HandleFunc("POST /public/api/resources", a.postPublicUpload)
}

func (a *App) postShare(w http.ResponseWriter, r *http.Request) {
	session, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	var request struct {
		Source            *string `json:"source"`
		Path              *string `json:"path"`
		ShareType         string  `json:"shareType"`
		Password          *string `json:"password"`
		MaxUploadSize     *int64  `json:"maxUploadSize"`
		DisableDownload   *bool   `json:"disableDownload"`
		DisableFileViewer *bool   `json:"disableFileViewer"`
	}
	if !readJSON(w, r, &request) {
		return
	}
	if request.Source == nil || request.Path == nil {
		fail(w, http.StatusBadRequest, "source and path are required")
		return
	}
	if request.ShareType != "normal" && request.ShareType != "upload" {
		fail(w, http.StatusBadRequest, "invalid share type")
		return
	}
	origin, err := a.origin(r)
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid host")
		return
	}
	upload := request.ShareType == "upload"
	record, err := a.createShare(r.Context(), func(ctx context.Context, tx *sql.Tx) (policy.Principal, error) {
		return session.User.Principal, a.guardSession(ctx, tx, session)
	}, sharePatch{
		Source: request.Source, Path: request.Path, Password: request.Password,
		AllowUpload: &upload, UploadOnly: &upload, MaxUploadSize: request.MaxUploadSize,
		DisableDownload: request.DisableDownload, DisableFileView: request.DisableFileViewer,
	})
	if err != nil {
		if errors.Is(err, errShareOptions) || errors.Is(err, policy.ErrInvalidPath) {
			fail(w, http.StatusBadRequest, err.Error())
		} else {
			writePublicUploadError(a, w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Hash string `json:"hash"`
		URL  string `json:"shareURL"`
	}{record.Hash, origin + a.cfg.BaseURL + "public/share/" + url.PathEscape(record.Hash) + "/"})
}

func (a *App) createShare(ctx context.Context, auth shareAuthority, patch sharePatch) (shareRecord, error) {
	if patch.Source == nil || patch.Path == nil {
		return shareRecord{}, errShareOptions
	}
	id, err := newShareKey()
	if err != nil {
		return shareRecord{}, err
	}
	return a.saveShare(ctx, auth, id, patch, true)
}

func (a *App) updateShare(ctx context.Context, auth shareAuthority, id string, patch sharePatch) (shareRecord, error) {
	return a.saveShare(ctx, auth, id, patch, false)
}

func (a *App) saveShare(ctx context.Context, auth shareAuthority, id string, patch sharePatch, create bool) (shareRecord, error) {
	if !validPreviewShareHash(id) {
		return shareRecord{}, errNotFound
	}
	hash, err := a.sharePasswordHash(ctx, patch.Password)
	if err != nil {
		return shareRecord{}, err
	}
	var result shareRecord
	err = store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		who, err := auth(ctx, tx)
		if err != nil {
			return err
		}
		who, err = checkedShareOwner(ctx, tx, who.UserID)
		if err != nil {
			return err
		}
		link := previewShare{hash: id, owner: who, settingsJSON: "{}", version: 1}
		if !create {
			link, err = a.readPreviewShare(ctx, tx, id)
			if err != nil {
				return err
			}
			if link.owner.UserID != who.UserID {
				return errNotFound
			}
		}
		acl, err := a.policy.Snapshot(ctx, who)
		if err != nil {
			return err
		}
		settings, expires, err := shareSettingsPatch(link, patch, a.clock())
		if err != nil {
			return err
		}
		required := policy.View
		if settings.AllowUpload {
			required |= policy.Create
		}
		if err := a.applySharePath(acl, &link, patch, &settings, required); err != nil {
			return err
		}
		serialized, err := mergeShareSettings(link.settingsJSON, settings)
		if err != nil {
			return err
		}
		if hash != nil {
			link.passwordHash = *hash
		}
		if create {
			_, err = tx.ExecContext(ctx, `
INSERT INTO shares(hash,user_id,source,path,expire,password_hash,share_settings)
VALUES(?,?,?,?,?,nullif(?,''),?)`, id, who.UserID, link.source, link.root, expires, link.passwordHash, serialized)
		} else {
			_, err = tx.ExecContext(ctx, `
UPDATE shares SET source=?, path=?, expire=?, password_hash=nullif(?,''), share_settings=?, version=version+1
WHERE hash=? AND user_id=?`, link.source, link.root, expires, link.passwordHash, serialized, id, who.UserID)
			link.version++
		}
		if err != nil {
			return err
		}
		clientPath, err := acl.ClientPath(link.source, link.root)
		result = shareRecord{
			Hash: id, Source: link.source, Path: clientPath, Expires: expires, MaxUploadSize: settings.MaxUploadSize,
			MaxDownloads: settings.MaxDownloads, AllowUpload: settings.AllowUpload, UploadOnly: settings.ShareType == "upload",
			DisableDownload: settings.DisableDownload, DisableView: settings.DisableFileViewer, Version: link.version,
		}
		return err
	})
	return result, err
}

func (a *App) applySharePath(acl *policy.Snapshot, link *previewShare, patch sharePatch,
	settings *previewShareSettings, required policy.Action) error {
	previousSource, previousPath := link.source, link.root
	if patch.Source != nil {
		link.source = *patch.Source
	}
	if a.sources[link.source] == nil {
		return errNotFound
	}
	if patch.Path != nil {
		canonical, err := acl.Resolve(link.source, *patch.Path, required)
		if errors.Is(err, policy.ErrDenied) {
			return errForbidden
		}
		if err != nil {
			return err
		}
		link.root = canonical
	} else if previousSource != link.source || link.root == "" {
		return errShareOptions
	}
	if acl.Rights(link.source, link.root)&required != required {
		return errForbidden
	}
	meta, err := statPreviewSharePath(a.sources[link.source], link.root)
	if err != nil {
		return err
	}
	samePath := previousSource == link.source && previousPath == link.root
	if settings.UploadRoot != nil && samePath && !settings.UploadRoot.Same(meta.Identity) {
		return errPublicUploadConflict
	}
	if !settings.AllowUpload {
		if !samePath {
			settings.UploadRoot = nil
		}
		return nil
	}
	if !meta.Mode.IsDir() || !meta.Identity.Known() {
		return errShareOptions
	}
	settings.UploadRoot = &meta.Identity
	return nil
}

func shareSettingsPatch(link previewShare, patch sharePatch, now time.Time) (previewShareSettings, int64, error) {
	settings, expires := link.settings, link.expires
	if settings.ShareType == "" {
		settings.ShareType = "normal"
	}
	settings.AllowUpload = settings.AllowUpload || settings.ShareType == "upload"
	if patch.AllowUpload != nil {
		settings.AllowUpload = *patch.AllowUpload
		if !settings.AllowUpload {
			settings.ShareType = "normal"
		} else if !link.settings.AllowUpload && link.settings.ShareType != "upload" && patch.UploadOnly == nil {
			settings.ShareType = "upload"
		}
	}
	if patch.UploadOnly != nil {
		settings.ShareType = "normal"
		if *patch.UploadOnly {
			if !settings.AllowUpload {
				return settings, 0, errShareOptions
			}
			settings.ShareType = "upload"
		}
	}
	if patch.MaxUploadSize != nil {
		settings.MaxUploadSize = *patch.MaxUploadSize
	}
	if patch.MaxDownloads != nil {
		settings.MaxDownloads = *patch.MaxDownloads
	}
	if patch.DisableDownload != nil {
		settings.DisableDownload = *patch.DisableDownload
	}
	if patch.DisableFileView != nil {
		settings.DisableFileViewer = *patch.DisableFileView
	}
	if settings.MaxDownloads < 0 || settings.MaxUploadSize < 0 ||
		!settings.AllowUpload && patch.MaxUploadSize != nil && settings.MaxUploadSize > 0 {
		return settings, 0, errShareOptions
	}
	if patch.ExpiresIn != nil {
		if *patch.ExpiresIn < 0 || *patch.ExpiresIn > 0 && *patch.ExpiresIn < time.Second {
			return settings, 0, errShareOptions
		}
		expires = 0
		if *patch.ExpiresIn > 0 {
			expires = now.Add(*patch.ExpiresIn).Unix()
		}
	}
	if settings.AllowUpload {
		if expires == 0 {
			expires = now.Add(defaultUploadShareLifetime).Unix()
		}
		if expires > now.Add(maxUploadShareLifetime).Unix() {
			return settings, 0, errShareOptions
		}
	}
	return settings, expires, nil
}

func mergeShareSettings(old string, settings previewShareSettings) (string, error) {
	var previous map[string]json.RawMessage
	if err := json.Unmarshal([]byte(old), &previous); err != nil {
		return "", err
	}
	for _, name := range []string{"shareType", "title", "description", "disableDownload", "disableFileViewer",
		"allowUpload", "maxUploadSize", "maxDownloads", "uploadRoot"} {
		delete(previous, name)
	}
	current, err := json.Marshal(settings)
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(current, &previous); err != nil {
		return "", err
	}
	raw, err := json.Marshal(previous)
	return string(raw), err
}

func (a *App) revokeShare(ctx context.Context, auth shareAuthority, id string) error {
	if !validPreviewShareHash(id) {
		return errNotFound
	}
	return store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		who, err := auth(ctx, tx)
		if err != nil {
			return err
		}
		var owner string
		err = tx.QueryRowContext(ctx, "SELECT user_id FROM shares WHERE hash=?", id).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) || err == nil && owner != who.UserID {
			return errNotFound
		}
		if err != nil {
			return err
		}
		// Make an explicit revocation durable even if a pending Trash
		// operation would otherwise roll its temporary guard back.
		_, err = tx.ExecContext(ctx, `
INSERT INTO finder_disabled_shares(hash,trash_pending) VALUES(?,0)
ON CONFLICT(hash) DO UPDATE SET trash_pending=0`, id)
		return err
	})
}

type shareUserReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func checkedShareOwner(ctx context.Context, db shareUserReader, id string) (policy.Principal, error) {
	who := policy.Principal{UserID: id}
	var data string
	var changing bool
	err := db.QueryRowContext(ctx, "SELECT username,admin,user_data,change_required FROM users WHERE id=?", id).
		Scan(&who.Username, &who.Admin, &data, &changing)
	if errors.Is(err, sql.ErrNoRows) || err == nil && changing {
		return who, errForbidden
	}
	if err != nil {
		return who, err
	}
	var stored storedProfile
	if err := json.Unmarshal([]byte(data), &stored); err != nil {
		return who, err
	}
	if !who.Admin && (stored.Profile == nil || !profileFlag(stored.Profile.Account.Permissions.Share, false)) {
		return who, errForbidden
	}
	return who, nil
}

func (a *App) sharePasswordHash(ctx context.Context, password *string) (*string, error) {
	if password == nil || *password == "" {
		return password, nil
	}
	if len(*password) > 72 {
		return nil, errShareOptions
	}
	select {
	case a.passwordSlots <- struct{}{}:
		defer func() { <-a.passwordSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
		return nil, errRateLimit
	}
	hash, err := hashPassword(*password)
	return &hash, err
}

func newShareKey() (string, error) {
	var key [24]byte
	_, err := rand.Read(key[:])
	return hex.EncodeToString(key[:]), err
}

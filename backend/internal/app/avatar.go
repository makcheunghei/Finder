package app

import (
	"bytes"
	"database/sql"
	"errors"
	"image"
	_ "image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/url"

	"finder.local/backend/internal/store"
)

const maxAvatarBytes = 2 << 20

func (a *App) avatar(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	name, err := url.PathUnescape(r.Header.Get("X-Finder-Username"))
	if err != nil || name != s.User.Username {
		fail(w, http.StatusConflict, "account changed")
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		var data []byte
		err := a.db.Reader.QueryRowContext(ctx, "SELECT png FROM avatars WHERE user_id=?", s.User.UserID).Scan(&data)
		if errors.Is(err, sql.ErrNoRows) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err != nil {
			a.failure(w, err)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}
	var data []byte
	if r.Method == http.MethodPut {
		data, ok = avatarPNG(w, r)
		if !ok {
			return
		}
	}
	err = store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		if err := a.guardSession(ctx, tx, s); err != nil {
			return err
		}
		if r.Method == http.MethodDelete {
			_, err := tx.ExecContext(ctx, "DELETE FROM avatars WHERE user_id=?", s.User.UserID)
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO avatars(user_id,png) VALUES (?,?)
ON CONFLICT(user_id) DO UPDATE SET png=excluded.png`, s.User.UserID, data)
		return err
	})
	if err != nil {
		a.failure(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func avatarPNG(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAvatarBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		fail(w, http.StatusRequestEntityTooLarge, "avatar too large")
		return nil, false
	}
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid avatar upload")
		return nil, false
	}
	kind := http.DetectContentType(data)
	if kind != "image/png" && kind != "image/jpeg" {
		fail(w, http.StatusUnsupportedMediaType, "PNG or JPEG required")
		return nil, false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 1024 || cfg.Height > 1024 {
		fail(w, http.StatusBadRequest, "invalid avatar dimensions")
		return nil, false
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid avatar image")
		return nil, false
	}
	var result bytes.Buffer
	if err := png.Encode(&result, img); err != nil {
		fail(w, http.StatusBadRequest, "invalid avatar image")
		return nil, false
	}
	return result.Bytes(), true
}

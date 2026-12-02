package web

import (
	"bytes"
	"errors"
	"image"
	_ "image/jpeg" // Register the JPEG decoder for image.Decode.
	"image/png"
	"io"
	"net/http"
	"net/url"

	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
	"golang.org/x/image/draw"
)

const (
	avatarUploadLimit = 2 << 20
	avatarInputSide   = 2048
	avatarSide        = 256
)

func finderAccountMatches(r *http.Request, username string) bool {
	expected, err := url.PathUnescape(r.Header.Get("X-Finder-Username"))
	return err == nil && expected == username && expected != ""
}

func finderAvatar(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if settings.Config.Auth.Methods.NoAuth || d.User == nil || d.User.ID == 0 {
		return http.StatusUnauthorized, errors.New("sign in to change or view your avatar")
	}
	// The browser cookie may change in another tab while its file picker is open.
	// The session owns the row; the header only verifies the client's expectation.
	if !finderAccountMatches(r, d.User.Username) {
		return http.StatusConflict, errors.New("the active Finder account has changed")
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		data, readErr := state.FinderAvatar(r.Context(), d.User.ID)
		if readErr != nil {
			return http.StatusInternalServerError, readErr
		}
		if len(data) == 0 {
			return http.StatusNoContent, nil
		}
		w.Header().Set("Content-Type", "image/png")
		_, err := w.Write(data)
		return 0, err
	}
	var data []byte
	if r.Method == http.MethodPut {
		var status int
		var err error
		data, status, err = readAvatar(w, r)
		if err != nil {
			return status, err
		}
	}
	if err := state.SetFinderAvatar(r.Context(), d.User.ID, data); err != nil {
		return http.StatusInternalServerError, err
	}
	return http.StatusNoContent, nil
}

func readAvatar(w http.ResponseWriter, r *http.Request) ([]byte, int, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, avatarUploadLimit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, http.StatusRequestEntityTooLarge, err
		}
		return nil, http.StatusBadRequest, err
	}
	switch http.DetectContentType(raw) {
	case "image/jpeg", "image/png":
	default:
		return nil, http.StatusUnsupportedMediaType, errors.New("choose a JPEG or PNG image")
	}
	size, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, http.StatusBadRequest, errors.New("cannot read image dimensions")
	}
	if size.Width > avatarInputSide || size.Height > avatarInputSide {
		return nil, http.StatusRequestEntityTooLarge, errors.New("image dimensions exceed 2048 pixels")
	}
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, http.StatusBadRequest, errors.New("cannot read image pixels")
	}
	b := src.Bounds()
	side := b.Dx()
	if b.Dy() < side {
		side = b.Dy()
	}
	center := b.Min.Add(image.Pt((b.Dx()-side)/2, (b.Dy()-side)/2))
	square := image.Rectangle{Min: center, Max: center.Add(image.Pt(side, side))}
	dst := image.NewNRGBA(image.Rect(0, 0, avatarSide, avatarSide))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, square, draw.Src, nil)
	var out bytes.Buffer
	if err = png.Encode(&out, dst); err != nil {
		return nil, http.StatusInternalServerError, err
	}
	return out.Bytes(), http.StatusOK, nil
}

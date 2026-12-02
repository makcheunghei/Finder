package web

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
)

func TestFinderAvatarAccountIsolation(t *testing.T) {
	setupTestEnv(t)
	alice := &users.User{FrontendUser: users.FrontendUser{Username: "Alice + 甲"}}
	bob := &users.User{FrontendUser: users.FrontendUser{Username: "Bob"}}
	for _, u := range []*users.User{alice, bob} {
		if err := state.CreateUser(u, "avatar-test"); err != nil {
			t.Fatal(err)
		}
	}
	call := func(u *users.User, expected, method string, body []byte, want int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, "/finder/avatar", bytes.NewReader(body))
		req.Header.Set("X-Finder-Username", url.PathEscape(expected))
		w := httptest.NewRecorder()
		status, err := finderAvatar(w, req, &Context{User: u})
		if status == 0 {
			status = w.Code
		}
		if status != want || (err != nil) != (want >= 400) {
			t.Fatalf("%s got %d (%v), expected %d", method, status, err, want)
		}
		if w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatal("avatar must not carry over in browser caches")
		}
		return w.Body.Bytes()
	}
	src := image.NewNRGBA(image.Rect(0, 0, 12, 4))
	for x := 0; x < 12; x++ {
		for y := 0; y < 4; y++ {
			c := color.NRGBA{B: 255, A: 255}
			if x >= 4 && x < 8 {
				c = color.NRGBA{R: 255, A: 255}
			}
			src.SetNRGBA(x, y, c)
		}
	}
	var p bytes.Buffer
	if err := png.Encode(&p, src); err != nil {
		t.Fatal(err)
	}
	call(nil, "", "GET", nil, 401)
	call(alice, alice.Username, "GET", nil, 204)
	call(alice, alice.Username, "PUT", p.Bytes(), 204)
	saved := call(alice, alice.Username, "GET", nil, 200)
	img, err := png.Decode(bytes.NewReader(saved))
	if err != nil || img.Bounds() != image.Rect(0, 0, 256, 256) {
		t.Fatalf("normalized image: %v", err)
	}
	for _, x := range []int{0, 128, 255} {
		if got := color.NRGBAModel.Convert(img.At(x, 128)); got != (color.NRGBA{R: 255, A: 255}) {
			t.Fatalf("center crop: %v", got)
		}
	}
	call(bob, bob.Username, "GET", nil, 204)
	req := httptest.NewRequest(http.MethodPost, "/finder/jobs", nil)
	req.Header.Set("X-Finder-Username", url.PathEscape(alice.Username))
	if status, _ := finderJobCreate(httptest.NewRecorder(), req, &Context{User: bob}); status != http.StatusConflict {
		t.Fatalf("stale drag submitted under new account, HTTP %d", status)
	}
	for _, m := range []string{"GET", "PUT", "DELETE"} {
		call(bob, alice.Username, m, p.Bytes(), 409)
	}
	call(alice, alice.Username, "PUT", []byte("<svg/>"), 415)
	call(alice, alice.Username, "PUT", p.Bytes()[:len(p.Bytes())/2], 400)
	call(alice, alice.Username, "PUT", make([]byte, avatarUploadLimit+1), 413)
	var large bytes.Buffer
	if err = png.Encode(&large, image.NewGray(image.Rect(0, 0, avatarInputSide+1, 1))); err != nil {
		t.Fatal(err)
	}
	call(alice, alice.Username, "PUT", large.Bytes(), 413)
	if !bytes.Equal(saved, call(alice, alice.Username, "GET", nil, 200)) {
		t.Fatal("failed upload changed saved image")
	}
	var j bytes.Buffer
	if err = jpeg.Encode(&j, src, nil); err != nil {
		t.Fatal(err)
	}
	call(bob, bob.Username, "PUT", j.Bytes(), 204)
	call(bob, bob.Username, "DELETE", nil, 204)
	call(bob, bob.Username, "DELETE", nil, 204)
	call(bob, bob.Username, "GET", nil, 204)
	if err = state.DeleteUser(alice.ID); err != nil {
		t.Fatal(err)
	}
	left, err := state.FinderAvatar(t.Context(), alice.ID)
	if err != nil || len(left) != 0 {
		t.Fatalf("avatar outlived deleted account: %v", err)
	}
}

func TestFinderAvatarRequiresSession(t *testing.T) {
	setupTestEnv(t)
	resp := httptest.NewRecorder()
	withUser(finderAvatar).ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/finder/avatar", nil))
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous response %d", resp.Code)
	}
}

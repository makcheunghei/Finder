package app

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

var (
	errUnauthorized = errors.New("authentication required")
	errRateLimit    = errors.New("too many authentication requests")
	errForbidden    = errors.New("permission denied")
	errNotFound     = errors.New("not found")
	errConflict     = errors.New("account already exists")
)

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func fail(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, struct {
		Message string `json:"message"`
		Status  int    `json:"status"`
	}{message, status})
}

func (a *App) failure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errUnauthorized):
		fail(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, errForbidden):
		fail(w, http.StatusForbidden, err.Error())
	case errors.Is(err, errNotFound):
		fail(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errConflict):
		fail(w, http.StatusConflict, err.Error())
	case errors.Is(err, errRateLimit):
		fail(w, http.StatusTooManyRequests, err.Error())
	default:
		a.log.Printf("request failed: %v", err)
		fail(w, http.StatusInternalServerError, "request failed")
	}
}

func readJSON(w http.ResponseWriter, r *http.Request, payload any) bool {
	decode := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
	err := decode.Decode(payload)
	if err == nil && decode.Decode(new(any)) == io.EOF {
		return true
	}
	fail(w, http.StatusBadRequest, "invalid JSON body")
	return false
}

func headerPassword(r *http.Request) (string, error) {
	return url.PathUnescape(r.Header.Get("X-Password"))
}

func userID(value string) (uint64, error) {
	id, err := strconv.ParseUint(value, 10, 64)
	if err != nil || strconv.FormatUint(id, 10) != value {
		return 0, errNotFound
	}
	return id, nil
}

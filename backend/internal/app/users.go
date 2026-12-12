package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/store"
	"golang.org/x/crypto/bcrypt"
)

const userColumns = "u.id, u.username, u.password_hash, u.admin, u.show_hidden, u.change_required, u.require_totp, u.auth_version, u.user_data"

type user struct {
	policy.Principal
	PasswordHash   string
	ShowHidden     bool
	ChangeRequired bool
	RequireTOTP    bool
	AuthVersion    int64
	UserData       string
}

type rowScanner interface {
	Scan(...any) error
}

func (u *user) columns() []any {
	return []any{&u.UserID, &u.Username, &u.PasswordHash, &u.Admin, &u.ShowHidden,
		&u.ChangeRequired, &u.RequireTOTP, &u.AuthVersion, &u.UserData}
}

func scanUser(row rowScanner) (user, error) {
	var u user
	err := row.Scan(u.columns()...)
	return u, err
}

func validateUsername(value string) bool {
	return value != "" && value != "self" && len(value) <= 128 && utf8.ValidString(value) &&
		strings.TrimSpace(value) == value && !strings.ContainsFunc(value, unicode.IsControl)
}

func hashPassword(pwd string) (string, error) {
	if pwd == "" || len(pwd) > 72 {
		return "", errors.New("password must be 1 to 72 bytes")
	}
	value, err := bcrypt.GenerateFromPassword([]byte(pwd), bcrypt.DefaultCost)
	return string(value), err
}

func newUserID() (string, error) {
	var bytes [8]byte
	for {
		if _, err := rand.Read(bytes[:]); err != nil {
			return "", err
		}
		if id := binary.BigEndian.Uint64(bytes[:]); id != 0 {
			return strconv.FormatUint(id, 10), nil
		}
	}
}

func (a *App) initialize(ctx context.Context, lookup func(string) (string, bool)) error {
	return store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		var users int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM users").Scan(&users); err != nil {
			return err
		}
		if err := a.initializeSigningKey(ctx, tx, users == 0); err != nil {
			return err
		}
		if users != 0 {
			return nil
		}
		cfg := a.cfg.BootstrapAdmin
		if !validateUsername(cfg.Username) || cfg.PasswordEnv == "" {
			return errors.New("a new database requires bootstrapAdmin.username and bootstrapAdmin.passwordEnv")
		}
		password, set := lookup(cfg.PasswordEnv)
		if !set {
			return fmt.Errorf("set %s to initialize the administrator", cfg.PasswordEnv)
		}
		hash, err := hashPassword(password)
		if err != nil {
			return fmt.Errorf("bootstrap administrator: %w", err)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO users(id,username,password_hash,admin,change_required,require_totp)
VALUES ('1', ?, ?, 1, ?, ?)`, cfg.Username, hash, cfg.ChangeRequired, cfg.RequireTOTP)
		return err
	})
}

func (a *App) currentWebUser(r *http.Request) (*profile, error) {
	s, err := a.cookieSession(r, mainCookie, 0)
	if errors.Is(err, errUnauthorized) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a.profile(r.Context(), s.User)
}

func (a *App) self(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	username := r.URL.Query().Get("username")
	reading := r.Method == http.MethodGet || r.Method == http.MethodHead
	if username != "self" && (reading || username != "") {
		fail(w, http.StatusNotFound, "user not found")
		return
	}
	if reading {
		view, err := a.profile(r.Context(), s.User)
		if err != nil {
			a.failure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
		return
	}
	var input struct {
		Which []string `json:"which"`
		Data  struct {
			ShowHidden *bool `json:"showHidden"`
		} `json:"data"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if len(input.Which) != 1 || input.Which[0] != "showHidden" || input.Data.ShowHidden == nil {
		fail(w, http.StatusBadRequest, "only showHidden may be updated")
		return
	}
	ctx := r.Context()
	err := store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		if err := a.guardSession(ctx, tx, s); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE users SET show_hidden = ? WHERE id = ?", *input.Data.ShowHidden, s.User.UserID)
		return err
	})
	if err != nil {
		a.failure(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) capabilities(w http.ResponseWriter, r *http.Request) {
	origin, err := a.origin(r)
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid origin")
		return
	}
	capabilities := map[string]any{
		"authProviders": map[string]bool{
			"password": !a.gray(), "nativeBiometric": !a.gray(), "webAuthn": !a.gray() && webAuthnOrigin(origin),
		},
		"trash": true,
	}
	if a.gray() {
		capabilities["readOnly"] = true
	}
	writeJSON(w, http.StatusOK, capabilities)
}

func (a *App) sourceInfo(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	scopes, err := a.policy.Scopes(r.Context(), s.User.Principal, a.sourceNames)
	if err != nil {
		a.failure(w, err)
		return
	}
	type capacity struct {
		Name      string `json:"name"`
		ReadOnly  bool   `json:"readOnly"`
		TotalRoot uint64 `json:"totalRoot"`
		UsedRoot  uint64 `json:"usedAltRoot"`
		Quota     *int64 `json:"scopeQuota"`
	}
	result := make(map[string]capacity, len(scopes))
	for _, scope := range scopes {
		handle := a.sources[scope.Name]
		total, used, err := handle.Capacity()
		if err != nil {
			a.failure(w, fmt.Errorf("capacity of %q: %w", scope.Name, err))
			return
		}
		result[scope.Name] = capacity{Name: scope.Name, ReadOnly: handle.ReadOnly, TotalRoot: total, UsedRoot: used}
	}
	writeJSON(w, http.StatusOK, result)
}

package app

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/store"
)

type adminMember struct {
	ID       string         `json:"id"`
	Username string         `json:"username"`
	Admin    bool           `json:"admin"`
	Current  bool           `json:"current"`
	Scopes   []policy.Scope `json:"scopes"`
}

type adminSource struct {
	Name     string `json:"name"`
	ReadOnly bool   `json:"readOnly"`
}

type adminDirectory struct {
	Users   []adminMember `json:"users"`
	Sources []adminSource `json:"sources"`
}

type adminRetentionRule struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Days    int    `json:"days"`
}

const adminRetentionDefaultDays = 30

func (a *App) adminStatus(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireAdmin(w, r, false)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, struct {
		ID                    string `json:"id"`
		Username              string `json:"username"`
		Admin                 bool   `json:"admin"`
		RequiresActorPassword bool   `json:"requiresActorPassword"`
	}{s.User.UserID, s.User.Username, s.User.Admin, s.User.PasswordHash != ""})
}

func (a *App) adminUsers(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireAdmin(w, r, false)
	if !ok {
		return
	}
	directory, err := a.readAdminDirectory(r.Context(), s.User.UserID)
	if err != nil {
		a.failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, directory)
}

func (a *App) readAdminDirectory(ctx context.Context, actorID string) (adminDirectory, error) {
	directory := adminDirectory{
		Users:   []adminMember{},
		Sources: make([]adminSource, 0, len(a.sourceNames)),
	}
	for _, name := range a.sourceNames {
		directory.Sources = append(directory.Sources, adminSource{name, a.sources[name].ReadOnly})
	}
	rows, err := a.db.Reader.QueryContext(ctx, `
		SELECT u.id, u.username, u.admin, acl.source, acl.path, acl.rights
		FROM users AS u
		LEFT JOIN path_acls AS acl ON acl.user_id = u.id AND acl.is_scope = 1
		ORDER BY u.username COLLATE NOCASE, u.username, acl.source`)
	if err != nil {
		return directory, err
	}
	defer rows.Close()
	for rows.Next() {
		var member adminMember
		var name, path sql.NullString
		var rights sql.NullInt64
		if err := rows.Scan(&member.ID, &member.Username, &member.Admin, &name, &path, &rights); err != nil {
			return directory, err
		}
		if count := len(directory.Users); count == 0 || directory.Users[count-1].ID != member.ID {
			member.Current = member.ID == actorID
			member.Scopes = []policy.Scope{}
			directory.Users = append(directory.Users, member)
		}
		if source := a.sources[name.String]; name.Valid && source != nil {
			entry := &directory.Users[len(directory.Users)-1]
			entry.Scopes = append(entry.Scopes, policy.Scope{
				Name: name.String, Path: path.String,
				Permissions: adminScopeRights(policy.Action(rights.Int64), source.ReadOnly),
			})
		}
	}
	return directory, rows.Err()
}

func (a *App) adminCreate(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireAdmin(w, r, true)
	if !ok {
		return
	}
	var username, password string
	var input []adminScopeInput
	if !readAdminObject(w, r, map[string]any{"username": &username, "password": &password, "scopes": &input}) {
		return
	}
	if !validateUsername(username) || password == "" || len(password) > 72 {
		fail(w, http.StatusBadRequest, "invalid username or password")
		return
	}
	scopes, err := a.adminScopes(input)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	select {
	case a.passwordSlots <- struct{}{}:
	default:
		a.failure(w, errRateLimit)
		return
	}
	hash, err := hashPassword(password)
	<-a.passwordSlots
	if err != nil {
		a.failure(w, err)
		return
	}
	id, err := newUserID()
	if err != nil {
		a.failure(w, err)
		return
	}
	err = store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		if err := a.guardSession(ctx, tx, s); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `
			INSERT INTO users (id, username, password_hash) VALUES (?, ?, ?)
			ON CONFLICT(username) DO NOTHING`, id, username, hash)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count == 0 {
			return errConflict
		}
		return insertAdminScopes(ctx, tx, id, scopes)
	})
	if err != nil {
		a.failure(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, adminMember{ID: id, Username: username, Scopes: scopes})
}

func (a *App) adminSetScopes(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireAdmin(w, r, true)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if _, err := userID(id); err != nil {
		a.failure(w, err)
		return
	}
	var input []adminScopeInput
	if !readAdminObject(w, r, map[string]any{"scopes": &input}) {
		return
	}
	scopes, err := a.adminScopes(input)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	var username string
	err = store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		if err := a.guardSession(ctx, tx, s); err != nil {
			return err
		}
		var err error
		username, err = adminEditableUser(ctx, tx, id, s.User.UserID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM path_acls WHERE user_id = ? AND is_scope = 1`, id); err != nil {
			return err
		}
		return insertAdminScopes(ctx, tx, id, scopes)
	})
	if err != nil {
		a.failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, adminMember{ID: id, Username: username, Scopes: scopes})
}

func (a *App) adminRemove(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireAdmin(w, r, true)
	if !ok {
		return
	}
	if r.ContentLength != 0 {
		fail(w, http.StatusBadRequest, "delete does not accept a request body")
		return
	}
	id := r.PathValue("id")
	if _, err := userID(id); err != nil {
		a.failure(w, err)
		return
	}
	ctx := r.Context()
	err := store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		if err := a.guardSession(ctx, tx, s); err != nil {
			return err
		}
		if _, err := adminEditableUser(ctx, tx, id, s.User.UserID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
		return err
	})
	if err != nil {
		a.failure(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func adminEditableUser(ctx context.Context, tx *sql.Tx, id, actorID string) (string, error) {
	if id == actorID {
		return "", errForbidden
	}
	var username string
	var admin bool
	err := tx.QueryRowContext(ctx, `SELECT username, admin FROM users WHERE id = ?`, id).Scan(&username, &admin)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errNotFound
	}
	if err != nil {
		return "", err
	}
	if admin {
		return "", errForbidden
	}
	return username, nil
}

func insertAdminScopes(ctx context.Context, tx *sql.Tx, id string, scopes []policy.Scope) error {
	for _, scope := range scopes {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO path_acls (source, path, user_id, rights, is_scope)
			VALUES (?, ?, ?, ?, 1)`, scope.Name, scope.Path, id, scope.Permissions.Mask()); err != nil {
			return err
		}
	}
	return nil
}

func adminScopeRights(mask policy.Action, readOnly bool) policy.Rights {
	if readOnly {
		mask &= policy.View | policy.Download
	}
	return mask.Rights()
}

func (a *App) adminRetention(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.requireAdmin(w, r, false); !ok {
		return
	}
	rows, err := a.db.Reader.QueryContext(r.Context(), `SELECT source, enabled, days FROM retention`)
	if err != nil {
		a.failure(w, err)
		return
	}
	defer rows.Close()
	stored := make(map[string]adminRetentionRule)
	for rows.Next() {
		var rule adminRetentionRule
		if err := rows.Scan(&rule.Name, &rule.Enabled, &rule.Days); err != nil {
			a.failure(w, err)
			return
		}
		stored[rule.Name] = rule
	}
	if err := rows.Err(); err != nil {
		a.failure(w, err)
		return
	}
	rules := make([]adminRetentionRule, 0, len(a.sourceNames))
	for _, name := range a.sourceNames {
		if a.sources[name].ReadOnly {
			continue
		}
		rule, ok := stored[name]
		if !ok {
			rule = adminRetentionRule{Name: name, Days: adminRetentionDefaultDays}
		}
		rules = append(rules, rule)
	}
	writeJSON(w, http.StatusOK, struct {
		Sources []adminRetentionRule `json:"sources"`
	}{rules})
}

func (a *App) adminSetRetention(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireAdmin(w, r, false)
	if !ok {
		return
	}
	var rule adminRetentionRule
	var enabled *bool
	if !readAdminObject(w, r, map[string]any{"name": &rule.Name, "enabled": &enabled, "days": &rule.Days}) {
		return
	}
	if rule.Name == "" || enabled == nil || rule.Days < 1 || rule.Days > 3650 {
		fail(w, http.StatusBadRequest, "invalid retention rule")
		return
	}
	rule.Enabled = *enabled
	source := a.sources[rule.Name]
	if source == nil {
		a.failure(w, errNotFound)
		return
	}
	if source.ReadOnly {
		a.failure(w, errForbidden)
		return
	}
	ctx := r.Context()
	err := store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		if err := a.guardSession(ctx, tx, s); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO retention (source, enabled, days) VALUES (?, ?, ?)
			ON CONFLICT(source) DO UPDATE SET enabled = excluded.enabled, days = excluded.days`,
			rule.Name, rule.Enabled, rule.Days)
		return err
	})
	if err != nil {
		a.failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rule)
}

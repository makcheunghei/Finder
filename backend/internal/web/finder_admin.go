package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/gtsteffaniak/filebrowser/backend/internal/activity"
	activitydb "github.com/gtsteffaniak/filebrowser/backend/internal/database/activity"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	dberrors "github.com/gtsteffaniak/filebrowser/backend/internal/errors"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/internal/toolaccess"
	"github.com/gtsteffaniak/filebrowser/backend/internal/usersidebar"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

func registerFinderAdminRoutes(api *http.ServeMux) {
	const base = "/finder/admin"
	routes := http.NewServeMux()
	api.HandleFunc(base+"/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if settings.Config.Auth.Methods.NoAuth {
			http.Error(w, "authenticated administrator settings require sign-in", http.StatusUnauthorized)
			return
		}
		routes.ServeHTTP(w, r)
	})
	routes.HandleFunc("GET "+base+"/status", withUser(finderAdminStatus))
	routes.HandleFunc("GET "+base+"/users", withAdmin(finderAdminUsers))
	routes.HandleFunc("POST "+base+"/users", withAdmin(finderActorConfirmed(finderAdminCreate)))
	routes.HandleFunc("PUT "+base+"/users/{id}/scopes", withAdmin(finderActorConfirmed(finderAdminScopes)))
	routes.HandleFunc("DELETE "+base+"/users/{id}", withAdmin(finderActorConfirmed(finderAdminDelete)))
	routes.HandleFunc("GET "+base+"/retention", withAdmin(finderAdminRetention))
	routes.HandleFunc("PUT "+base+"/retention", withAdmin(finderAdminSetRetention))
}

func finderActorConfirmed(next handleFunc) handleFunc {
	return func(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
		if code, err := verifyActorPasswordForUserActions(r, d); err != nil {
			return code, err
		}
		return next(w, r, d)
	}
}

func finderAdminStatus(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	return RenderJSON(w, r, map[string]any{"id": strconv.FormatUint(d.User.ID, 10), "username": d.User.Username, "admin": d.User.Permissions.Admin, "requiresActorPassword": d.User.LoginMethod == users.LoginMethodPassword})
}

type finderAdminScope struct {
	Name        string                       `json:"name"`
	Scope       string                       `json:"scope"`
	Permissions *users.SourceFilePermissions `json:"permissions"`
}

type finderAdminUser struct {
	ID       uint64             `json:"id,string"`
	Username string             `json:"username"`
	Admin    bool               `json:"admin"`
	Current  bool               `json:"current"`
	Scopes   []finderAdminScope `json:"scopes"`
}

func finderUserSummary(u *users.User, actor uint64) finderAdminUser {
	scopes := []finderAdminScope{}
	for _, s := range u.GetFrontendScopes() {
		p := *s.Permissions
		p.Configured = false // storage marker
		scopes = append(scopes, finderAdminScope{s.Name, s.Scope, &p})
	}
	return finderAdminUser{u.ID, u.Username, u.Permissions.Admin, u.ID == actor, scopes}
}

func finderAdminUsers(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	list, err := state.GetAllUsers()
	if err != nil {
		return 500, err
	}
	result := make([]finderAdminUser, 0, len(list))
	for i := range list {
		if list[i].ID != 0 && list[i].Username != users.AnonymousUserName {
			result = append(result, finderUserSummary(&list[i], d.User.ID))
		}
	}
	type source struct {
		Name     string `json:"name"`
		ReadOnly bool   `json:"readOnly"`
	}
	sources := []source{}
	for name, s := range settings.Config.Server.NameToSource {
		sources = append(sources, source{name, s.Config.ReadOnly})
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].Name < sources[j].Name })
	return RenderJSON(w, r, map[string]any{"users": result, "sources": sources})
}

func finderAdminBody(w http.ResponseWriter, r *http.Request, target any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("invalid settings request: %w", err)
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		return errors.New("expected one JSON object")
	}
	return nil
}

func finderScopes(input []finderAdminScope) ([]users.FrontendScope, error) {
	if input == nil {
		return nil, errors.New("scopes array is required")
	}
	scopes := make([]users.FrontendScope, 0, len(input))
	names := map[string]bool{}
	for _, s := range input {
		if settings.Config.Server.NameToSource[s.Name] == nil || names[s.Name] {
			return nil, errors.New("unknown or duplicate source name")
		}
		clean, err := utils.SanitizePath(s.Scope)
		if err != nil || clean != s.Scope || !strings.HasPrefix(clean, "/") || strings.ContainsRune(clean, 0) {
			return nil, errors.New("expected a canonical absolute scope path within the source")
		}
		if s.Permissions == nil {
			return nil, errors.New("scope permissions are required")
		}
		p := users.MarkSourceFilePermissionsConfigured(*s.Permissions)
		scopes = append(scopes, users.FrontendScope{Name: s.Name, Scope: clean, Permissions: &p})
		names[s.Name] = true
	}
	return scopes, nil
}

func finderAdminError(err error) (int, error) {
	switch {
	case errors.Is(err, dberrors.ErrNotExist):
		return 404, err
	case errors.Is(err, state.ErrFinderUserExists):
		return 409, err
	case errors.Is(err, state.ErrFinderPath):
		return 400, err
	case errors.Is(err, state.ErrFinderPermission), errors.As(err, new(settings.ErrEnforcedUserValueMismatch)), errors.As(err, new(settings.ErrEnforcedUserField)), errors.As(err, new(usersidebar.ErrEnforcedSidebarLinkRemoved)), errors.As(err, new(toolaccess.ErrEnforcedToolAccess)):
		return 403, err
	default:
		return 500, err
	}
}

func finderAdminCreate(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	var body struct {
		Username string             `json:"username"`
		Password string             `json:"password"`
		Scopes   []finderAdminScope `json:"scopes"`
	}
	if err := finderAdminBody(w, r, &body); err != nil {
		return 400, err
	}
	if err := users.ValidateUsername(body.Username); err != nil {
		return 400, err
	}
	if err := settings.ValidatePasswordPolicy(body.Password); err != nil {
		return 400, err
	}
	if len(body.Password) > 72 {
		return 400, errors.New("password exceeds bcrypt length limit")
	}
	scopes, err := finderScopes(body.Scopes)
	if err != nil {
		return 400, err
	}
	u, err := state.CreateFinderUser(body.Username, body.Password, scopes)
	if err != nil {
		return finderAdminError(err)
	}
	activity.RecordUserMutation(r, toActor(d), activitydb.EventUserCreate, u, nil)
	return RenderJSON(w, r, finderUserSummary(u, d.User.ID), 201)
}

func finderAdminID(r *http.Request) (uint64, error) {
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil || id == 0 {
		return 0, errors.New("invalid account id")
	}
	return id, nil
}

func finderAdminScopes(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	id, err := finderAdminID(r)
	if err != nil {
		return 400, err
	}
	var body struct {
		Scopes []finderAdminScope `json:"scopes"`
	}
	if err = finderAdminBody(w, r, &body); err != nil {
		return 400, err
	}
	scopes, err := finderScopes(body.Scopes)
	if err != nil {
		return 400, err
	}
	u, err := state.UpdateFinderUserScopes(id, d.User.ID, scopes)
	if err != nil {
		return finderAdminError(err)
	}
	activity.RecordUserMutation(r, toActor(d), activitydb.EventUserUpdate, u, nil)
	return RenderJSON(w, r, finderUserSummary(u, d.User.ID))
}

func finderAdminDelete(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	id, err := finderAdminID(r)
	if err != nil {
		return 400, err
	}
	u, err := state.GetUserByID(id)
	if err != nil {
		return finderAdminError(err)
	}
	if err = state.DeleteFinderUser(id, d.User.ID); err != nil {
		return finderAdminError(err)
	}
	activity.RecordUserMutation(r, toActor(d), activitydb.EventUserDelete, &u, nil)
	return 204, nil
}

func finderAdminRetention(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	sources, err := state.FinderRetentionSettings()
	if err != nil {
		return 500, err
	}
	return RenderJSON(w, r, map[string]any{"sources": sources})
}

func finderAdminSetRetention(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	var body struct {
		Name    string `json:"name"`
		Enabled *bool  `json:"enabled"`
		Days    int    `json:"days"`
	}
	if err := finderAdminBody(w, r, &body); err != nil {
		return 400, err
	}
	if body.Enabled == nil {
		return 400, errors.New("enabled is required")
	}
	policy := state.FinderRetention{Name: body.Name, Enabled: *body.Enabled, Days: body.Days}
	if err := state.SetFinderRetention(policy); err != nil {
		return finderAdminError(err)
	}
	return RenderJSON(w, r, policy)
}

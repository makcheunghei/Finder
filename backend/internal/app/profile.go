package app

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"

	"finder.local/backend/internal/policy"
)

type profilePermissions struct {
	API      bool `json:"api"`
	Admin    bool `json:"admin"`
	Share    bool `json:"share"`
	Realtime bool `json:"realtime"`
}

type profile struct {
	Username              string             `json:"username"`
	ShowHidden            bool               `json:"showHidden"`
	LoginMethod           string             `json:"loginMethod"`
	Scopes                []policy.Scope     `json:"scopes"`
	Permissions           profilePermissions `json:"permissions"`
	RequirePasswordChange bool               `json:"requirePasswordChange"`
	DisableViewingExt     string             `json:"disableViewingExt"`
	DisablePreviewExt     string             `json:"disablePreviewExt"`

	configuredScopes map[profileScopeKey]bool
}

type profileScopeKey struct {
	name string
	path string
}

// Scope permissions include a Build 17 presentation marker when the account's
// source rights were configured. The other bits come from current path policy.
func (p profile) MarshalJSON() ([]byte, error) {
	type scopePermissions struct {
		policy.Rights
		Configured bool `json:"configured,omitempty"`
	}
	type scope struct {
		Name        string           `json:"name"`
		Path        string           `json:"scope"`
		Permissions scopePermissions `json:"permissions"`
	}
	scopes := make([]scope, 0, len(p.Scopes))
	for _, entry := range p.Scopes {
		scopes = append(scopes, scope{
			Name: entry.Name,
			Path: entry.Path,
			Permissions: scopePermissions{
				Rights:     entry.Permissions,
				Configured: p.configuredScopes[profileScopeKey{entry.Name, entry.Path}],
			},
		})
	}
	type fields profile
	return json.Marshal(struct {
		fields
		Scopes []scope `json:"scopes"`
	}{fields(p), scopes})
}

// P5 can retain this projection in the existing user_data document. Build 17
// projects nested preferences even when perm_api or perm_realtime disagree.
// The importer should compare both and retain the wire values for the profile.
// The normalized users.admin and change_required columns govern authorization
// and password changes.
type storedProfile struct {
	Profile       *profilePreferences `json:"profile"`
	BackendScopes []struct {
		SourcePath  string `json:"path"`
		Scope       string `json:"scope"`
		Permissions struct {
			Configured bool `json:"configured"`
		} `json:"permissions"`
	} `json:"backendScopes"`
}

type profilePreferences struct {
	Account struct {
		Permissions struct {
			API      *bool `json:"api"`
			Admin    *bool `json:"admin"`
			Share    *bool `json:"share"`
			Realtime *bool `json:"realtime"`
		} `json:"permissions"`
	} `json:"account"`
	FileViewer struct {
		DisableViewingExt string `json:"disableViewingExt"`
	} `json:"fileViewer"`
	Preview struct {
		DisablePreviewExt string `json:"disablePreviewExt"`
	} `json:"preview"`
}

func (a *App) profile(ctx context.Context, u user) (*profile, error) {
	var stored storedProfile
	if err := json.Unmarshal([]byte(u.UserData), &stored); err != nil {
		return nil, fmt.Errorf("decode stored profile: %w", err)
	}
	scopes, err := a.policy.Scopes(ctx, u.Principal, a.sourceNames)
	if err != nil {
		return nil, err
	}
	configured, err := a.configuredProfileScopes(ctx, u.UserID, scopes, stored)
	if err != nil {
		return nil, err
	}
	// A native backend account without imported preferences uses the Build
	// 17 bootstrap/admin or ordinary-account defaults. Once preferences
	// exist, absent permission flags have the Build 17 false zero value.
	preferences := stored.Profile
	defaultAdminPermissions := u.Admin && preferences == nil
	if preferences == nil {
		preferences = &profilePreferences{}
	}
	permissions := preferences.Account.Permissions
	return &profile{
		Username: u.Username, ShowHidden: u.ShowHidden, LoginMethod: "password",
		Scopes: scopes, configuredScopes: configured,
		Permissions: profilePermissions{
			API:   profileFlag(permissions.API, defaultAdminPermissions),
			Admin: u.Admin && profileFlag(permissions.Admin, defaultAdminPermissions),
			// Build 17 reports share for administrators even when the
			// stored account flag is false.
			Share:    u.Admin || profileFlag(permissions.Share, false),
			Realtime: profileFlag(permissions.Realtime, false),
		},
		RequirePasswordChange: u.ChangeRequired,
		DisableViewingExt:     preferences.FileViewer.DisableViewingExt,
		DisablePreviewExt:     preferences.Preview.DisablePreviewExt,
	}, nil
}

func profileFlag(value *bool, fallback bool) bool {
	if value != nil {
		return *value
	}
	return fallback
}

func (a *App) configuredProfileScopes(ctx context.Context, userID string, scopes []policy.Scope, stored storedProfile) (map[profileScopeKey]bool, error) {
	if len(scopes) == 0 {
		return nil, nil
	}
	configured := make(map[profileScopeKey]bool, len(scopes))
	rows, err := a.db.Reader.QueryContext(ctx,
		"SELECT source, path FROM path_acls WHERE user_id = ? AND is_scope = 1", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key profileScopeKey
		if err := rows.Scan(&key.name, &key.path); err != nil {
			return nil, err
		}
		configured[key] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, scope := range scopes {
		for _, saved := range stored.BackendScopes {
			storedPath, err := policy.CanonicalPath(saved.Scope)
			if err == nil && storedPath == scope.Path &&
				filepath.Clean(saved.SourcePath) == a.sources[scope.Name].FilesPath {
				configured[profileScopeKey{scope.Name, scope.Path}] = saved.Permissions.Configured
				break
			}
		}
	}
	return configured, nil
}

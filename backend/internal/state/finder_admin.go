package state

import (
	"errors"

	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

var ErrFinderUserExists = errors.New("username already exists")

// Explicit Finder scopes describe exactly what the clients grant. Account creation
// still uses the normal password, profile, enforced defaults and persistence path.
func CreateFinderUser(username, password string, scopes []users.FrontendScope) (*users.User, error) {
	u := &users.User{FrontendUser: users.FrontendUser{
		Username: username, LoginMethod: users.LoginMethodPassword, FrontendScopes: scopes,
	}}
	u.PermissionsFieldMask = users.GlobalPermissionsFieldMask{Admin: true}
	if username == settings.PasswordAdminUsername() {
		return nil, ErrFinderPermission
	}
	if password == "" || scopes == nil {
		return nil, ErrFinderPath
	}
	if err := createUser(u, password, createFinderOrdinary); err != nil {
		return nil, err
	}
	return u, nil
}

// Check the target under the same user lock as ordinary administrative edits,
// so a concurrent promotion cannot turn a normal-account operation into an admin edit.
func finderMutableUserLocked(id, actor uint64) (*users.User, error) {
	u, err := loadExistingUserLocked(&users.User{ID: id})
	if err != nil {
		return nil, err
	}
	if id == actor || u.Permissions.Admin || u.Username == users.AnonymousUserName {
		return nil, ErrFinderPermission
	}
	return u, nil
}

func UpdateFinderUserScopes(id, actor uint64, scopes []users.FrontendScope) (*users.User, error) {
	defaults, enforced := GetSourceAccessDefaults(), GetEnforcedSourcePermissions()
	usersMux.Lock()
	defer usersMux.Unlock()
	old, err := finderMutableUserLocked(id, actor)
	if err != nil {
		return nil, err
	}
	u := cloneUserPtr(old)
	// Quotas are managed separately. Keep the meter when editing permissions on
	// the same folder; the shared update path retires meters for removed scopes.
	for _, previous := range old.GetFrontendScopes() {
		for i := range scopes {
			if scopes[i].Name == previous.Name && scopes[i].Scope == previous.Scope {
				scopes[i].Quota = previous.Quota
			}
		}
	}
	patch := &users.User{FrontendUser: users.FrontendUser{FrontendScopes: scopes}}
	if err = updateUserFieldsLocked(u, old, patch, "", defaults, enforced, "scopes"); err != nil {
		return nil, err
	}
	return u, nil
}

func DeleteFinderUser(id, actor uint64) error {
	usersMux.Lock()
	defer usersMux.Unlock()
	u, err := finderMutableUserLocked(id, actor)
	if err != nil {
		return err
	}
	return deleteUserLocked(u)
}

func checkFinderAccount(u *users.User, defaults users.SourceFilePermissions, enforced settings.SourceFilePermissionsEnforcement) error {
	if u.Permissions.Admin || u.LoginMethod != users.LoginMethodPassword {
		return ErrFinderPermission
	}
	return settings.ValidateUserScopePermissionsAgainstEnforced(u, defaults, enforced)
}

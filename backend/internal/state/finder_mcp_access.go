package state

import (
	"context"
	"path"
	"strings"

	"github.com/gtsteffaniak/filebrowser/backend/internal/database/access"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

// SetFinderMCPAccessRule rechecks the stored administrator and account scope
// while preventing a concurrent account update from invalidating that check.
func SetFinderMCPAccessRule(ctx context.Context, actor *users.User, sourceName string, change access.SubjectRuleChange) error {
	usersMux.RLock()
	defer usersMux.RUnlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if accessDb == nil || sqlDb == nil || actor == nil {
		return ErrFinderPermission
	}

	current, err := loadUserByIDFromDB(actor.ID)
	if err != nil || !current.Permissions.Admin || current.RequirePasswordChange {
		return ErrFinderPermission
	}
	source := settings.Config.Server.NameToSource[sourceName]
	if source == nil || source.Config.Disabled || source.Path != change.Source {
		return ErrFinderPermission
	}
	expectedBound, expectedErr := actor.GetScopeForSourceName(sourceName)
	bound, err := current.GetScopeForSourceName(sourceName)
	if err != nil || expectedErr != nil || bound != expectedBound {
		return ErrFinderPermission
	}
	bound = strings.TrimSuffix(path.Clean("/"+bound), "/")
	for _, candidate := range []string{change.Target.RuleKey(), change.Resolved.RuleKey()} {
		if strings.TrimSuffix(candidate, "/") == bound || !strings.HasPrefix(candidate, bound+"/") {
			return ErrFinderPermission
		}
	}
	if change.Kind == "user" && change.Decision != "inherit" {
		if _, err := loadUserByUsernameFromDB(change.Subject); err != nil {
			return err
		}
	}

	change.Actor = current.Username
	return accessDb.SetSubjectRule(ctx, change)
}

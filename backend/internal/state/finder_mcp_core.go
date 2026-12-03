package state

import (
	"encoding/json"
	"errors"
	"slices"

	"github.com/gtsteffaniak/filebrowser/backend/internal/database/access"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

// FinderMCPUser reads the current account through the same store and defaults as Finder.
func FinderMCPUser(id uint64) (*users.User, error) {
	usersMux.RLock()
	defer usersMux.RUnlock()
	if sqlDb == nil {
		return nil, errors.New("Finder state unavailable")
	}
	return loadUserByIDFromDB(id)
}

func FinderMCPAccessRules(source string) (map[string]access.FrontendAccessRule, error) {
	if accessDb == nil {
		return nil, errors.New("Finder ACL state unavailable")
	}
	return accessDb.GetAllRules(source)
}

// FinderMCPACLRevision returns a stable authorization snapshot for cursor binding.
func FinderMCPACLRevision(user *users.User) (json.RawMessage, error) {
	type sourceACL struct {
		Rules                                      map[string]access.FrontendAccessRule
		Disabled, Private, ReadOnly, DenyByDefault bool
	}
	bindings := make(map[string]sourceACL, len(user.BackendScopes))
	for _, scope := range user.BackendScopes {
		source := settings.Config.Server.SourceMap[scope.Path]
		if source == nil {
			continue
		}
		rules, err := FinderMCPAccessRules(scope.Path)
		if err != nil {
			return nil, err
		}
		ownedRules := make(map[string]access.FrontendAccessRule, len(rules))
		for key, rule := range rules {
			rule.Allow.Users = slices.Clone(rule.Allow.Users)
			rule.Allow.Groups = slices.Clone(rule.Allow.Groups)
			rule.Deny.Users = slices.Clone(rule.Deny.Users)
			rule.Deny.Groups = slices.Clone(rule.Deny.Groups)
			slices.Sort(rule.Allow.Users)
			slices.Sort(rule.Allow.Groups)
			slices.Sort(rule.Deny.Users)
			slices.Sort(rule.Deny.Groups)
			ownedRules[key] = rule
		}
		bindings[scope.Path] = sourceACL{
			ownedRules, source.Config.Disabled, source.Config.Private, source.Config.ReadOnly, source.Config.DenyByDefault,
		}
	}
	var groups []string
	if accessDb != nil {
		groups = slices.Clone(accessDb.GetUserGroups(user.Username))
		slices.Sort(groups)
	}
	return json.Marshal([]any{user.Username, groups, bindings})
}

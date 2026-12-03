package access

import (
	"context"
	"fmt"
	"strings"

	"github.com/gtsteffaniak/filebrowser/backend/internal/errors"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
)

type SubjectRuleChange struct {
	Source   string
	Target   utils.IndexPath
	Resolved utils.IndexPath
	Actor    string
	Kind     string
	Subject  string
	Decision string
}

// SetSubjectRule replaces the exact entries for one subject. It publishes the
// rule and invalidates permission caches only after the SQL change succeeds.
func (s *Storage) SetSubjectRule(ctx context.Context, change SubjectRuleChange) error {
	if change.Subject == "" || (change.Kind != "user" && change.Kind != "group") {
		return errors.ErrInvalidRequestParams
	}
	switch change.Decision {
	case "allow", "deny", "inherit":
	default:
		return errors.ErrInvalidRequestParams
	}

	s.mux.Lock()
	defer s.mux.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.delegableSubtreesNL(change) {
		return errors.ErrAccessDenied
	}
	if s.sqlStore == nil {
		return fmt.Errorf("ACL persistence is unavailable")
	}
	if change.Kind == "group" && change.Decision != "inherit" {
		if _, exists := s.Groups[change.Subject]; !exists {
			return errors.ErrNotExist
		}
	}

	key := RuleKey{Source: change.Source, Path: s.ruleKeyForNL(change.Source, change.Target)}
	bySource := s.AllRules[key.Source]
	replacement := cloneAccessRule(bySource[key.Path])
	if replacement == nil {
		replacement = &AccessRule{}
	}
	allow, deny := &replacement.Allow.Users, &replacement.Deny.Users
	if change.Kind == "group" {
		allow, deny = &replacement.Allow.Groups, &replacement.Deny.Groups
	}

	_, wasAllowed := (*allow)[change.Subject]
	_, wasDenied := (*deny)[change.Subject]
	shouldAllow, shouldDeny := change.Decision == "allow", change.Decision == "deny"
	if wasAllowed == shouldAllow && wasDenied == shouldDeny {
		return nil
	}
	setSubjectMembership(allow, change.Subject, shouldAllow)
	setSubjectMembership(deny, change.Subject, shouldDeny)

	if err := s.restoreRuleSQLNL(key, replacement); err != nil {
		return err
	}
	if accessRuleHasPayload(replacement) {
		if bySource == nil {
			bySource = make(RuleMap)
			s.AllRules[key.Source] = bySource
		}
		bySource[key.Path] = replacement
	} else {
		delete(bySource, key.Path)
	}
	s.clearAllCaches()
	return nil
}

func setSubjectMembership(list *StringSet, subject string, include bool) {
	if !include {
		delete(*list, subject)
		return
	}
	if *list == nil {
		*list = make(StringSet)
	}
	(*list)[subject] = struct{}{}
}

// A path rule can take effect below both the requested path and its resolved
// target. Repeat the ACL check under the same lock as the update.
func (s *Storage) delegableSubtreesNL(change SubjectRuleChange) bool {
	if change.Target.IsRoot() || change.Resolved.IsRoot() || change.Actor == "" {
		return false
	}
	for _, root := range []utils.IndexPath{change.Target, change.Resolved} {
		if !s.computePermittedNL(change.Source, root, change.Actor) {
			return false
		}
	}
	targetKey := s.ruleKeyForNL(change.Source, change.Target)
	resolvedKey := s.ruleKeyForNL(change.Source, change.Resolved)
	for key := range s.AllRules[change.Source] {
		if strings.HasPrefix(key, targetKey) || strings.HasPrefix(key, resolvedKey) {
			descendant := utils.IndexPathFromNormalized(key, true)
			if !s.computePermittedNL(change.Source, descendant, change.Actor) {
				return false
			}
		}
	}
	return true
}

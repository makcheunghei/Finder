// Package policy evaluates the same path grants for every Finder transport.
package policy

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"strings"
)

type Action uint8

const (
	View Action = 1 << iota
	Download
	Create
	Modify
	Delete
	All          = View | Download | Create | Modify | Delete
	writeActions = Create | Modify | Delete
)

type Rights struct {
	View     bool `json:"view"`
	Download bool `json:"download"`
	Create   bool `json:"create"`
	Modify   bool `json:"modify"`
	Delete   bool `json:"delete"`
}

func (r Rights) Mask() Action {
	var mask Action
	for action, enabled := range map[Action]bool{
		View: r.View, Download: r.Download, Create: r.Create, Modify: r.Modify, Delete: r.Delete,
	} {
		if enabled {
			mask |= action
		}
	}
	return mask
}

func (a Action) Rights() Rights {
	return Rights{a&View != 0, a&Download != 0, a&Create != 0, a&Modify != 0, a&Delete != 0}
}

type Principal struct {
	UserID   string
	Username string
	Admin    bool
}

type Scope struct {
	Name        string `json:"name"`
	Path        string `json:"scope"`
	Permissions Rights `json:"permissions"`
}

// Source exposes the physical constraints used by policy.
type Source struct {
	ReadOnly bool
	Check    func(relative string) error
}

type Policy struct {
	DB      *sql.DB
	Sources map[string]Source
}

var (
	ErrDenied      = errors.New("path action denied")
	ErrInvalidPath = errors.New("invalid source path")
)

// CanonicalPath accepts API paths with a leading slash. Callers never resolve
// aliases against grants. The filesystem adapter enforces its own root boundary.
func CanonicalPath(value string) (string, error) {
	if value == "" || value == "/" {
		return "/", nil
	}
	relative, ok := strings.CutPrefix(value, "/")
	if !ok || relative == "." || !fs.ValidPath(relative) || strings.ContainsAny(relative, "\\\x00") {
		return "", ErrInvalidPath
	}
	return value, nil
}

func ancestor(parent, target string) bool {
	return parent == "/" || parent == target || strings.HasPrefix(target, parent+"/")
}

type grant struct {
	Scope
	mask   Action
	direct bool
	base   bool
	deny   bool
	all    bool
}

type rules struct {
	bySource      map[string]map[string][]grant
	denyByDefault map[string]bool
}

type ruleReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func loadRules(ctx context.Context, db ruleReader, who Principal) (rules, error) {
	// One SQLite statement gives entry-point projection and access checks a
	// consistent snapshot of memberships, path rules and source defaults.
	rows, err := db.QueryContext(ctx, `
SELECT a.source, a.path, a.rights, a.user_id IS NOT NULL, a.is_scope, a.deny, 0, 0
FROM path_acls AS a
WHERE a.user_id = ? OR a.group_id IN (SELECT group_id FROM group_members WHERE user_id = ?)
UNION ALL
SELECT source, path, 0, 0, 0, 0, 1, 0 FROM path_acl_policies WHERE deny_all = 1
UNION ALL
SELECT source, '/', 0, 0, 0, 0, 0, 1 FROM source_acl_settings WHERE deny_by_default = 1`, who.UserID, who.UserID)
	if err != nil {
		return rules{}, err
	}
	defer rows.Close()
	result := rules{bySource: make(map[string]map[string][]grant), denyByDefault: make(map[string]bool)}
	for rows.Next() {
		var g grant
		var defaultDeny bool
		if err := rows.Scan(&g.Name, &g.Path, &g.mask, &g.direct, &g.base, &g.deny, &g.all, &defaultDeny); err != nil {
			return rules{}, err
		}
		if canonical, err := CanonicalPath(g.Path); err != nil || canonical != g.Path {
			return rules{}, errors.New("invalid stored ACL path")
		}
		if defaultDeny {
			result.denyByDefault[g.Name] = true
		} else {
			if result.bySource[g.Name] == nil {
				result.bySource[g.Name] = make(map[string][]grant)
			}
			result.bySource[g.Name][g.Path] = append(result.bySource[g.Name][g.Path], g)
		}
	}
	return result, rows.Err()
}

func (r rules) effective(who Principal, name, target string, readOnly bool) Action {
	if who.UserID == "" {
		return 0
	}
	var base, ceiling, denied Action
	var depth int
	var direct bool
	if who.Admin {
		base = All
	}
	byPath := r.bySource[name]
	for current := target; ; {
		for _, g := range byPath[current] {
			switch {
			case g.all:
				return 0
			case g.base:
				base |= g.mask
			case g.deny:
				denied |= g.mask
			default:
				n := len(current)
				switch {
				case n > depth || n == depth && g.direct && !direct:
					depth, direct, ceiling = n, g.direct, g.mask
				case n == depth && g.direct == direct:
					ceiling &= g.mask
				}
			}
		}
		if current == "/" {
			break
		}
		if slash := strings.LastIndexByte(current, '/'); slash > 0 {
			current = current[:slash]
		} else {
			current = "/"
		}
	}
	if depth != 0 {
		base &= ceiling
	} else if r.denyByDefault[name] {
		return 0
	}
	base &^= denied
	if readOnly {
		base &^= writeActions
	}
	return base
}

// Grant narrows the actions available to a delegated principal.
type Grant interface {
	Allows(source, path string, action Action) bool
}

// Authorize checks an existing path under the current account and path ACLs.
// Explicit child allow rules take precedence over parent allow rules within
// the account ceiling. Direct rules win over groups at the same path.
// Inherited denies and the physical read-only restriction always apply.
func (p Policy) Authorize(ctx context.Context, who Principal, name, target string, action Action) error {
	return p.authorize(ctx, who, name, target, action, nil)
}

// AuthorizeGrant also requires the delegated grant to cover every action.
func (p Policy) AuthorizeGrant(ctx context.Context, who Principal, name, target string, action Action, grant Grant) error {
	if grant == nil {
		return ErrDenied
	}
	return p.authorize(ctx, who, name, target, action, grant)
}

func (p Policy) authorize(ctx context.Context, who Principal, name, target string, action Action, grant Grant) error {
	source, ok := p.Sources[name]
	target, err := CanonicalPath(target)
	if err != nil || !ok || action == 0 || action&^All != 0 ||
		grant != nil && !grant.Allows(name, target, action) {
		return ErrDenied
	}
	rules, err := loadRules(ctx, p.DB, who)
	if err != nil {
		return err
	}
	if rules.effective(who, name, target, source.ReadOnly)&action != action {
		return ErrDenied
	}
	relative := strings.TrimPrefix(target, "/")
	if relative == "" {
		relative = "."
	}
	if err := source.Check(relative); err != nil {
		return errors.Join(ErrDenied, err)
	}
	return nil
}

// Scopes exposes entry points and their current rights to Web and Apple. A
// restricted descendant does not enlarge the rights advertised at its parent.
func (p Policy) Scopes(ctx context.Context, who Principal, sources []string) ([]Scope, error) {
	snapshot, err := p.Snapshot(ctx, who)
	if err != nil {
		return nil, err
	}
	result := make([]Scope, 0, len(sources))
	for _, name := range sources {
		if scope, ok := snapshot.Scope(name); ok {
			result = append(result, scope)
		}
	}
	return result, nil
}

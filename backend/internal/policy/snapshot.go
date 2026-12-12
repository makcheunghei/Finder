package policy

import (
	"context"
	"database/sql"
	"strings"
)

// Snapshot evaluates every path in a request against one set of scope and ACL
// rows. Its methods are pathname authorization only. Filesystem callers must
// still use a confined open or stat.
type Snapshot struct {
	who     Principal
	rules   rules
	sources map[string]snapshotSource
}

type snapshotSource struct {
	readOnly bool
	scope    Scope
}

func (p Policy) Snapshot(ctx context.Context, who Principal) (*Snapshot, error) {
	return p.snapshot(ctx, p.DB, who)
}

// SnapshotTx evaluates policy and caller state in the same database snapshot.
func (p Policy) SnapshotTx(ctx context.Context, tx *sql.Tx, who Principal) (*Snapshot, error) {
	return p.snapshot(ctx, tx, who)
}

func (p Policy) snapshot(ctx context.Context, db ruleReader, who Principal) (*Snapshot, error) {
	rules, err := loadRules(ctx, db, who)
	if err != nil {
		return nil, err
	}
	snapshot := &Snapshot{who: who, rules: rules, sources: make(map[string]snapshotSource, len(p.Sources))}
	for name, source := range p.Sources {
		entry := rules.entry(who, name, source.ReadOnly, View)
		if entry.Path == "" {
			entry = rules.entry(who, name, source.ReadOnly, Download)
		}
		snapshot.sources[name] = snapshotSource{readOnly: source.ReadOnly, scope: entry}
	}
	return snapshot, nil
}

func (r rules) entry(who Principal, name string, readOnly bool, action Action) Scope {
	entry := Scope{Name: name}
	if root := r.effective(who, name, "/", readOnly); root&action != 0 {
		entry.Path, entry.Permissions = "/", root.Rights()
		return entry
	}
	for target := range r.bySource[name] {
		if entry.Path != "" && (len(target) > len(entry.Path) || len(target) == len(entry.Path) && target >= entry.Path) {
			continue
		}
		if mask := r.effective(who, name, target, readOnly); mask&action != 0 {
			entry.Path, entry.Permissions = target, mask.Rights()
		}
	}
	return entry
}

// Scope returns the source entry point projected to Web and Apple clients.
func (s *Snapshot) Scope(name string) (Scope, bool) {
	source, ok := s.sources[name]
	return source.scope, ok && source.scope.Permissions.View
}

// Rights returns current rights on a canonical source path, including paths
// that may no longer exist on disk. The projected source alias limits access.
func (s *Snapshot) Rights(name, canonical string) Action {
	source, ok := s.sources[name]
	if !ok || source.scope.Path == "" || !ancestor(source.scope.Path, canonical) {
		return 0
	}
	if path, err := CanonicalPath(canonical); err != nil || path != canonical {
		return 0
	}
	return s.rules.effective(s.who, name, canonical, source.readOnly)
}

// Resolve translates a user-relative path and checks the requested action.
// For a scope of /team, / is /team and /reports is /team/reports.
func (s *Snapshot) Resolve(name, clientPath string, action Action) (string, error) {
	clientPath, err := CanonicalPath(clientPath)
	if err != nil {
		return "", err
	}
	scope := s.sources[name].scope
	if scope.Path == "" || action == 0 || action&^All != 0 {
		return "", ErrDenied
	}
	canonical := scope.Path
	if clientPath != "/" {
		canonical = strings.TrimSuffix(scope.Path, "/") + clientPath
	}
	if s.Rights(name, canonical)&action != action {
		return "", ErrDenied
	}
	return canonical, nil
}

// ClientPath projects canonical back into the client's scope, independent of
// filesystem existence and path permissions. Call Rights before disclosure.
func (s *Snapshot) ClientPath(name, canonical string) (string, error) {
	if path, err := CanonicalPath(canonical); err != nil || path != canonical {
		return "", ErrInvalidPath
	}
	scope := s.sources[name].scope
	if scope.Path == "" || !ancestor(scope.Path, canonical) {
		return "", ErrDenied
	}
	if canonical == scope.Path {
		return "/", nil
	}
	return strings.TrimPrefix(canonical, strings.TrimSuffix(scope.Path, "/")), nil
}

package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/store"
)

// Administrators manage rules within a currently visible source scope. A
// child's rule may deny reads on that child without making the rule uneditable.
func mcpACLPath(acl *policy.Snapshot, name, clientPath string) (string, error) {
	if name == "" || !strings.HasPrefix(clientPath, "/") {
		return "", mcpErr("INVALID_ARGUMENT", "A source and absolute path are required.")
	}
	if _, err := policy.CanonicalPath(clientPath); err != nil {
		return "", mcpBrowseError(err)
	}
	root, err := acl.Resolve(name, "/", policy.View)
	if err != nil {
		return "", mcpBrowseError(err)
	}
	if clientPath == "/" {
		return root, nil
	}
	return strings.TrimSuffix(root, "/") + clientPath, nil
}

func (a *App) mcpGetAccessRules(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	name, clientPath := mcpBrowseString(args, "source"), mcpBrowseString(args, "path")
	_, acl, err := a.mcpBrowseCurrent(ctx, grant, mcpBrowseAdmin)
	if err != nil {
		return nil, err
	}
	canonical, err := mcpACLPath(acl, name, clientPath)
	if err != nil {
		return nil, err
	}
	result, err := a.mcpReadAccessRules(ctx, name, canonical, clientPath)
	if err != nil {
		return nil, err
	}
	_, fresh, err := a.mcpBrowseCurrent(ctx, grant, mcpBrowseAdmin)
	if err != nil {
		return nil, err
	}
	if target, err := mcpACLPath(fresh, name, clientPath); err != nil || target != canonical {
		return nil, mcpBrowseError(policy.ErrDenied)
	}
	return result, nil
}

func (a *App) mcpReadAccessRules(ctx context.Context, name, canonical, clientPath string) (map[string]any, error) {
	tx, err := a.db.Reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var denyAll, sourceDeny, explicit bool
	err = tx.QueryRowContext(ctx, `
SELECT coalesce(p.deny_all, 0), coalesce(s.deny_by_default, 0), p.path IS NOT NULL
FROM (SELECT ? AS source, ? AS path) AS target
LEFT JOIN path_acl_policies p ON p.source=target.source AND p.path=target.path
LEFT JOIN source_acl_settings s ON s.source=target.source`, name, canonical).Scan(&denyAll, &sourceDeny, &explicit)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
SELECT a.deny, a.user_id IS NOT NULL, coalesce(u.username, g.name)
FROM path_acls a LEFT JOIN users u ON u.id=a.user_id LEFT JOIN groups g ON g.id=a.group_id
WHERE a.source=? AND a.path=? AND a.is_scope=0
ORDER BY coalesce(u.username, g.name)`, name, canonical)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	allow := map[string][]string{"users": {}, "groups": {}}
	deny := map[string][]string{"users": {}, "groups": {}}
	for rows.Next() {
		var denied, user bool
		var label string
		if err := rows.Scan(&denied, &user, &label); err != nil {
			return nil, err
		}
		subjects := allow
		if denied {
			subjects = deny
		}
		key := "groups"
		if user {
			key = "users"
		}
		subjects[key] = append(subjects[key], label)
		explicit = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return map[string]any{
		"source": name, "path": clientPath, "allow": allow, "deny": deny,
		"deny_all": denyAll, "explicit": explicit, "source_deny_by_default": sourceDeny,
	}, nil
}

func (a *App) mcpSetAccessRule(ctx context.Context, grant mcpGrant, args map[string]any) (map[string]any, error) {
	id := mcpBrowseString(args, "request_id")
	if canonical, err := jobs.CanonicalID(id); err != nil || canonical != id {
		return nil, mcpErr("INVALID_ARGUMENT", "request_id must be a canonical UUID.")
	}
	name, clientPath := mcpBrowseString(args, "source"), mcpBrowseString(args, "path")
	subject, _ := args["subject"].(map[string]any)
	kind, label := mcpBrowseString(subject, "type"), mcpBrowseString(subject, "name")
	permissions := mcpBrowseString(args, "permissions")
	if kind != "user" && kind != "group" || label == "" ||
		permissions != "allow" && permissions != "deny" && permissions != "inherit" {
		return nil, mcpErr("INVALID_ARGUMENT", "Provide a named user or group and a permission rule.")
	}
	if !grant.Actor.Admin || !grant.Scopes[mcpBrowseAdmin] {
		return nil, mcpErr("FORBIDDEN", "The current grant does not permit this operation.")
	}
	result := map[string]any{
		"source": name, "path": clientPath, "permissions": permissions,
		"subject": map[string]any{"type": kind, "name": label},
	}
	err := store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		current, err := a.mcpCurrentTx(ctx, tx, grant.ID)
		if err != nil {
			return err
		}
		if current.Actor.UserID != grant.Actor.UserID {
			return mcpErr("FORBIDDEN", "The Finder grant has changed.")
		}
		// The IMMEDIATE writer already excludes competing policy updates on
		// the main DB. The existing policy reads the latest committed rows.
		acl, err := a.mcpBrowseSnapshot(ctx, current, mcpBrowseAdmin)
		if err != nil {
			return err
		}
		canonical, err := mcpACLPath(acl, name, clientPath)
		if err != nil {
			return err
		}
		var subjectID string
		query := "SELECT id FROM users WHERE username=?"
		if kind == "group" {
			query = "SELECT CAST(id AS TEXT) FROM groups WHERE name=?"
		}
		if err := tx.QueryRowContext(ctx, query, label).Scan(&subjectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return mcpErr("NOT_FOUND", "The Finder subject does not exist.")
			}
			return err
		}
		data, err := json.Marshal([]string{name, clientPath, canonical, kind, label, subjectID, permissions})
		if err != nil {
			return err
		}
		hash := digest(data)
		var previous string
		err = tx.QueryRowContext(ctx, `
SELECT request_hash FROM finder_mcp_acl_requests WHERE grant_id=? AND request_id=?`, current.ID, id).Scan(&previous)
		switch {
		case err == nil && previous == hash:
			return nil
		case err == nil:
			return mcpErr("CONFLICT", "request_id was used for another access rule.")
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if err := mcpPersistACLRule(ctx, tx, name, canonical, kind, subjectID, permissions); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
INSERT INTO finder_mcp_acl_requests(grant_id,request_id,request_hash) VALUES(?,?,?)`, current.ID, id, hash)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func mcpPersistACLRule(ctx context.Context, tx *sql.Tx, name, canonical, kind, subjectID, permissions string) error {
	// Column names come from the fixed subject kinds, and every value binds
	// as a parameter. The existing is_scope entry is left independent.
	column := "user_id"
	if kind == "group" {
		column = "group_id"
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM path_acls WHERE source=? AND path=? AND is_scope=0 AND "+column+"=?", name, canonical, subjectID); err != nil {
		return err
	}
	if permissions == "inherit" {
		return nil
	}
	_, err := tx.ExecContext(ctx,
		"INSERT INTO path_acls(source,path,"+column+",rights,deny) VALUES(?,?,?,?,?)",
		name, canonical, subjectID, int(policy.All), permissions == "deny")
	return err
}

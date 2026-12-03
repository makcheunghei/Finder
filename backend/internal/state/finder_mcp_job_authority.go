package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
)

// Grants are opaque references to server-side authorization records, never bearer tokens.
// Keep the reference in the same transaction as the work it authorizes.
func ensureFinderJobAuthority() error {
	_, err := sqlDb.DB().Exec(`CREATE TABLE IF NOT EXISTS finder_mcp_job_auth (
		job TEXT PRIMARY KEY, owner TEXT NOT NULL, refs TEXT NOT NULL, policy TEXT NOT NULL
	)`)
	return err
}

type finderJobAuthority struct {
	owner   uint64
	ref     string
	binding string
	policy  string
}

type finderJobAuthorityKey struct{}

type finderJobPathCheck = func(operation, source, logicalPath string) error

var finderJobGrantLoader func(context.Context, uint64, string) (finderJobPathCheck, error)

func RegisterFinderJobGrantLoader(load func(context.Context, uint64, string) (finderJobPathCheck, error)) {
	finderJobGrantLoader = load
}

type finderJobVerifiedGrant struct {
	owner uint64
	ref   string
	check finderJobPathCheck
}
type finderJobVerifiedKey struct{}
type finderJobStoredGrant struct {
	Ref     string `json:"ref"`
	Binding string `json:"binding"`
}

var finderReindexExecutor JobExecutor

func RegisterFinderReindexExecutor(executor JobExecutor) { finderReindexExecutor = executor }

func loadFinderJobAuthority(owner uint64, job string) (finderJobAuthority, error) {
	a := finderJobAuthority{owner: owner}
	var refs string
	err := sqlDb.DB().QueryRow("SELECT refs,policy FROM finder_mcp_job_auth WHERE job=? AND owner=?", job, fmt.Sprint(owner)).Scan(&refs, &a.policy)
	if errors.Is(err, sql.ErrNoRows) {
		return a, nil
	}
	if err == nil {
		var saved finderJobStoredGrant
		err = json.Unmarshal([]byte(refs), &saved)
		if err == nil {
			if saved.Ref == "" {
				return a, ErrFinderPermission
			}
			a.ref, a.binding = saved.Ref, saved.Binding
		}
	}
	return a, err
}

func (a finderJobAuthority) withRef(ref string) finderJobAuthority {
	if ref != "" && a.ref == "" {
		a.ref = ref
	}
	return a
}

func (a finderJobAuthority) save(tx *sql.Tx, job string) error {
	if a.ref == "" {
		return nil
	}
	refs, err := json.Marshal(finderJobStoredGrant{Ref: a.ref, Binding: a.binding})
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO finder_mcp_job_auth(job,owner,refs,policy) VALUES(?,?,?,?)
		ON CONFLICT(job) DO UPDATE SET refs=excluded.refs WHERE owner=excluded.owner`,
		job, fmt.Sprint(a.owner), string(refs), a.policy)
	return err
}

func (a finderJobAuthority) context(ctx context.Context) context.Context {
	return context.WithValue(ctx, finderJobAuthorityKey{}, a)
}

func finderJobAuthorityFrom(ctx context.Context) finderJobAuthority {
	a, _ := ctx.Value(finderJobAuthorityKey{}).(finderJobAuthority)
	return a
}

// Refresh outside filesystem locks and SQLite transactions. All local path
// checks in a phase reuse the verified principal, including large tree walks.
func RefreshFinderJobAuthorization(ctx context.Context) (context.Context, error) {
	a := finderJobAuthorityFrom(ctx)
	if a.ref == "" {
		return ctx, ctx.Err()
	}
	if finderJobGrantLoader == nil {
		return ctx, ErrFinderPermission
	}
	check, err := finderJobGrantLoader(ctx, a.owner, a.ref)
	if err != nil {
		return ctx, errors.Join(ErrFinderPermission, err)
	}
	if check == nil {
		return ctx, ErrFinderPermission
	}
	return context.WithValue(ctx, finderJobVerifiedKey{}, finderJobVerifiedGrant{a.owner, a.ref, check}), nil
}

func finderJobAuthorizationContext(ctx context.Context, a finderJobAuthority) (context.Context, error) {
	ctx = a.context(ctx)
	verified, _ := ctx.Value(finderJobVerifiedKey{}).(finderJobVerifiedGrant)
	if a.ref == "" || verified.owner == a.owner && verified.ref == a.ref && verified.check != nil {
		return ctx, ctx.Err()
	}
	return RefreshFinderJobAuthorization(ctx)
}

func FinderMCPJobContext(ctx context.Context, owner uint64, ref string) (context.Context, error) {
	if ref == "" {
		return ctx, ErrFinderPermission
	}
	return finderJobAuthorizationContext(ctx, finderJobAuthority{owner: owner}.withRef(ref))
}

func AuthorizeFinderJobPath(ctx context.Context, operation, source, logicalPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a := finderJobAuthorityFrom(ctx)
	if a.ref == "" {
		return nil
	}
	verified, _ := ctx.Value(finderJobVerifiedKey{}).(finderJobVerifiedGrant)
	if verified.owner != a.owner || verified.ref != a.ref || verified.check == nil {
		return ErrFinderPermission
	}
	return verified.check(operation, source, logicalPath)
}

// Used for authority checks on children found by a directory scan or in a private stage.
func authorizeFinderJobTree(ctx context.Context, source, relative, physical string, ops ...string) error {
	if finderJobAuthorityFrom(ctx).ref == "" {
		return nil
	}
	return filepath.WalkDir(physical, func(name string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		child, err := filepath.Rel(physical, name)
		if err != nil {
			return err
		}
		for _, op := range ops {
			if err := AuthorizeFinderJobPath(ctx, op, source, path.Join(relative, filepath.ToSlash(child))); err != nil {
				return err
			}
		}
		return nil
	})
}

func authorizeFinderJobTarget(ctx context.Context, kind string, t CopyTarget) error {
	if finderJobAuthorityFrom(ctx).ref == "" {
		return nil
	}
	check := func(source, relative string, ops ...string) error {
		for _, op := range ops {
			if err := AuthorizeFinderJobPath(ctx, op, source, relative); err != nil {
				return err
			}
		}
		return nil
	}
	switch kind {
	case "copy", "extract":
		if err := check(t.FromSource, t.FromPath, "read"); err != nil {
			return err
		}
		return check(t.ToSource, t.ToPath, "create")
	case "archive":
		for _, relative := range t.Paths {
			if err := check(t.FromSource, relative, "read"); err != nil {
				return err
			}
		}
		return check(t.ToSource, t.ToPath, "create")
	case "move", "rename":
		if err := check(t.FromSource, t.FromPath, "read", "modify", "delete"); err != nil {
			return err
		}
		return check(t.ToSource, t.ToPath, "create")
	case "trash":
		return check(t.FromSource, t.FromPath, "delete")
	case "purge", "empty":
		return check(t.FromSource, t.FromPath, "delete", "purge")
	case "restore":
		if err := check(t.FromSource, t.FromPath, "read"); err != nil {
			return err
		}
		return check(t.ToSource, t.ToPath, "create")
	case "mkdir", "create", "upload":
		return check(t.ToSource, t.ToPath, "create")
	case "reindex":
		return check(t.FromSource, t.FromPath, "admin")
	case "pin", "unpin", "shortcut", "tag":
		return check(t.FromSource, t.FromPath, "modify")
	default:
		return ErrFinderPermission
	}
}

func finderScopedJobTarget(j CopyJob, ordinal int) (CopyTarget, error) {
	t := j.targets[ordinal]
	p, err := readCopyPart(j.ID, ordinal)
	if err != nil {
		return t, err
	}
	t = transferTarget(t, p)
	if j.Kind == "restore" {
		var dest string
		err = sqlDb.DB().QueryRow("SELECT destination FROM finder_command_parts WHERE job=? AND ordinal=?", j.ID, ordinal).Scan(&dest)
		if dest != "" {
			t.ToPath = dest
		}
	}
	return t, err
}

// Recheck the original and actual destinations. A retargeted item or a pending
// undo is never visible solely because it shares the caller's account.
func authorizeFinderJob(ctx context.Context, j CopyJob, operation string) error {
	return authorizeFinderJobWithParent(ctx, j, operation, true)
}

func authorizeFinderJobWithParent(ctx context.Context, j CopyJob, operation string, allowParent bool) error {
	if len(j.targets) == 0 && allowParent {
		var parent string
		err := sqlDb.DB().QueryRow("SELECT parent FROM finder_job_dependencies WHERE job=?", j.ID).Scan(&parent)
		if err != nil {
			return ErrFinderPermission
		}
		p, err := getCopy(finderJobAuthorityFrom(ctx).owner, parent)
		if err != nil {
			return ErrFinderPermission
		}
		if operation == "control" && j.Kind == "restore" {
			for _, target := range p.targets {
				target.ToSource, target.ToPath = target.FromSource, target.FromPath
				if err := authorizeFinderJobTarget(ctx, "restore", target); err != nil {
					return err
				}
			}
			return nil
		}
		return authorizeFinderJobWithParent(ctx, p, operation, false)
	}
	if len(j.targets) == 0 {
		return ErrFinderPermission
	}
	for i, original := range j.targets {
		t, err := finderScopedJobTarget(j, i)
		if err != nil {
			return err
		}
		for _, target := range []CopyTarget{original, t} {
			if operation == "control" {
				err = authorizeFinderJobTarget(ctx, j.Kind, target)
			} else {
				err = authorizeFinderJobVisibility(ctx, j, target, i)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func authorizeFinderJobVisibility(ctx context.Context, j CopyJob, t CopyTarget, ordinal int) error {
	u, err := GetUserByID(finderJobAuthorityFrom(ctx).owner)
	if err != nil {
		return ErrFinderPermission
	}
	check := func(source, relative string) error {
		if relative == "" {
			return nil
		}
		if err := AuthorizeFinderJobPath(ctx, "read-tree", source, relative); err != nil {
			return err
		}
		if relative == "/" {
			return nil
		}
		e, err := jobEntry(&u, source, relative)
		if err != nil {
			return err
		}
		if _, err := os.Lstat(e.real); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		return authorizeFinderJobTree(ctx, source, relative, e.real, "read")
	}
	for _, p := range t.Paths {
		if err := check(t.FromSource, p); err != nil {
			return err
		}
	}
	if err := check(t.FromSource, t.FromPath); err != nil {
		return err
	}
	if err := check(t.ToSource, t.ToPath); err != nil {
		return err
	}
	if j.Kind == "trash" || j.Kind == "purge" || j.Kind == "restore" || j.Kind == "empty" {
		var id string
		if err := sqlDb.DB().QueryRow("SELECT trash_id FROM finder_command_parts WHERE job=? AND ordinal=?", j.ID, ordinal).Scan(&id); err != nil {
			return err
		}
		item, err := getTrash(id)
		if err == nil && item.State == "trashed" {
			return authorizeFinderJobTree(ctx, item.Source, item.Path, item.Vault, "read")
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return nil
}

func AuthorizeFinderMCPJob(ctx context.Context, owner uint64, ref string, j CopyJob, action string) error {
	if ref == "" {
		return ErrFinderPermission
	}
	ctx, err := FinderMCPJobContext(ctx, owner, ref)
	if err != nil {
		return err
	}
	if action == "submission" {
		return authorizeFinderJob(ctx, j, "control")
	}
	if err := authorizeFinderJob(ctx, j, "read"); err != nil {
		return err
	}
	if action != "" && action != "cancel" && action != "pause" {
		if err := FinderMCPJobControlBinding(owner, ref, j.ID); err != nil {
			return err
		}
		return authorizeFinderJob(ctx, j, "control")
	}
	return nil
}

func finderJobPolicyChoice(policy, family string) string {
	switch policy {
	case "rename":
		return "keepBoth"
	case "skip":
		return "skip"
	case "overwrite":
		return "replace"
	case "merge":
		if family == "directory/directory" {
			return "merge"
		}
	}
	return ""
}

func finderJobValidPolicy(policy string) bool {
	return slices.Contains([]string{"", "error", "rename", "skip", "overwrite", "merge"}, policy)
}

func AuthorizeFinderMCPJobSubmission(ctx context.Context, u *users.User, ref, kind string, items []CopyTarget) error {
	if ref == "" || len(items) == 0 {
		return ErrFinderPermission
	}
	ctx, err := FinderMCPJobContext(ctx, u.ID, ref)
	if err != nil {
		return err
	}
	for _, t := range items {
		if err := authorizeFinderJobSubmissionTarget(ctx, u, kind, t); err != nil {
			return err
		}
	}
	return nil
}

func authorizeFinderJobSubmissionTarget(ctx context.Context, u *users.User, kind string, t CopyTarget) error {
	if finderJobAuthorityFrom(ctx).ref == "" {
		return nil
	}
	switch kind {
	case "purge", "restore":
		item, err := getTrash(t.TrashID)
		if err != nil {
			return err
		}
		if !item.allowed(u) {
			return sql.ErrNoRows
		}
		t.FromSource, t.FromPath, t.ToSource = item.Source, item.Path, item.Source
		if kind == "restore" && t.ToPath == "" {
			t.ToPath = item.Path
		}
	}
	return authorizeFinderJobTarget(ctx, kind, t)
}

// Identity decoding is local. It accepts an expired reference so a newly
// authorized client can resume the same job with an equal grant.
var finderJobGrantIdentity func(uint64, string) (string, error)

func RegisterFinderJobGrantIdentity(identity func(uint64, string) (string, error)) {
	finderJobGrantIdentity = identity
}

func finderJobBinding(owner uint64, ref string) (string, error) {
	if ref == "" {
		return "", nil
	}
	if finderJobGrantIdentity == nil {
		return "", ErrFinderPermission
	}
	binding, err := finderJobGrantIdentity(owner, ref)
	if err != nil || binding == "" {
		return "", ErrFinderPermission
	}
	return binding, nil
}

func sameFinderJobAuthority(a, b finderJobAuthority) bool {
	return a.owner == b.owner && a.binding == b.binding && a.policy == b.policy && a.ref == b.ref
}

func finderJobControlAuthority(ctx context.Context, owner uint64, id, ref string) (context.Context, finderJobAuthority, finderJobAuthority, error) {
	if err := ensureFinderJobAuthority(); err != nil {
		return ctx, finderJobAuthority{}, finderJobAuthority{}, err
	}
	prior, err := loadFinderJobAuthority(owner, id)
	if err != nil {
		return ctx, prior, prior, err
	}
	next := prior
	if ref != "" {
		binding, err := finderJobBinding(owner, ref)
		if err != nil {
			return ctx, prior, next, err
		}
		if prior.ref != "" && prior.binding != binding {
			return ctx, prior, next, ErrFinderPermission
		}
		next.ref, next.binding = ref, binding
	}
	ctx, err = finderJobAuthorizationContext(ctx, next)
	return ctx, prior, next, err
}

func validateFinderJobControlAuthority(ctx context.Context, owner uint64, j CopyJob, prior, next finderJobAuthority) error {
	if next.ref == "" {
		return nil
	}
	saved, err := loadFinderJobAuthority(owner, j.ID)
	if err != nil {
		return err
	}
	if !sameFinderJobAuthority(saved, prior) {
		return ErrCopyAction
	}
	return authorizeFinderJob(ctx, j, "control")
}

// Keep the shared lock around the visible filesystem mutation only. The
// conditional writer uses TryLock, so it does not queue behind active readers.
func finderCommitMutation(commit func() error) error {
	FinderMutationBarrier.RLock()
	defer FinderMutationBarrier.RUnlock()
	return commit()
}

// Validate relative links against their prospective destination. Walking a
// private stage never follows the links or resolves them relative to the vault.
func authorizeFinderJobLinks(ctx context.Context, source, relative, physical string) error {
	if finderJobAuthorityFrom(ctx).ref == "" {
		return nil
	}
	return filepath.WalkDir(physical, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.Type()&fs.ModeSymlink == 0 {
			return err
		}
		link, err := os.Readlink(name)
		if err != nil {
			return err
		}
		if filepath.IsAbs(link) {
			return ErrFinderPermission
		}
		child, err := filepath.Rel(physical, name)
		if err != nil {
			return err
		}
		destination := path.Join(relative, filepath.ToSlash(child))
		resolved, err := finderJobLinkTarget(destination, link)
		if err != nil {
			return err
		}
		return AuthorizeFinderJobPath(ctx, "read", source, resolved)
	})
}

func finderJobLinkTarget(logicalPath, link string) (string, error) {
	if filepath.IsAbs(link) {
		return "", ErrFinderPermission
	}
	base := strings.TrimPrefix(path.Dir(logicalPath), "/")
	relative := filepath.Join(filepath.FromSlash(base), link)
	if !filepath.IsLocal(relative) {
		return "", ErrFinderPermission
	}
	return path.Join("/", filepath.ToSlash(relative)), nil
}

func FinderMCPJobControlBinding(owner uint64, ref, id string) error {
	current, err := loadFinderJobAuthority(owner, id)
	if err != nil {
		return err
	}
	if current.ref == "" {
		return nil
	}
	binding, err := finderJobBinding(owner, ref)
	if err != nil || binding != current.binding {
		return ErrFinderPermission
	}
	return nil
}

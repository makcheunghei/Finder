package state

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
)

var ErrFinderPurgeConfirmation = errors.New("an active Finder confirmation is required")

type FinderDeletePreview struct {
	Source  string `json:"source"`
	Path    string `json:"path"`
	TrashID string `json:"trash_id,omitempty"`
	Size    int64  `json:"size"`
	Shares  *int   `json:"shares"`
}

const finderPurgeConfirmationLife = 5 * time.Minute

func ensureFinderPurgeConfirmations() error {
	_, err := sqlDb.DB().Exec(`CREATE TABLE IF NOT EXISTS finder_mcp_purge_confirmation (
		id TEXT PRIMARY KEY, owner TEXT NOT NULL, grant_ref TEXT NOT NULL, targets TEXT NOT NULL,
		snapshot TEXT NOT NULL, expires INTEGER NOT NULL, approved INTEGER NOT NULL DEFAULT 0
	)`)
	return err
}

func finderPurgeTargetSnapshot(ctx context.Context, item FinderTrashItem) (string, error) {
	if err := AuthorizeFinderJobPath(ctx, "purge-tree", item.Source, item.Path); err != nil {
		return "", err
	}
	if err := AuthorizeFinderJobPath(ctx, "delete-tree", item.Source, item.Path); err != nil {
		return "", err
	}
	if !trashSourceAvailable(item) {
		return "", ErrFinderOffline
	}
	match, err := matchesTrashFile(item, item.Vault)
	if err != nil || !match {
		return "", errors.Join(ErrFinderOffline, err)
	}
	hash := sha256.New()
	out := json.NewEncoder(hash)
	if err := out.Encode([]string{item.ID, item.Source, item.Path, item.DeletedAt, item.Root, item.Scope, item.Device, item.Inode}); err != nil {
		return "", err
	}
	err = filepath.WalkDir(item.Vault, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		relative, err := filepath.Rel(item.Vault, name)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		dev, inode, err := finderIdentity(info)
		if err != nil {
			return err
		}
		if dev != item.Device {
			return ErrFinderOffline
		}
		return out.Encode([]any{relative, inode, info.Size(), info.ModTime().UnixNano(), info.Mode()})
	})
	return fmt.Sprintf("%x", hash.Sum(nil)), err
}

func finderPurgePreview(ctx context.Context, u *users.User, ids []string) ([]FinderDeletePreview, string, error) {
	if len(ids) == 0 || len(ids) > 1000 {
		return nil, "", ErrFinderPath
	}
	ids = slices.Clone(ids)
	slices.Sort(ids)
	if len(slices.Compact(slices.Clone(ids))) != len(ids) {
		return nil, "", ErrFinderConflict
	}
	items := make([]FinderDeletePreview, 0, len(ids))
	hash := sha256.New()
	for _, id := range ids {
		if _, err := uuid.Parse(id); err != nil {
			return nil, "", ErrFinderPath
		}
		item, err := getTrash(id)
		if err != nil {
			return nil, "", err
		}
		if !item.allowed(u) || item.State != "trashed" {
			return nil, "", sql.ErrNoRows
		}
		snapshot, err := finderPurgeTargetSnapshot(ctx, item)
		if err != nil {
			return nil, "", err
		}
		fmt.Fprintln(hash, snapshot)
		zero := 0
		items = append(items, FinderDeletePreview{item.Source, item.Path, item.ID, item.Size, &zero})
	}
	return items, fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func PreviewFinderMCPDeletion(ctx context.Context, u *users.User, ref string, targets []CopyTarget, permanent bool) ([]FinderDeletePreview, string, error) {
	if ref == "" || len(targets) == 0 || len(targets) > 1000 {
		return nil, "", ErrFinderPath
	}
	ctx, err := FinderMCPJobContext(ctx, u.ID, ref)
	if err != nil {
		return nil, "", err
	}
	finderOps.Lock()
	defer finderOps.Unlock()
	if permanent {
		ids := make([]string, len(targets))
		for i := range targets {
			ids[i] = targets[i].TrashID
		}
		items, snapshot, err := finderPurgePreview(ctx, u, ids)
		if err != nil {
			return nil, "", err
		}
		if err := ensureFinderPurgeConfirmations(); err != nil {
			return nil, "", err
		}
		data, err := json.Marshal(ids)
		if err != nil {
			return nil, "", err
		}
		id := uuid.NewString()
		now := time.Now()
		if _, err = sqlDb.DB().Exec("DELETE FROM finder_mcp_purge_confirmation WHERE expires<=?", now.Unix()); err != nil {
			return nil, "", err
		}
		_, err = sqlDb.DB().Exec(`INSERT INTO finder_mcp_purge_confirmation(id,owner,grant_ref,targets,snapshot,expires) VALUES(?,?,?,?,?,?)`,
			id, fmt.Sprint(u.ID), ref, data, snapshot, now.Add(finderPurgeConfirmationLife).Unix())
		return items, id, err
	}
	items := make([]FinderDeletePreview, 0, len(targets))
	for _, t := range targets {
		if err := AuthorizeFinderJobPath(ctx, "delete-tree", t.FromSource, t.FromPath); err != nil {
			return nil, "", err
		}
		entry, err := resolveFinderEntry(u, t.FromSource, t.FromPath, false)
		if err != nil {
			return nil, "", err
		}
		bytes, err := treeSizeAndAccess(entry, u, entry.real, nil)
		if err != nil {
			return nil, "", err
		}
		var shares int
		err = sqlDb.DB().QueryRow(`SELECT count(*) FROM shares WHERE source=? AND
			(rtrim(path,'/')=? OR substr(path,1,length(?)+1)=?||'/')
			AND hash NOT IN (SELECT hash FROM finder_disabled_shares)`,
			entry.idx.Path, entry.indexPath, entry.indexPath, entry.indexPath).Scan(&shares)
		if err != nil {
			return nil, "", err
		}
		items = append(items, FinderDeletePreview{Source: t.FromSource, Path: t.FromPath, Size: bytes, Shares: &shares})
	}
	return items, "", nil
}

func FinderMCPPurgeConfirmation(ctx context.Context, u *users.User, id string, approve bool) ([]FinderDeletePreview, error) {
	if _, err := uuid.Parse(id); err != nil {
		return nil, ErrFinderPurgeConfirmation
	}
	if err := ensureFinderPurgeConfirmations(); err != nil {
		return nil, err
	}
	var ref, expected string
	var raw []byte
	var approved bool
	err := sqlDb.DB().QueryRow(`SELECT grant_ref,targets,snapshot,approved FROM finder_mcp_purge_confirmation
		WHERE id=? AND owner=? AND expires>?`, id, fmt.Sprint(u.ID), time.Now().Unix()).Scan(&ref, &raw, &expected, &approved)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrFinderPurgeConfirmation
	}
	if err != nil {
		return nil, err
	}
	if ref == "" || approved {
		return nil, ErrFinderPurgeConfirmation
	}
	var ids []string
	if err = json.Unmarshal(raw, &ids); err != nil {
		return nil, err
	}
	ctx, err = FinderMCPJobContext(ctx, u.ID, ref)
	if err != nil {
		return nil, err
	}
	finderOps.Lock()
	defer finderOps.Unlock()
	items, current, err := finderPurgePreview(ctx, u, ids)
	if err != nil {
		return nil, err
	}
	if current != expected {
		return nil, ErrFinderPurgeConfirmation
	}
	if approve {
		update, err := sqlDb.DB().Exec(`UPDATE finder_mcp_purge_confirmation SET approved=1
			WHERE id=? AND owner=? AND expires>? AND approved=0`, id, fmt.Sprint(u.ID), time.Now().Unix())
		if err != nil {
			return nil, err
		}
		count, err := update.RowsAffected()
		if err != nil {
			return nil, err
		}
		if count != 1 {
			return nil, ErrFinderPurgeConfirmation
		}
	}
	return items, nil
}

func finderPurgeGuards(ctx context.Context, u *users.User, items []CopyTarget) ([]string, string, error) {
	guards := make([]string, len(items))
	sorted := make([]int, len(items))
	for i, target := range items {
		item, err := getTrash(target.TrashID)
		if err != nil {
			return nil, "", err
		}
		if !item.allowed(u) || item.State != "trashed" {
			return nil, "", sql.ErrNoRows
		}
		guards[i], err = finderPurgeTargetSnapshot(ctx, item)
		if err != nil {
			return nil, "", err
		}
		sorted[i] = i
	}
	slices.SortFunc(sorted, func(a, b int) int {
		switch {
		case items[a].TrashID < items[b].TrashID:
			return -1
		case items[a].TrashID > items[b].TrashID:
			return 1
		default:
			return 0
		}
	})
	hash := sha256.New()
	for _, i := range sorted {
		fmt.Fprintln(hash, guards[i])
	}
	return guards, fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func consumeFinderPurgeConfirmation(tx *sql.Tx, owner uint64, id, snapshot string) error {
	if _, err := uuid.Parse(id); err != nil {
		return ErrFinderPurgeConfirmation
	}
	result, err := tx.Exec(`DELETE FROM finder_mcp_purge_confirmation WHERE id=? AND owner=? AND snapshot=? AND expires>? AND approved=1`,
		id, fmt.Sprint(owner), snapshot, time.Now().Unix())
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count != 1 {
		return ErrFinderPurgeConfirmation
	}
	return err
}

func FinderMCPTrashVisible(ctx context.Context, u *users.User, ref string, item FinderTrashItem) error {
	if ref == "" || !item.allowed(u) || item.State != "trashed" {
		return ErrFinderPermission
	}
	ctx, err := FinderMCPJobContext(ctx, u.ID, ref)
	if err != nil {
		return err
	}
	return AuthorizeFinderJobPath(ctx, "read-tree", item.Source, item.Path)
}

func MakeFinderMCPDirectory(ctx context.Context, u *users.User, ref, source, relative string, recursive bool) error {
	if ref == "" || !jobPath(relative) {
		return ErrFinderPath
	}
	ctx, err := FinderMCPJobContext(ctx, u.ID, ref)
	if err != nil {
		return err
	}
	finderOps.Lock()
	defer finderOps.Unlock()
	var missing []string
	for candidate := relative; candidate != "/"; candidate = filepath.Dir(candidate) {
		entry, err := jobEntry(u, source, candidate)
		if err != nil {
			return err
		}
		info, err := os.Lstat(entry.real)
		if err == nil {
			if !info.IsDir() {
				return ErrFinderConflict
			}
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := AuthorizeFinderJobPath(ctx, "create", source, candidate); err != nil {
			return err
		}
		missing = append(missing, candidate)
		if !recursive {
			break
		}
	}
	if err := AuthorizeFinderJobPath(ctx, "create", source, relative); err != nil {
		return err
	}
	for i := len(missing) - 1; i >= 0; i-- {
		candidate := missing[i]
		entry, err := resolveFinderEntry(u, source, candidate, true)
		if err != nil {
			return err
		}
		root, rel, err := scopeRoot(entry)
		if err != nil {
			return err
		}
		err = func() error {
			defer root.Close()
			parent, err := root.OpenRoot(filepath.Dir(rel))
			if err != nil {
				return err
			}
			defer parent.Close()
			if err := AuthorizeFinderJobPath(ctx, "create", source, candidate); err != nil {
				return err
			}
			leaf := filepath.Base(rel)
			if err := finderCommitMutation(func() error { return parent.Mkdir(leaf, 0755) }); errors.Is(err, fs.ErrExist) {
				if info, statErr := parent.Lstat(leaf); statErr == nil && info.IsDir() {
					return nil
				}
				return ErrFinderConflict
			} else if err != nil {
				return err
			}
			refreshFinderIndex(FinderTrashItem{Source: source, Scope: entry.scope, Path: candidate}, candidate, false)
			return nil
		}()
		if err != nil {
			return err
		}
	}
	return nil
}

func finderPurgeAwaitingAuthorization(trashID string) (bool, error) {
	if err := ensureFinderJobAuthority(); err != nil {
		return false, err
	}
	var protected bool
	err := sqlDb.DB().QueryRow(`SELECT EXISTS(SELECT 1 FROM finder_command_parts p
		JOIN finder_commands c ON c.job=p.job
		JOIN finder_mcp_job_auth a ON a.job=p.job WHERE p.trash_id=? AND c.kind='purge')`, trashID).Scan(&protected)
	return protected, err
}

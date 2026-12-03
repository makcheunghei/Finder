package state

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gtsteffaniak/filebrowser/backend/internal/adapters/fs/fileutils"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
	"github.com/gtsteffaniak/filebrowser/backend/internal/logger"
)

var finderOps sync.Mutex
var ErrFinderConflict = errors.New("目的地已有同名項目")
var ErrFinderParent = errors.New("目的資料夾不存在或暫時無法使用")
var ErrFinderPermission = errors.New("目前沒有操作此項目的權限")
var ErrFinderOffline = errors.New("來源或回收區暫時無法使用")
var ErrFinderRequest = errors.New("同一 requestId 的操作內容已變更")
var ErrFinderPath = errors.New("請指定有效的項目路徑")

type FinderTrashItem struct {
	ID                                                                                               string `json:"trashId"`
	Source                                                                                           string `json:"source"`
	Path                                                                                             string `json:"originalPath"`
	DeletedAt                                                                                        string `json:"deletedAt"`
	Size                                                                                             int64  `json:"size"`
	IsDir                                                                                            bool   `json:"isDir"`
	Owner, Root, Scope, Original, Vault, Device, Inode, State, RestorePath, RestoreReal, Adjustments string `json:"-"`
}

const trashColumns = "id,source,path,deleted_at,size,is_dir,owner,source_root,scope,original,vault,device,inode,state,restore_path,restore_real,adjustments"

func scanTrash(row interface{ Scan(...any) error }) (FinderTrashItem, error) {
	var t FinderTrashItem
	err := row.Scan(&t.ID, &t.Source, &t.Path, &t.DeletedAt, &t.Size, &t.IsDir, &t.Owner, &t.Root, &t.Scope, &t.Original, &t.Vault, &t.Device, &t.Inode, &t.State, &t.RestorePath, &t.RestoreReal, &t.Adjustments)
	return t, err
}

func getTrash(id string) (FinderTrashItem, error) {
	return scanTrash(sqlDb.DB().QueryRow("SELECT "+trashColumns+" FROM finder_trash WHERE id=?", id))
}

func within(root, child string) bool {
	rel, err := filepath.Rel(root, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// For an offline sibling source, resolve its existing ancestors so its configured
// boundary still protects the vault. A broken symlink or unreadable ancestor is
// ambiguous and fails closed. The source being operated on must exist.
func finderSourceBoundary(root string, allowMissing bool) (string, error) {
	resolved, err := filepath.EvalSymlinks(root)
	if !allowMissing || !errors.Is(err, fs.ErrNotExist) {
		return resolved, err
	}
	parent := filepath.Dir(root)
	if parent == root {
		return "", err
	}
	if _, e := os.Lstat(root); !errors.Is(e, fs.ErrNotExist) {
		return "", err
	}
	resolved, err = finderSourceBoundary(parent, true)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, filepath.Base(root)), nil
}

// The vault is a private sibling on the same mount, outside all configured sources.
// Never create it on demand: a missing mount must not redirect a write onto the host disk.
func finderVault(source string) (string, error) {
	src := settings.Config.Server.NameToSource[source]
	if src == nil || !filepath.IsAbs(src.Config.TrashPath) {
		return "", ErrFinderOffline
	}
	vault, err := filepath.EvalSymlinks(src.Config.TrashPath)
	if err != nil {
		return "", ErrFinderOffline
	}
	info, err := os.Lstat(src.Config.TrashPath)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return "", ErrFinderOffline
	}
	for name, s := range settings.Config.Server.NameToSource {
		absolute, err := filepath.Abs(s.Path)
		if err != nil {
			return "", ErrFinderOffline
		}
		root, err := finderSourceBoundary(absolute, name != source)
		if err != nil {
			return "", ErrFinderOffline
		}
		if within(root, vault) || within(vault, root) {
			return "", ErrFinderOffline
		}
	}
	return vault, nil
}

type finderEntry struct {
	idx                              *indexing.Index
	scope, relative, indexPath, real string
}

func resolveFinderEntry(user *users.User, source, raw string, restoring bool) (finderEntry, error) {
	var entry finderEntry
	clean, err := utils.SanitizePath(raw)
	if err != nil || !strings.HasPrefix(raw, "/") || clean == "/" || strings.ContainsRune(raw, 0) {
		return entry, ErrFinderPath
	}
	idx := indexing.GetIndex(source)
	if idx == nil || idx.Config.ReadOnly {
		return entry, ErrFinderPermission
	}
	perms, err := user.FilePermsForSourceName(source)
	if err != nil || (!restoring && !perms.Delete) || (restoring && !perms.Create) {
		return entry, ErrFinderPermission
	}
	scope, err := user.GetScopeForSourceName(source)
	if err != nil {
		return entry, ErrFinderPermission
	}
	full := utils.JoinScopedIndexPath(scope, clean)
	if !AccessPermitted(idx.Path, utils.IndexPathFromNormalized(full, true), user.Username) {
		return entry, ErrFinderPermission
	}
	real, err := idx.GetRealPathForRemoval(scope, full)
	if err != nil {
		return entry, ErrFinderPermission
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(real))
	if err != nil {
		if restoring && errors.Is(err, fs.ErrNotExist) {
			return entry, ErrFinderParent
		}
		return entry, err
	}
	real = filepath.Join(parent, filepath.Base(real))
	if !AccessPermittedAtRealPath(idx, user.Username, real, false) {
		return entry, ErrFinderPermission
	}
	root, err := filepath.EvalSymlinks(idx.Path)
	if err != nil || !within(root, real) || real == root {
		return entry, ErrFinderPermission
	}
	return finderEntry{idx, scope, clean, full, real}, nil
}

func treeSizeAndAccess(entry finderEntry, user *users.User, physical string, subtrees map[string]int64) (int64, error) {
	var total int64
	var dev string
	err := filepath.WalkDir(physical, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		device, _, err := finderIdentity(fi)
		if err != nil {
			return err
		}
		if p == physical {
			dev = device
		} else if device != dev {
			return ErrFinderOffline
		}
		rel, err := filepath.Rel(physical, p)
		if err != nil {
			return err
		}
		indexPath := path.Join(entry.indexPath, filepath.ToSlash(rel))
		if !AccessPermitted(entry.idx.Path, utils.IndexPathFromNormalized(indexPath, d.IsDir()), user.Username) {
			return ErrFinderPermission
		}
		if !d.IsDir() {
			total += fi.Size()
			if subtrees != nil {
				for parent := path.Dir(indexPath); indexPathCovers(entry.indexPath, parent); parent = path.Dir(parent) {
					subtrees[parent] += fi.Size()
					if parent == "/" {
						break
					}
				}
			}
		}
		return nil
	})
	return total, err
}

func (t FinderTrashItem) allowed(user *users.User) bool {
	if t.Owner != fmt.Sprint(user.ID) {
		return false
	}
	src := settings.Config.Server.NameToSource[t.Source]
	if src == nil || src.Path != t.Root {
		return false
	}
	scope, err := user.GetScopeForSourceName(t.Source)
	if err != nil || scope != t.Scope {
		return false
	}
	p := utils.JoinScopedIndexPath(scope, t.Path)
	return AccessPermitted(t.Root, utils.IndexPathFromNormalized(p, t.IsDir), user.Username)
}

func FinderTrashList(user *users.User, source, cursor string) ([]FinderTrashItem, string, error) {
	rows, err := sqlDb.DB().Query("SELECT "+trashColumns+" FROM finder_trash WHERE owner=? AND state='trashed' AND id>? AND (?='' OR source=?) ORDER BY id", fmt.Sprint(user.ID), cursor, source, source)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	result := []FinderTrashItem{}
	for rows.Next() {
		t, err := scanTrash(rows)
		if err != nil {
			return nil, "", err
		}
		if !t.allowed(user) {
			continue
		}
		if len(result) == 100 {
			return result, result[len(result)-1].ID, nil
		}
		result = append(result, t)
	}
	return result, "", rows.Err()
}

func matchesTrashFile(t FinderTrashItem, p string) (bool, error) {
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	dev, ino, err := finderIdentity(fi)
	return dev == t.Device && ino == t.Inode, err
}

func finishTrashMove(t FinderTrashItem) error {
	tx, err := sqlDb.BeginTx()
	if err != nil {
		return err
	}
	defer rollbackFinderTx(tx)
	// Also disable links to children of a trashed directory. Equality and segment
	// boundaries are literal, including filenames containing SQL wildcard characters.
	full := strings.TrimRight(utils.JoinScopedIndexPath(t.Scope, t.Path), "/")
	err = disableTreeShares(tx, t.Root, full)
	if err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE finder_trash SET state='trashed' WHERE id=?", t.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func disableTreeShares(tx *sql.Tx, root, full string) error {
	_, e := tx.Exec(`INSERT OR IGNORE INTO finder_disabled_shares(hash)
 SELECT hash FROM shares WHERE source=? AND (rtrim(path,'/')=? OR substr(path,1,length(?)+1)=?||'/')`, root, full, full, full)
	return e
}
func refreshFinderIndex(t FinderTrashItem, relative string, removed bool) {
	if !removed && relative != t.Path {
		if err := RelocateFinderMarks(t.Root, utils.JoinScopedIndexPath(t.Scope, t.Path), t.Root, utils.JoinScopedIndexPath(t.Scope, relative)); err != nil {
			logger.Warningf("could not update Finder library after restore: %v", err)
		}
	}
	idx := indexing.GetIndex(t.Source)
	if idx == nil {
		return
	}
	full := utils.JoinScopedIndexPath(t.Scope, relative)
	indexing.ClearRealPathCaches()
	if idx.Config.ResolvedRules.IndexingDisabled {
		return
	}
	if removed {
		idx.DeleteMetadata(idx.MakeIndexPath(full, t.IsDir).String(), t.IsDir, t.IsDir)
	}
	_ = idx.RefreshFileInfo(utils.FileOptions{Path: path.Dir(full), IsDir: true})
	if !removed && t.IsDir {
		_ = idx.RefreshDirectory(idx.MakeIndexPath(full, true).String(), true)
	}
}

func trashSourceAvailable(t FinderTrashItem) bool {
	src := settings.Config.Server.NameToSource[t.Source]
	if !filepath.IsLocal(t.ID) || t.ID == "." || filepath.Base(t.ID) != t.ID || src == nil || src.Path != t.Root {
		return false
	}
	vault, err := finderVault(t.Source)
	if err != nil || filepath.Join(vault, t.ID) != t.Vault {
		return false
	}
	fi, err := os.Stat(vault)
	if err != nil {
		return false
	}
	dev, _, err := finderIdentity(fi)
	return err == nil && dev == t.Device
}

// The vault is private. A separately mounted subtree must never be traversed
// by RemoveAll, including when retrying an interrupted recursive unlink.
func checkPurgeDevice(t FinderTrashItem) error {
	return filepath.WalkDir(t.Vault, func(_ string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		dev, _, err := finderIdentity(info)
		if err != nil {
			return err
		}
		if dev != t.Device {
			return ErrFinderOffline
		}
		return nil
	})
}

// Called before serving HTTP and before retrying an interrupted request. When
// identity is ambiguous, preserve the intent and both files for later recovery.
func reconcileTrash(t FinderTrashItem) error {
	return reconcileTrashWithAuthority(t, false)
}

func reconcileTrashWithAuthority(t FinderTrashItem, scoped bool) error {
	if !trashSourceAvailable(t) {
		return ErrFinderOffline
	}
	inVault, err := matchesTrashFile(t, t.Vault)
	if err != nil {
		return err
	}
	switch t.State {
	case "moving":
		if inVault {
			if err = finishTrashMove(t); err == nil {
				refreshFinderIndex(t, t.Path, true)
			}
			return err
		}
		same, matchErr := matchesTrashFile(t, t.Original)
		if matchErr != nil {
			return matchErr
		}
		if same {
			_, err = sqlDb.DB().Exec("DELETE FROM finder_trash WHERE id=? AND state='moving'", t.ID)
			return err
		}
	case "restoring":
		if inVault {
			_, err = sqlDb.DB().Exec("UPDATE finder_trash SET state='trashed' WHERE id=?", t.ID)
			return err
		}
		same, matchErr := matchesTrashFile(t, t.RestoreReal)
		if matchErr != nil {
			return matchErr
		}
		if same {
			err = finishFinderQuota(t, "restored")
			if err == nil {
				refreshFinderIndex(t, t.RestorePath, false)
			}
			return err
		}
	case "purging":
		if cfg := settings.Config.Server.NameToSource[t.Source].Config; cfg.ReadOnly || cfg.Disabled {
			return ErrFinderOffline
		}
		if _, err = os.Lstat(t.Vault); errors.Is(err, fs.ErrNotExist) {
			return finishFinderPurge(t)
		}
		if inVault {
			if !scoped {
				protected, err := finderPurgeAwaitingAuthorization(t.ID)
				if err != nil {
					return err
				}
				if protected {
					return ErrFinderOffline
				}
			}
			if err = checkPurgeDevice(t); err != nil {
				return err
			}
			return unlinkFinderPurge(t)
		}
	default:
		return nil
	}
	return ErrFinderOffline
}

func RecoverFinderTrash() error {
	if err := ensureFinderJobAuthority(); err != nil {
		return err
	}
	finderOps.Lock()
	defer finderOps.Unlock()
	rows, err := sqlDb.DB().Query("SELECT " + trashColumns + " FROM finder_trash WHERE state IN ('moving','restoring','purging')")
	if err != nil {
		return err
	}
	var pending []FinderTrashItem
	for rows.Next() {
		t, scanErr := scanTrash(rows)
		if scanErr != nil {
			rows.Close()
			return scanErr
		}
		pending = append(pending, t)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, t := range pending {
		if err := reconcileTrash(t); err != nil && !errors.Is(err, ErrFinderOffline) {
			var filesystemError *os.PathError
			if t.State == "purging" && errors.As(err, &filesystemError) {
				logger.Warningf("Finder purge %s deferred: %v", t.ID, err)
				continue
			}
			return err
		}
	}
	return nil
}

func FinderTrashPut(user *users.User, id, source, raw, shareHash string) (FinderTrashItem, error) {
	return finderTrashPutChecked(user, id, source, raw, shareHash, "")
}
func finderTrashPutChecked(user *users.User, id, source, raw, shareHash, guard string) (FinderTrashItem, error) {
	return finderTrashPutForJob(context.Background(), user, id, source, raw, shareHash, guard)
}

func finderTrashPutForJob(ctx context.Context, user *users.User, id, source, raw, shareHash, guard string) (FinderTrashItem, error) {
	existing, err := getTrash(id)
	if err == nil {
		if !existing.allowed(user) || existing.Source != source || existing.Path != raw {
			return FinderTrashItem{}, ErrFinderPermission
		}
		if existing.State == "moving" {
			if err = reconcileTrash(existing); err != nil {
				return FinderTrashItem{}, err
			}
			existing, err = getTrash(id)
		}
		if err == nil {
			return existing, nil
		}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return FinderTrashItem{}, err
	}
	e, err := resolveFinderEntry(user, source, raw, false)
	if err != nil {
		return FinderTrashItem{}, err
	}
	vault, err := finderVault(source)
	if err != nil {
		return FinderTrashItem{}, err
	}
	fi, err := os.Lstat(e.real)
	if err != nil {
		return FinderTrashItem{}, err
	}
	dev, ino, err := finderIdentity(fi)
	if err != nil {
		return FinderTrashItem{}, err
	}
	if err := authorizeFinderJobTree(ctx, source, raw, e.real, "delete"); err != nil {
		return FinderTrashItem{}, err
	}
	subtrees := make(map[string]int64)
	total, err := treeSizeAndAccess(e, user, e.real, subtrees)
	if err != nil {
		return FinderTrashItem{}, err
	}
	t := FinderTrashItem{ID: id, Owner: fmt.Sprint(user.ID), Source: source, Root: e.idx.Path, Scope: e.scope, Path: e.relative, Original: e.real, Vault: filepath.Join(vault, id), Device: dev, Inode: ino, Size: total, IsDir: fi.IsDir(), DeletedAt: time.Now().UTC().Format(time.RFC3339Nano), State: "moving"}
	adj := finderAdjustments{DeleteAdjustments: PrepareAccountedDelete(user, source, t.Root, e.indexPath, shareHash, t.IsDir, total), Subtrees: subtrees}
	for _, key := range adj.Resets {
		for _, folder := range ListFolderQuotasForSource(t.Root) {
			if folder.ID == key {
				used, _ := GetQuotaCounterSnapshot(key)
				adj.Deltas[key] = -min(used, subtrees[normalizeQuotaPath(folder.Path)])
				break
			}
		}
	}
	adj.Resets = nil
	encoded, err := json.Marshal(adj)
	if err != nil {
		return FinderTrashItem{}, err
	}
	t.Adjustments = string(encoded)
	_, err = sqlDb.DB().Exec("INSERT INTO finder_trash ("+trashColumns+") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", t.ID, t.Source, t.Path, t.DeletedAt, t.Size, t.IsDir, t.Owner, t.Root, t.Scope, t.Original, t.Vault, t.Device, t.Inode, t.State, "", "", t.Adjustments)
	if err != nil {
		return FinderTrashItem{}, err
	}
	if guard != "" {
		g, er := jobIdentity(e)
		if er != nil || g != guard {
			_, clean := sqlDb.DB().Exec("DELETE FROM finder_trash WHERE id=? AND state='moving'", id)
			return FinderTrashItem{}, errors.Join(errJobChanged, er, clean)
		}
	}
	if err = AuthorizeFinderJobPath(ctx, "delete-tree", source, raw); err == nil {
		err = renameFinderTrashEntry(e, t.Vault, false)
	}
	if err != nil {
		_, clearErr := sqlDb.DB().Exec("DELETE FROM finder_trash WHERE id=? AND state='moving'", id)
		return FinderTrashItem{}, errors.Join(err, clearErr)
	}
	if err = finishTrashMove(t); err != nil {
		return FinderTrashItem{}, err
	}
	refreshFinderIndex(t, t.Path, true)
	return t, nil
}

func FinderLegacyDelete(user *users.User, source, bound, indexPath, shareHash string) error {
	if user == nil {
		return ErrFinderPermission
	}
	idx := indexing.GetIndex(source)
	if idx == nil {
		return ErrFinderPermission
	}
	if _, err := idx.GetRealPathForRemoval(bound, indexPath); err != nil {
		return ErrFinderPermission
	}
	scope, err := user.GetScopeForSourceName(source)
	if err != nil {
		return ErrFinderPermission
	}
	base := path.Clean("/" + scope)
	full := path.Clean("/" + indexPath)
	if full == base || !within(base, full) {
		return ErrFinderPermission
	}
	relative := "/" + strings.TrimPrefix(strings.TrimPrefix(full, base), "/")
	finderOps.Lock()
	defer finderOps.Unlock()
	_, err = FinderTrashPut(user, uuid.NewString(), source, relative, shareHash)
	return err
}

func FinderTrashRestore(user *users.User, id, dest string) (string, string, error) {
	return finderTrashRestore(context.Background(), user, id, dest)
}

func finderTrashRestore(ctx context.Context, user *users.User, id, dest string) (string, string, error) {
	t, err := getTrash(id)
	if err != nil {
		return "", "", err
	}
	if !t.allowed(user) {
		return "", "", ErrFinderPermission
	}
	if dest == "" {
		dest = t.Path
	}
	e, err := resolveFinderEntry(user, t.Source, dest, true)
	if err != nil {
		return "", "", err
	}
	if t.State == "restoring" {
		if err = reconcileTrash(t); err != nil {
			return "", "", err
		}
		t, err = getTrash(id)
		if err != nil {
			return "", "", err
		}
	}
	if t.State == "restored" && t.RestorePath == e.relative {
		return t.Source, t.RestorePath, nil
	}
	if t.State != "trashed" {
		return "", "", sql.ErrNoRows
	}
	if !trashSourceAvailable(t) {
		return "", "", ErrFinderOffline
	}
	match, err := matchesTrashFile(t, t.Vault)
	if err != nil {
		return "", "", err
	}
	if !match {
		return "", "", ErrFinderOffline
	}
	parent, err := os.Stat(filepath.Dir(e.real))
	if err != nil || !parent.IsDir() {
		return "", "", ErrFinderParent
	}
	if _, err = treeSizeAndAccess(e, user, t.Vault, nil); err != nil {
		return "", "", err
	}
	if err := AuthorizeFinderJobPath(ctx, "read-tree", t.Source, t.Path); err != nil {
		return "", "", err
	}
	if err := authorizeFinderJobTree(ctx, t.Source, dest, t.Vault, "create"); err != nil {
		return "", "", err
	}
	if err := authorizeFinderJobLinks(ctx, t.Source, dest, t.Vault); err != nil {
		return "", "", err
	}
	adjustments, err := prepareFinderRestore(user, t, e)
	if err != nil {
		return "", "", err
	}
	defer ReleaseQuota(t.ID)
	t.Adjustments = adjustments
	_, err = sqlDb.DB().Exec("UPDATE finder_trash SET state='restoring',restore_path=?,restore_real=?,adjustments=? WHERE id=?", e.relative, e.real, adjustments, id)
	if err != nil {
		return "", "", err
	}
	if err = AuthorizeFinderJobPath(ctx, "read-tree", t.Source, t.Path); err == nil {
		err = AuthorizeFinderJobPath(ctx, "create-tree", t.Source, dest)
	}
	if err == nil {
		err = renameFinderTrashEntry(e, t.Vault, true)
	}
	if err != nil {
		_, clearErr := sqlDb.DB().Exec("UPDATE finder_trash SET state='trashed' WHERE id=?", id)
		if errors.Is(err, fs.ErrExist) {
			err = ErrFinderConflict
		}
		return "", "", errors.Join(err, clearErr)
	}
	err = finishFinderQuota(t, "restored")
	if err == nil {
		refreshFinderIndex(t, e.relative, false)
	}
	return t.Source, e.relative, err
}

func FinderTrashPurge(user *users.User, id string) error {
	return finderTrashPurge(context.Background(), user, id, "")
}

func finderTrashPurge(ctx context.Context, user *users.User, id, guard string) error {
	finderOps.Lock()
	defer finderOps.Unlock()
	t, err := getTrash(id)
	if err != nil {
		return err
	}
	if !t.allowed(user) {
		return ErrFinderPermission
	}
	perms, err := user.FilePermsForSourceName(t.Source)
	idx := indexing.GetIndex(t.Source)
	if err != nil || !perms.Delete || idx == nil || idx.Config.ReadOnly {
		return ErrFinderPermission
	}
	if t.State == "purged" {
		return nil
	}
	if t.State == "purging" {
		if finderJobAuthorityFrom(ctx).ref == "" {
			return reconcileTrash(t)
		}
		if err := AuthorizeFinderJobPath(ctx, "purge-tree", t.Source, t.Path); err != nil {
			return err
		}
		if err := AuthorizeFinderJobPath(ctx, "delete-tree", t.Source, t.Path); err != nil {
			return err
		}
		return reconcileTrashWithAuthority(t, true)
	}
	if t.State != "trashed" {
		return sql.ErrNoRows
	}
	if !trashSourceAvailable(t) {
		return ErrFinderOffline
	}
	match, err := matchesTrashFile(t, t.Vault)
	if err != nil {
		return err
	}
	if !match {
		return ErrFinderOffline
	}
	entry := finderEntry{idx: idx, scope: t.Scope, relative: t.Path, indexPath: utils.JoinScopedIndexPath(t.Scope, t.Path)}
	if _, err = treeSizeAndAccess(entry, user, t.Vault, nil); err != nil {
		return err
	}
	if guard != "" {
		current, err := finderPurgeTargetSnapshot(ctx, t)
		if err != nil {
			return err
		}
		if current != guard {
			return errJobChanged
		}
	}
	return claimFinderPurgeForJob(ctx, t, false)
}

// Persist the quota changes and completion marker together before changing the
// cached counters. A restart can safely retry a purge after unlink completed.
func finishFinderPurge(t FinderTrashItem) error { return finishFinderQuota(t, "purged") }

func finishFinderQuota(t FinderTrashItem, state string) error {
	var adj finderAdjustments
	if err := json.Unmarshal([]byte(t.Adjustments), &adj); err != nil {
		return err
	}
	quotaDiskCommit.Lock()
	defer quotaDiskCommit.Unlock()
	quotasMux.Lock()
	defer quotasMux.Unlock()
	releaseSessionReservationsLocked(t.ID)
	if state == "restored" {
		adj.Deltas = adj.RestoreDeltas
		adj.Resets = nil
	}
	tx, err := sqlDb.BeginTx()
	if err != nil {
		return err
	}
	defer rollbackFinderTx(tx)
	updates := map[string]int64{}
	for key, delta := range adj.Deltas {
		if c := quotaCounters[key]; c != nil {
			updates[key] = max(int64(0), c.UsedBytes+delta)
		}
	}
	for _, key := range adj.Resets {
		if c := quotaCounters[key]; c != nil {
			updates[key] = max(int64(0), c.UsedBytes-t.Size)
		}
	}
	for key, used := range updates {
		c := quotaCounters[key]
		_, err = tx.Exec(`INSERT INTO quota_counters (quota_id,used_bytes,reserved_bytes,version,updated_at) VALUES (?,?,?,0,?)
   ON CONFLICT(quota_id) DO UPDATE SET used_bytes=excluded.used_bytes,reserved_bytes=excluded.reserved_bytes,updated_at=excluded.updated_at`, key, used, c.ReservedBytes, time.Now().Unix())
		if err != nil {
			return err
		}
	}
	if _, err = tx.Exec("UPDATE finder_trash SET state=? WHERE id=?", state, t.ID); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	for key, used := range updates {
		c := quotaCounters[key]
		c.UsedBytes = used
		c.Dirty = true
		markQuotaCounterDirty(key)
	}
	return nil
}

// One immutable request ID binds to exactly one payload. The per-item ID is
// deterministic, so retrying a batch after a crash cannot move an item twice.
func FinderRequest(owner uint64, id, operation string, input any, work func() (int, any)) (int, []byte, error) {
	if _, err := uuid.Parse(id); err != nil {
		return 0, nil, ErrFinderPath
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		return 0, nil, err
	}
	digest := sha256.Sum256(append([]byte(operation+"\x00"), encoded...))
	fingerprint := hex.EncodeToString(digest[:])
	finderOps.Lock()
	defer finderOps.Unlock()
	key := fmt.Sprint(owner)
	if _, err = sqlDb.DB().Exec("INSERT OR IGNORE INTO finder_requests(owner,id,fingerprint) VALUES (?,?,?)", key, id, fingerprint); err != nil {
		return 0, nil, err
	}
	var prior string
	var response []byte
	var status int
	err = sqlDb.DB().QueryRow("SELECT fingerprint,response,status FROM finder_requests WHERE owner=? AND id=?", key, id).Scan(&prior, &response, &status)
	if err != nil {
		return 0, nil, err
	}
	if prior != fingerprint {
		return 0, nil, ErrFinderRequest
	}
	if status != 0 {
		return status, response, nil
	}
	status, value := work()
	response, err = json.Marshal(value)
	if err != nil {
		return 0, nil, err
	}
	if _, err = sqlDb.DB().Exec("UPDATE finder_requests SET response=?,status=? WHERE owner=? AND id=?", response, status, key, id); err != nil {
		return 0, nil, err
	}
	return status, response, nil
}

func renameFinderTrashEntry(entry finderEntry, vault string, restore bool) error {
	root, relative, err := scopeRoot(entry)
	if err != nil {
		return err
	}
	defer root.Close()
	parent, err := root.Open(filepath.Dir(relative))
	if err != nil {
		return err
	}
	defer parent.Close()
	vaultParent, err := os.Open(filepath.Dir(vault))
	if err != nil {
		return err
	}
	defer vaultParent.Close()
	from, fromName := int(parent.Fd()), filepath.Base(relative)
	to, toName := int(vaultParent.Fd()), filepath.Base(vault)
	if restore {
		from, to = to, from
		fromName, toName = toName, fromName
	}
	return finderCommitMutation(func() error {
		return fileutils.RenameExclusiveAt(from, fromName, to, toName)
	})
}

package state

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
	"github.com/gtsteffaniak/filebrowser/backend/internal/logger"
)

// Bind settings to both name and root so replacing a source cannot inherit a
// destructive policy. With no matching row cleanup remains manual.
type FinderRetention struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Days    int    `json:"days"`
}

var finderRetentionWake = make(chan struct{}, 1)

func finderRetentionFor(name, root string) (FinderRetention, error) {
	p := FinderRetention{Name: name, Days: 30}
	err := sqlDb.DB().QueryRow("SELECT enabled,days FROM finder_retention WHERE source=? AND source_root=?", name, root).Scan(&p.Enabled, &p.Days)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	return p, err
}

func FinderRetentionSettings() ([]FinderRetention, error) {
	list := make([]FinderRetention, 0, len(settings.Config.Server.NameToSource))
	for name, src := range settings.Config.Server.NameToSource {
		p, err := finderRetentionFor(name, src.Path)
		if err != nil {
			return nil, err
		}
		list = append(list, p)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list, nil
}

func SetFinderRetention(p FinderRetention) error {
	src := settings.Config.Server.NameToSource[p.Name]
	if src == nil || p.Days < 1 || p.Days > 3650 {
		return ErrFinderPath
	}
	finderOps.Lock()
	defer finderOps.Unlock()
	_, err := sqlDb.DB().Exec(`INSERT INTO finder_retention(source,source_root,enabled,days) VALUES(?,?,?,?)
	ON CONFLICT(source,source_root) DO UPDATE SET enabled=excluded.enabled,days=excluded.days`, p.Name, src.Path, p.Enabled, p.Days)
	if err == nil {
		select {
		case finderRetentionWake <- struct{}{}:
		default:
		}
	}
	return err
}

// A pending asynchronous restore (including Undo waiting on a trash job) has
// priority. Check in the same SQL statement that commits the purge intent.
const finderRestorePending = `EXISTS (
 SELECT 1 FROM finder_command_parts p JOIN finder_commands c ON c.job=p.job
 JOIN finder_copies j ON j.id=p.job WHERE p.trash_id=finder_trash.id AND
 ((c.kind='restore' AND j.state NOT IN ('completed','cancelled','failed'))
 OR EXISTS (SELECT 1 FROM finder_job_dependencies d JOIN finder_copies child ON child.id=d.job
 WHERE d.parent=j.id AND child.state='waitingJob')))`

func purgeRetentionItem(name, id string, now time.Time) error {
	finderOps.Lock()
	defer finderOps.Unlock()
	t, err := getTrash(id)
	if err != nil {
		return err
	}
	src := settings.Config.Server.NameToSource[name]
	if t.Source != name || src == nil || src.Path != t.Root || src.Config.ReadOnly || src.Config.Disabled {
		return nil
	}
	// Already committed intents must finish even if the policy changed while
	// the source was offline. No fresh eligibility decision is made here.
	if t.State == "purging" {
		return reconcileTrash(t)
	}
	if t.State != "trashed" {
		return nil
	}
	p, err := finderRetentionFor(name, t.Root)
	if err != nil || !p.Enabled {
		return err
	}
	deleted, err := time.Parse(time.RFC3339Nano, t.DeletedAt)
	if err != nil {
		return err
	}
	if deleted.After(now.AddDate(0, 0, -p.Days)) {
		return nil
	}
	protected, err := finderReplacementPending(id)
	if err != nil || protected {
		return err
	}
	return claimFinderPurge(t, true)
}

// A replacement parked by an unfinished copy or move can still be needed to
// unwind publication. Its vault ID is derived from the conflict token.
func finderReplacementPending(id string) (bool, error) {
	rows, err := sqlDb.DB().Query(`SELECT f.token FROM finder_transfer_conflicts f JOIN finder_copy_parts p ON p.job=f.job AND p.ordinal=f.ordinal WHERE f.choice='replace' AND p.finished=0`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var token string
		if err = rows.Scan(&token); err != nil {
			return false, err
		}
		if uuid.NewSHA1(uuid.NameSpaceOID, []byte("finder-replacement/"+token)).String() == id {
			return true, nil
		}
	}
	return false, rows.Err()
}

func sweepFinderRetention(ctx context.Context, now time.Time) error {
	policies, err := FinderRetentionSettings()
	if err != nil {
		return err
	}
	for _, p := range policies {
		src := settings.Config.Server.NameToSource[p.Name]
		if src.Config.ReadOnly || src.Config.Disabled {
			continue
		}
		// Always retry committed purges; only enabled policies select new items.
		filter := "state='purging'"
		// Index candidate UTC timestamps to the second. Recheck full precision
		// and current policy under finderOps just before claiming an item.
		cutoff := now.AddDate(0, 0, -p.Days).UTC().Truncate(time.Second).Add(time.Second).Format("2006-01-02T15:04:05")
		if p.Enabled {
			filter += " OR (state='trashed' AND deleted_at<?)"
		}
		query := "SELECT id FROM finder_trash WHERE source=? AND source_root=? AND id>? AND (" + filter + ") ORDER BY id LIMIT 64"
		cursor := ""
		for {
			if err = ctx.Err(); err != nil {
				return err
			}
			args := []any{p.Name, src.Path, cursor}
			if p.Enabled {
				args = append(args, cutoff)
			}
			rows, e := sqlDb.DB().QueryContext(ctx, query, args...)
			if e != nil {
				return e
			}
			var ids []string
			for rows.Next() {
				var id string
				if e = rows.Scan(&id); e != nil {
					rows.Close()
					return e
				}
				ids = append(ids, id)
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				return e
			}
			for _, id := range ids {
				if err = ctx.Err(); err != nil {
					return err
				}
				if e = purgeRetentionItem(p.Name, id, now); e != nil && !errors.Is(e, ErrFinderOffline) {
					logger.Warningf("Finder retention %s/%s: %v", p.Name, id, e)
				}
				cursor = id
			}
			if len(ids) < 64 {
				break
			}
		}
	}
	return nil
}

// Run after trash recovery. Settings changes wake the worker; a cold start and
// the periodic sweep also catch items that aged out while the server was down.
func RunFinderRetention(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := sweepFinderRetention(ctx, time.Now().UTC()); err != nil && ctx.Err() == nil {
			logger.Warningf("Finder retention sweep: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-finderRetentionWake:
		}
	}
}

// Caller holds finderOps. Both manual and scheduled cleanup use the same durable
// intent, vault identity checks, unlink and transactional quota completion.
func claimFinderPurge(t FinderTrashItem, scheduled bool) error {
	return claimFinderPurgeForJob(context.Background(), t, scheduled)
}

func claimFinderPurgeForJob(ctx context.Context, t FinderTrashItem, scheduled bool) error {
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
	query := "UPDATE finder_trash SET state='purging' WHERE id=? AND state='trashed'"
	if scheduled {
		// The manual path already walks the tree for permissions and device
		// boundaries. A scheduled claim has no requesting user's walk.
		if err = checkPurgeDevice(t); err != nil {
			return err
		}
		query += " AND NOT " + finderRestorePending
	}
	result, err := sqlDb.DB().Exec(query, t.ID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	if err = AuthorizeFinderJobPath(ctx, "purge-tree", t.Source, t.Path); err != nil {
		return err
	}
	if err = AuthorizeFinderJobPath(ctx, "delete-tree", t.Source, t.Path); err != nil {
		return err
	}
	return unlinkFinderPurge(t)
}

func unlinkFinderPurge(t FinderTrashItem) error {
	// Recheck the vault and the parked inode after the tree walk, immediately
	// before unlink. Never substitute the original/restored source path.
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
	vault, err := os.OpenRoot(filepath.Dir(t.Vault))
	if err != nil {
		return err
	}
	defer vault.Close()
	if err = finderCommitMutation(func() error {
		name := filepath.Base(t.Vault)
		info, err := vault.Lstat(name)
		if err != nil {
			return err
		}
		dev, inode, err := finderIdentity(info)
		if err != nil || dev != t.Device || inode != t.Inode {
			return errors.Join(ErrFinderOffline, err)
		}
		return vault.RemoveAll(name)
	}); err != nil {
		return err
	}
	return finishFinderPurge(t)
}

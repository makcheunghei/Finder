package state

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/internal/adapters/fs/fileutils"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
)

func executeCommand(ctx context.Context, owner uint64, j CopyJob) error {
	if j.State == "pausing" || j.State == "cancelling" {
		return context.Canceled
	}
	if j.Kind == "upload" && !jobInputReady(j.ID) {
		return errJobInput
	}
	if j.State == "waiting" {
		if _, e := sqlDb.DB().Exec("UPDATE finder_copies SET state='queued' WHERE id=? AND state='waiting'", j.ID); e != nil {
			return e
		}
	}
	if e := copyProgressState(j.ID, "running"); e != nil {
		return e
	}
	for i, t := range j.targets {
		if e := ctx.Err(); e != nil {
			return e
		}
		p, e := readCopyPart(j.ID, i)
		if e != nil {
			return e
		}
		if p.done {
			continue
		}
		var guard, tid, dest string
		if e = sqlDb.DB().QueryRow("SELECT guard,trash_id,destination FROM finder_command_parts WHERE job=? AND ordinal=?", j.ID, i).Scan(&guard, &tid, &dest); e != nil {
			return e
		}
		if dest != "" {
			t.ToPath = dest
		}
		current := path.Base(t.FromPath)
		if t.FromPath == "" {
			current = path.Base(t.ToPath)
		}
		if _, e = sqlDb.DB().Exec("UPDATE finder_commands SET ordinal=?,code=0 WHERE job=?", i, j.ID); e != nil {
			return e
		}
		if _, e = sqlDb.DB().Exec("UPDATE finder_copies SET current=?,updated=? WHERE id=?", current, time.Now().UnixMilli(), j.ID); e != nil {
			return e
		}
		u, e := GetUserByID(owner)
		if e != nil {
			return ErrFinderPermission
		}
		// A committed directory entry cannot be interrupted halfway. Pause and stop
		// take effect at the next item boundary, including after a client disconnects.
		switch j.Kind {
		case "trash", "purge", "empty", "restore":
			e = executeTrashCommand(&u, j.Kind, t, tid, guard)
		case "move":
			p.guard = guard
			target, decision, err := prepareTransfer(ctx, &u, j, i, transferTarget(t, p), p)
			if err != nil {
				return err
			}
			if decision.choice == "skip" {
				continue
			}
			e = publishTransfer(&u, target, decision, func() error { return executeExistingCommand(ctx, &u, j.Kind, target, guard, partSession(j.ID, i)) })
			if errors.Is(e, fs.ErrExist) || errors.Is(e, ErrFinderConflict) {
				return errTransferExpanded
			}
		case "rename", "tag", "pin", "unpin", "shortcut":
			e = executeExistingCommand(ctx, &u, j.Kind, t, guard, partSession(j.ID, i))
		default:
			e = writeCommandOutput(ctx, &u, j, i, t, guard, p)
		}
		if e != nil {
			return e
		}
		if e = completeCommandItem(j.ID, i); e != nil {
			return e
		}
	}
	if j.Kind == "move" {
		u, e := GetUserByID(owner)
		if e != nil {
			return e
		}
		return finishMovedDirectories(ctx, &u, j)
	}
	return nil
}
func completeCommandItem(job string, ordinal int) error {
	tx, e := sqlDb.DB().Begin()
	if e != nil {
		return e
	}
	defer rollbackFinderTx(tx)
	if _, e = tx.Exec("UPDATE finder_copy_parts SET finished=1 WHERE job=? AND ordinal=?", job, ordinal); e != nil {
		return e
	}
	if _, e = tx.Exec("UPDATE finder_copies SET completed=(SELECT count(*) FROM finder_copy_parts WHERE job=? AND finished=1),copied=(SELECT count(*) FROM finder_copy_parts WHERE job=? AND finished=1),updated=? WHERE id=?", job, job, time.Now().UnixMilli(), job); e != nil {
		return e
	}
	return tx.Commit()
}
func executeTrashCommand(u *users.User, kind string, t CopyTarget, tid, guard string) error {
	if kind == "empty" || kind == "purge" {
		return FinderTrashPurge(u, tid)
	}
	finderOps.Lock()
	defer finderOps.Unlock()
	if kind == "restore" {
		_, _, e := FinderTrashRestore(u, tid, t.ToPath)
		return e
	}
	if e := writeRights(u, t.FromSource, "delete"); e != nil {
		return e
	}
	_, e := getTrash(tid)
	if errors.Is(e, sql.ErrNoRows) {
		entry, err := resolveFinderEntry(u, t.FromSource, t.FromPath, false)
		if err != nil {
			return err
		}
		id, err := jobIdentity(entry)
		if err != nil {
			return err
		}
		if id != guard {
			return errJobChanged
		}
	} else if e != nil {
		return e
	}
	_, e = FinderTrashPut(u, tid, t.FromSource, t.FromPath, "")
	return e
}
func executeExistingCommand(ctx context.Context, u *users.User, kind string, t CopyTarget, guard string, session string) error {
	from, e := jobEntry(u, t.FromSource, t.FromPath)
	if e != nil {
		return e
	}
	id, e := jobIdentity(from)
	if (kind == "move" || kind == "rename") && errors.Is(e, fs.ErrNotExist) {
		// Only the original inode at the requested destination proves a same-volume
		// rename. Never delete a replacement source on an ambiguous cross-volume retry.
		to, er := jobEntry(u, t.ToSource, t.ToPath)
		if er != nil {
			return er
		}
		moved, er := jobIdentity(to)
		if er == nil && moved == guard {
			return runFileCommand(ctx, u, "recoverMove", t, "", session)
		}
		return errJobUncertain
	}
	if e != nil {
		return e
	}
	if id != guard {
		return errJobChanged
	}
	if kind == "pin" || kind == "unpin" || kind == "shortcut" {
		if kind != "pin" {
			if e = updateFinderShortcut(u, t, t.Alias); e != nil {
				return e
			}
		}
		_, e = UpdateFinderMark(u, FinderMarkEdit{Source: t.FromSource, Path: t.FromPath, Field: "favorite", Enabled: kind != "unpin"})
		return e
	}
	if kind == "tag" {
		_, e = UpdateFinderMark(u, FinderMarkEdit{Source: t.FromSource, Path: t.FromPath, Field: "tag", Tag: t.Tag, Enabled: t.Enabled})
		return e
	}
	if e = writeRights(u, t.FromSource, "modify"); e != nil {
		return e
	}
	if e = writeRights(u, t.ToSource, "modify"); e != nil {
		return e
	}
	to, e := jobEntry(u, t.ToSource, t.ToPath)
	if e != nil {
		return e
	}
	if e = vacant(to); e != nil {
		return e
	}
	// Recheck descendants on directory moves, including destination access rules.
	if _, e = treeSizeAndAccess(from, u, from.real, nil); e != nil {
		return e
	}
	if _, e = treeSizeAndAccess(to, u, from.real, nil); e != nil {
		return e
	}
	return runFileCommand(context.WithoutCancel(ctx), u, kind, t, "", session)
}
func generatedOutput(kind string) bool {
	switch kind {
	case "mkdir", "create", "upload", "archive", "extract":
		return true
	}
	return false
}
func cleanCommandStage(j CopyJob) error {
	if !generatedOutput(j.Kind) {
		return nil
	}
	lock := inputLock(j.ID)
	lock.Lock()
	defer lock.Unlock()
	for i, t := range j.targets {
		dir, e := partDir(t, j.ID, i)
		if e != nil {
			return e
		}
		if e = removeCopyStage(dir); e != nil {
			return e
		}
		ReleaseQuota(partSession(j.ID, i))
	}
	return nil
}
func writeCommandOutput(ctx context.Context, u *users.User, j CopyJob, i int, t CopyTarget, guard string, part copyPart) error {
	if done, e := recoverCopyPart(u, j, i, part); e != nil || done {
		return e
	}
	to, e := resolveFinderEntry(u, t.ToSource, t.ToPath, true)
	if e != nil {
		return e
	}
	if e = vacant(to); e != nil {
		return e
	}
	originalParent, e := os.Stat(filepath.Dir(to.real))
	if e != nil {
		return e
	}
	if j.Kind == "archive" || j.Kind == "extract" {
		fresh, err := prepareJobItem(u, j.Kind, &t)
		if err != nil {
			return err
		}
		if fresh != guard {
			return errJobChanged
		}
	}
	dir, e := partDir(t, j.ID, i)
	if e != nil {
		return e
	}
	if part.publish == "" && j.Kind != "upload" {
		if e = removeCopyStage(dir); e != nil {
			return e
		}
	}
	if e = ensureJobStage(dir); e != nil {
		return e
	}
	staged := filepath.Join(dir, "item")
	// Prepared output is private. On retry rebuild archives from their pinned
	// inputs. Uploaded bytes are supplied by the originating device and retained.
	if part.publish == "" {
		switch {
		case j.Kind == "mkdir" || j.Kind == "upload" && t.Directory:
			e = os.Mkdir(staged, fileutils.EffectiveDirPerm())
			if errors.Is(e, fs.ErrExist) {
				e = nil
			}
		case j.Kind == "create" || j.Kind == "upload" && t.Size == 0:
			var f *os.File
			f, e = os.OpenFile(staged, os.O_CREATE|os.O_RDWR, fileutils.EffectiveFilePerm())
			if e == nil {
				e = f.Close()
			}
		case j.Kind == "upload":
			var stat fs.FileInfo
			stat, e = os.Lstat(staged)
			if e == nil && (!stat.Mode().IsRegular() || stat.Size() != t.Size) {
				return errJobInput
			}
		default:
			e = runFileCommand(ctx, u, j.Kind, t, staged, partSession(j.ID, i))
		}
		if e != nil {
			return e
		}
	}
	info, e := os.Lstat(staged)
	if e != nil {
		return e
	}
	latest, e := GetUserByID(u.ID)
	if e != nil {
		return ErrFinderPermission
	}
	u = &latest
	current, e := resolveFinderEntry(u, t.ToSource, t.ToPath, true)
	if e != nil {
		return e
	}
	if current.real != to.real {
		return errJobChanged
	}
	to = current
	size, e := treeSizeAndAccess(to, u, staged, nil)
	if e != nil {
		return e
	}
	checks := BuildCopyMoveReserveChecks(u, t.ToSource, to.idx.Path, "", to.indexPath, "copy", size, 0, "", 0)
	if e = ReserveQuota(partSession(j.ID, i), checks); e != nil {
		return errors.Join(ErrFinderQuota, e)
	}
	if e = ctx.Err(); e != nil {
		return e
	}
	root, rel, e := scopeRoot(to)
	if e != nil {
		return e
	}
	defer root.Close()
	parent, e := root.Open(filepath.Dir(rel))
	if e != nil {
		return e
	}
	defer parent.Close()
	parentInfo, e := parent.Stat()
	if e != nil {
		return e
	}
	if !os.SameFile(parentInfo, originalParent) {
		return errJobChanged
	}
	src, e := os.Open(dir)
	if e != nil {
		return e
	}
	defer src.Close()
	id, e := identity(info)
	if e != nil {
		return e
	}
	if _, e = sqlDb.DB().Exec("UPDATE finder_copy_parts SET publish_id=?,size=? WHERE job=? AND ordinal=?", id, size, j.ID, i); e != nil {
		return e
	}
	if e = fileutils.RenameExclusiveAt(int(src.Fd()), "item", int(parent.Fd()), filepath.Base(rel)); e != nil {
		return e
	}
	if e = parent.Sync(); e != nil {
		return e
	}
	if e = finishCopyPart(j, i, to, info.IsDir()); e != nil {
		return e
	}
	return os.Remove(dir)
}

func RetargetFinderJob(u *users.User, id string, ordinal int, destination string) (CopyJob, error) {
	copyWorkers.Lock()
	defer copyWorkers.Unlock()
	j, e := getCopy(u.ID, id)
	if e != nil {
		return j, e
	}
	if j.Kind != "restore" || j.State != "failed" || (j.Code != 409 && j.Code != 422) || ordinal != j.Ordinal || ordinal < 0 || ordinal >= len(j.targets) {
		return j, ErrCopyAction
	}
	if _, e = resolveFinderEntry(u, j.targets[ordinal].ToSource, destination, true); e != nil {
		return j, e
	}
	if _, e = sqlDb.DB().Exec("UPDATE finder_command_parts SET destination=? WHERE job=? AND ordinal=?", destination, id, ordinal); e != nil {
		return j, e
	}
	if e = setCopyState(id, "queued", "", false); e != nil {
		return j, e
	}
	launchCopyLocked(u.ID, id)
	return getCopy(u.ID, id)
}
func JobTargets(j CopyJob) []CopyTarget { return j.targets }
func jobInputReady(id string) bool {
	var missing int
	return sqlDb.DB().QueryRow("SELECT count(*) FROM finder_command_parts WHERE job=? AND ready=0", id).Scan(&missing) == nil && missing == 0
}

func ensureJobStage(dir string) error {
	if e := os.Mkdir(dir, 0700); e != nil && !errors.Is(e, fs.ErrExist) {
		return e
	}
	fi, e := os.Lstat(dir)
	if e != nil {
		return e
	}
	if !fi.IsDir() || fi.Mode().Perm() != 0700 {
		return errCopyVault
	}
	return nil
}

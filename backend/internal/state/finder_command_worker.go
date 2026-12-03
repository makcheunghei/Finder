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
		if e = authorizeFinderJobTarget(ctx, j.Kind, t); e != nil {
			return e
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
		ctx, e = RefreshFinderJobAuthorization(ctx)
		if e != nil {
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
			e = executeTrashCommand(ctx, &u, j.Kind, t, tid, guard)
		case "move":
			p.guard = guard
			if finderJobAuthorityFrom(ctx).ref != "" {
				handled, moveErr := executeScopedCrossMove(ctx, &u, j, i, t, p)
				if moveErr != nil {
					return moveErr
				}
				if handled {
					if e := completeCommandItem(j.ID, i); e != nil {
						return e
					}
					continue
				}
			}
			target, decision, err := prepareTransfer(ctx, &u, j, i, transferTarget(t, p), p)
			if err != nil {
				return err
			}
			if decision.choice == "skip" {
				continue
			}
			e = publishTransfer(ctx, &u, j.Kind, target, decision, func() error { return executeExistingCommand(ctx, &u, j.Kind, target, guard, partSession(j.ID, i)) })
			if errors.Is(e, fs.ErrExist) || errors.Is(e, ErrFinderConflict) {
				return errTransferExpanded
			}
		case "reindex":
			if finderReindexExecutor == nil {
				return &JobFailure{Code: 501, Message: "Reindex executor is unavailable."}
			}
			e = finderReindexExecutor(ctx, &u, j.Kind, t, "", partSession(j.ID, i))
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
		if err := finishMovedDirectories(ctx, &u, j); err != nil {
			return err
		}
		return cleanScopedMoveStages(&u, j, false)
	}
	return cleanupGeneratedArchiveStages(j)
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
func executeTrashCommand(ctx context.Context, u *users.User, kind string, t CopyTarget, tid, guard string) error {
	if kind == "empty" || kind == "purge" {
		return finderTrashPurge(ctx, u, tid, guard)
	}
	finderOps.Lock()
	defer finderOps.Unlock()
	if kind == "restore" {
		_, _, e := finderTrashRestore(ctx, u, tid, t.ToPath)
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
	_, e = finderTrashPutForJob(ctx, u, tid, t.FromSource, t.FromPath, "", guard)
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
	size, e := treeSizeAndAccess(from, u, from.real, nil)
	if e != nil {
		return e
	}
	if _, e = treeSizeAndAccess(to, u, from.real, nil); e != nil {
		return e
	}
	if err := authorizeFinderJobTree(ctx, t.FromSource, t.FromPath, from.real, "read", "modify", "delete"); err != nil {
		return err
	}
	if err := authorizeFinderJobTree(ctx, t.ToSource, t.ToPath, from.real, "create"); err != nil {
		return err
	}
	if err := authorizeFinderJobLinks(ctx, t.ToSource, t.ToPath, from.real); err != nil {
		return err
	}
	if err := authorizeFinderJobTarget(ctx, kind, t); err != nil {
		return err
	}
	if finderJobAuthorityFrom(ctx).ref != "" {
		return executeScopedRenameMove(ctx, u, t, from, to, guard, size, session)
	}
	return finderCommitMutation(func() error {
		return runFileCommand(context.WithoutCancel(ctx), u, kind, t, "", session)
	})
}
func generatedOutput(kind string) bool {
	switch kind {
	case "mkdir", "create", "upload", "archive", "extract":
		return true
	}
	return false
}
func cleanCommandStage(j CopyJob) error {
	if j.Kind == "move" {
		var owner uint64
		if err := sqlDb.DB().QueryRow("SELECT owner FROM finder_copies WHERE id=?", j.ID).Scan(&owner); err != nil {
			return err
		}
		u, err := GetUserByID(owner)
		if err != nil {
			return err
		}
		return cleanScopedMoveStages(&u, j, true)
	}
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
	archive := j.Kind == "archive" || j.Kind == "extract"
	conflicts := archive && (finderJobAuthorityFrom(ctx).ref != "" || t.ConflictPolicy != "")
	t = transferTarget(t, part)
	dir, err := partDir(t, j.ID, i)
	if err != nil {
		return err
	}
	staged := filepath.Join(dir, "item")
	mapped := false
	if j.Kind == "extract" {
		child, ok, err := generatedArchiveStage(j, i, t)
		if err != nil {
			return err
		}
		if ok {
			staged, mapped = child, true
		}
		if err := generatedArchiveCheckParents(u, j, i); err != nil {
			return err
		}
	}
	if done, err := recoverCopyPartAt(u, j, i, part, staged, !mapped); err != nil || done {
		return err
	}
	to, err := resolveFinderEntry(u, t.ToSource, t.ToPath, true)
	if err != nil {
		return err
	}
	if !conflicts {
		if err = vacant(to); err != nil {
			return err
		}
	}
	originalParent, err := os.Stat(filepath.Dir(to.real))
	if err != nil {
		return err
	}
	if archive {
		if err := verifyFinderArchiveInputs(ctx, u, j.Kind, t, guard); err != nil {
			return err
		}
	}
	info, err := os.Lstat(staged)
	reuseStage := archive && part.sum != "" && err == nil
	if reuseStage {
		stagedID, err := identity(info)
		if err != nil {
			return err
		}
		if part.sum != "generated:"+stagedID {
			return errCopyPartial
		}
	}
	if !mapped && !reuseStage && part.publish == "" {
		if j.Kind != "upload" {
			if err = removeCopyStage(dir); err != nil {
				return err
			}
		}
		if err = ensureJobStage(dir); err != nil {
			return err
		}
		switch {
		case j.Kind == "mkdir" || j.Kind == "upload" && t.Directory:
			err = os.Mkdir(staged, fileutils.EffectiveDirPerm())
			if errors.Is(err, fs.ErrExist) {
				err = nil
			}
		case j.Kind == "create" || j.Kind == "upload" && t.Size == 0:
			var f *os.File
			f, err = os.OpenFile(staged, os.O_CREATE|os.O_RDWR, fileutils.EffectiveFilePerm())
			if err == nil {
				err = f.Close()
			}
		case j.Kind == "upload":
			var stat fs.FileInfo
			stat, err = os.Lstat(staged)
			if err == nil && (!stat.Mode().IsRegular() || stat.Size() != t.Size) {
				return errJobInput
			}
		default:
			err = runFileCommand(ctx, u, j.Kind, t, staged, partSession(j.ID, i))
		}
		if err != nil {
			if archive {
				return errors.Join(err, removeCopyStage(dir))
			}
			return err
		}
		info, err = os.Lstat(staged)
		if archive && err == nil {
			stagedID, err := identity(info)
			if err != nil {
				return err
			}
			if _, err = sqlDb.DB().Exec("UPDATE finder_copy_parts SET fingerprint=? WHERE job=? AND ordinal=?", "generated:"+stagedID, j.ID, i); err != nil {
				return err
			}
		}
	}
	if err != nil {
		return err
	}
	ctx, err = RefreshFinderJobAuthorization(ctx)
	if err != nil {
		return err
	}
	latest, err := GetUserByID(u.ID)
	if err != nil {
		return ErrFinderPermission
	}
	u = &latest
	current, err := resolveFinderEntry(u, t.ToSource, t.ToPath, true)
	if err != nil {
		return err
	}
	if current.real != to.real {
		return errJobChanged
	}
	to = current
	if archive {
		if err := verifyFinderArchiveInputs(ctx, u, j.Kind, t, guard); err != nil {
			return err
		}
	}
	var decision transferDecision
	from := finderEntry{real: staged}
	if conflicts {
		_, statErr := os.Lstat(to.real)
		if statErr == nil {
			binding, family, err := conflictBinding(from, to)
			if err != nil {
				return err
			}
			t, decision, err = chooseFinderTransfer(ctx, u, j, i, t, part, binding, family)
			if err != nil {
				return err
			}
			switch decision.choice {
			case "skip":
				if err := expandOrSkip(ctx, u, j, i, t, part, from, to, "skip", binding); err != nil {
					return err
				}
				if !mapped {
					return removeCopyStage(dir)
				}
				return nil
			case "merge":
				return expandGeneratedArchiveMerge(ctx, u, j, i, t, staged, to, decision)
			case "keepBoth":
				to, err = resolveFinderEntry(u, t.ToSource, t.ToPath, true)
				if err != nil {
					return err
				}
			}
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return statErr
		}
	}
	size, err := treeSizeAndAccess(to, u, staged, nil)
	if err != nil {
		return err
	}
	checks := BuildCopyMoveReserveChecks(u, t.ToSource, to.idx.Path, "", to.indexPath, "copy", size, 0, "", 0)
	if archive && info.IsDir() {
		checks, err = finderStagedTreeQuotaChecks(u, t.ToSource, to, staged)
		if err != nil {
			return err
		}
	}
	session := partSession(j.ID, i)
	if err = ReserveQuota(session, checks); err != nil {
		if archive {
			if mapped {
				err = errors.Join(err, cleanupGeneratedArchiveStages(j))
			} else {
				_, resetErr := sqlDb.DB().Exec("UPDATE finder_copy_parts SET fingerprint='',publish_id='' WHERE job=? AND ordinal=? AND finished=0", j.ID, i)
				err = errors.Join(err, resetErr, removeCopyStage(dir))
			}
		}
		return errors.Join(ErrFinderQuota, err)
	}
	defer ReleaseQuota(session)
	root, rel, err := scopeRoot(to)
	if err != nil {
		return err
	}
	defer root.Close()
	parent, err := root.Open(filepath.Dir(rel))
	if err != nil {
		return err
	}
	defer parent.Close()
	parentInfo, err := parent.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(parentInfo, originalParent) {
		return errJobChanged
	}
	src, err := os.Open(filepath.Dir(staged))
	if err != nil {
		return err
	}
	defer src.Close()
	id, err := identity(info)
	if err != nil {
		return err
	}
	if _, err = sqlDb.DB().Exec("UPDATE finder_copy_parts SET publish_id=?,size=? WHERE job=? AND ordinal=?", id, size, j.ID, i); err != nil {
		return err
	}
	run := func() error {
		if err := authorizeFinderJobTarget(ctx, j.Kind, t); err != nil {
			return err
		}
		if err := authorizeFinderJobTree(ctx, t.ToSource, t.ToPath, staged, "create"); err != nil {
			return err
		}
		if j.Kind == "extract" {
			if err := generatedArchiveCheckParents(u, j, i); err != nil {
				return err
			}
		}
		return finderCommitMutation(func() error {
			return fileutils.RenameExclusiveAt(int(src.Fd()), filepath.Base(staged), int(parent.Fd()), filepath.Base(rel))
		})
	}
	if decision.choice == "replace" {
		err = publishFinderReplacement(ctx, u, j.Kind, t, from, decision, run)
	} else {
		err = run()
	}
	if archive && (errors.Is(err, fs.ErrExist) || errors.Is(err, ErrFinderConflict)) {
		return errTransferExpanded
	}
	if err != nil {
		return err
	}
	if err = parent.Sync(); err != nil {
		return err
	}
	if err = finishCopyPart(j, i, to, info.IsDir()); err != nil {
		return err
	}
	if !mapped {
		return os.Remove(dir)
	}
	return nil
}

func verifyFinderArchiveInputs(ctx context.Context, u *users.User, kind string, t CopyTarget, guard string) error {
	fresh, err := prepareJobItem(u, kind, &t)
	if err != nil {
		return err
	}
	if fresh != guard {
		return errJobChanged
	}
	for _, input := range t.Paths {
		if err := AuthorizeFinderJobPath(ctx, "read-tree", t.FromSource, input); err != nil {
			return err
		}
	}
	return nil
}

func finderStagedTreeQuotaChecks(u *users.User, source string, to finderEntry, staged string) ([]QuotaReserveCheck, error) {
	totals := make(map[string]QuotaReserveCheck)
	err := filepath.WalkDir(staged, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(staged, name)
		if err != nil {
			return err
		}
		toPath := path.Join(to.indexPath, filepath.ToSlash(rel))
		for _, check := range BuildCopyMoveReserveChecks(u, source, to.idx.Path, "", toPath, "copy", info.Size(), 0, "", 0) {
			check.DeltaBytes += totals[check.QuotaID].DeltaBytes
			totals[check.QuotaID] = check
		}
		return nil
	})
	checks := make([]QuotaReserveCheck, 0, len(totals))
	for _, check := range totals {
		checks = append(checks, check)
	}
	return checks, err
}

func RetargetFinderJob(u *users.User, id string, ordinal int, destination string) (CopyJob, error) {
	return RetargetFinderMCPJob(context.Background(), u, "", id, ordinal, destination)
}

func RetargetFinderMCPJob(ctx context.Context, u *users.User, ref, id string, ordinal int, destination string) (CopyJob, error) {
	ctx, prior, next, err := finderJobControlAuthority(ctx, u.ID, id, ref)
	if err != nil {
		return CopyJob{}, err
	}
	copyWorkers.Lock()
	defer copyWorkers.Unlock()
	j, e := getCopy(u.ID, id)
	if e != nil {
		return j, e
	}
	if j.Kind != "restore" || j.State != "failed" || (j.Code != 409 && j.Code != 422) || ordinal != j.Ordinal || ordinal < 0 || ordinal >= len(j.targets) {
		return j, ErrCopyAction
	}
	if e = validateFinderJobControlAuthority(ctx, u.ID, j, prior, next); e != nil {
		return j, e
	}
	if e = AuthorizeFinderJobPath(ctx, "create-tree", j.targets[ordinal].ToSource, destination); e != nil {
		return j, e
	}
	if _, e = resolveFinderEntry(u, j.targets[ordinal].ToSource, destination, true); e != nil {
		return j, e
	}
	tx, err := sqlDb.DB().Begin()
	if err != nil {
		return j, err
	}
	defer rollbackFinderTx(tx)
	if e = next.save(tx, id); e != nil {
		return j, e
	}
	if _, e = tx.Exec("UPDATE finder_command_parts SET destination=? WHERE job=? AND ordinal=?", destination, id, ordinal); e != nil {
		return j, e
	}
	if _, e = tx.Exec("UPDATE finder_copies SET state='queued',reason='',restart=0,rate=0,updated=? WHERE id=?",
		time.Now().UnixMilli(), id); e != nil {
		return j, e
	}
	if e = tx.Commit(); e != nil {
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

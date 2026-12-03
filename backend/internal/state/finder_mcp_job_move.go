package state

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/internal/adapters/fs/fileutils"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
)

func executeScopedCrossMove(ctx context.Context, u *users.User, j CopyJob, i int, t CopyTarget, part copyPart) (bool, error) {
	t = transferTarget(t, part)
	from, err := jobEntry(u, t.FromSource, t.FromPath)
	if err != nil {
		return false, err
	}
	to, err := resolveFinderEntry(u, t.ToSource, t.ToPath, true)
	if err != nil {
		return false, err
	}
	if part.publish != "" {
		info, err := os.Lstat(to.real)
		if err == nil {
			id, err := identity(info)
			if err != nil {
				return true, err
			}
			if id == part.publish {
				if err := finishScopedCrossMove(ctx, u, j, i, t, part); err != nil {
					return true, err
				}
				return true, finishCopyPart(j, i, to, info.IsDir())
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return true, err
		}
		stage, err := partDir(t, j.ID, i)
		if err != nil {
			return true, err
		}
		staged, err := os.Lstat(filepath.Join(stage, "item"))
		if err != nil {
			return true, errors.Join(ErrFinderConflict, errCopyDelivery, err)
		}
		stageID, err := identity(staged)
		if err != nil || stageID != part.publish {
			return true, errors.Join(ErrFinderConflict, errCopyDelivery, err)
		}
	}
	source, err := os.Lstat(from.real)
	if errors.Is(err, fs.ErrNotExist) && part.publish == "" {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	targetParent, err := os.Stat(filepath.Dir(to.real))
	if err != nil {
		return true, err
	}
	fromDev, _, err := finderIdentity(source)
	if err != nil {
		return true, err
	}
	toDev, _, err := finderIdentity(targetParent)
	if err != nil {
		return true, err
	}
	if fromDev == toDev && part.sum == "" {
		return false, nil
	}
	target, decision, err := prepareTransfer(ctx, u, j, i, t, part)
	if err != nil || decision.choice == "skip" {
		return true, err
	}
	plan, err := planCopy(ctx, u, j.Kind, target, j.targets[i].ToPath)
	if err != nil {
		return true, err
	}
	if part.sum != "" && part.sum != plan.sum {
		return true, errCopyChanged
	}
	part.sum, part.size = plan.sum, plan.bytes
	if _, err = sqlDb.DB().Exec("UPDATE finder_copy_parts SET fingerprint=?,size=? WHERE job=? AND ordinal=?", part.sum, part.size, j.ID, i); err != nil {
		return true, err
	}
	meter := copyMeter{sample: time.Now()}
	return true, writeCopyPart(ctx, u, j, i, target, part, decision, plan, &meter, make([]byte, 1024*1024), make([]byte, 1024*1024))
}

func scopedMoveSourceStage(t CopyTarget, job string, i int) (string, error) {
	vault, err := finderVault(t.FromSource)
	if err != nil {
		return "", err
	}
	return filepath.Join(vault, fmt.Sprintf(".move-source-%s-%d", job, i)), nil
}

// Destination publication and source removal are separately recoverable. If the
// grant expires after publication, keep both until an authorized resume.
func finishScopedCrossMove(ctx context.Context, u *users.User, j CopyJob, i int, t CopyTarget, part copyPart) error {
	ctx, err := RefreshFinderJobAuthorization(ctx)
	if err != nil {
		return err
	}
	if err := authorizeFinderJobTarget(ctx, j.Kind, t); err != nil {
		return err
	}
	latest, err := GetUserByID(u.ID)
	if err != nil {
		return ErrFinderPermission
	}
	u = &latest
	from, err := jobEntry(u, t.FromSource, t.FromPath)
	if err != nil {
		return err
	}
	to, err := resolveFinderEntry(u, t.ToSource, t.ToPath, true)
	if err != nil {
		return err
	}
	receipt, err := os.Lstat(to.real)
	if err != nil {
		return err
	}
	destID, err := identity(receipt)
	if err != nil {
		return err
	}
	if destID != part.publish {
		return errCopyDelivery
	}
	sourceStage, err := scopedMoveSourceStage(t, j.ID, i)
	if err != nil {
		return err
	}
	parked := filepath.Join(sourceStage, "item")
	parkedGuard, err := jobIdentity(finderEntry{real: parked})
	if err == nil {
		if parkedGuard != part.guard {
			return errJobUncertain
		}
		return runFileCommand(context.WithoutCancel(ctx), u, "recoverMove", t, "", partSession(j.ID, i))
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	guard, err := jobIdentity(from)
	if err != nil {
		return err
	}
	if guard != part.guard {
		return errJobChanged
	}
	plan, err := planCopy(ctx, u, j.Kind, t, j.targets[i].ToPath)
	if err != nil {
		return err
	}
	if plan.sum != part.sum {
		return errCopyChanged
	}
	if err := verifyScopedMoveTree(ctx, plan); err != nil {
		return err
	}
	// Hashing may take longer than the access token lifetime. Reload before
	// detaching the source, including after a successful destination rename.
	ctx, err = RefreshFinderJobAuthorization(ctx)
	if err != nil {
		return err
	}
	final, err := planCopy(ctx, u, j.Kind, t, j.targets[i].ToPath)
	if err != nil || final.sum != part.sum {
		if err != nil {
			return err
		}
		return errCopyChanged
	}
	currentDest, err := os.Lstat(final.to.real)
	if err != nil || !os.SameFile(receipt, currentDest) {
		return errors.Join(err, errCopyDelivery)
	}
	if err := ensureJobStage(sourceStage); err != nil {
		return err
	}
	root, relative, err := scopeRoot(final.from)
	if err != nil {
		return err
	}
	defer root.Close()
	parent, err := root.Open(filepath.Dir(relative))
	if err != nil {
		return err
	}
	defer parent.Close()
	park, err := os.Open(sourceStage)
	if err != nil {
		return err
	}
	defer park.Close()
	if err := authorizeFinderJobTarget(ctx, j.Kind, t); err != nil {
		return err
	}
	if err := finderCommitMutation(func() error {
		return fileutils.RenameExclusiveAt(int(parent.Fd()), filepath.Base(relative), int(park.Fd()), "item")
	}); err != nil {
		return err
	}
	if err := errors.Join(parent.Sync(), park.Sync()); err != nil {
		return err
	}
	return runFileCommand(context.WithoutCancel(ctx), u, "recoverMove", t, "", partSession(j.ID, i))
}

func verifyScopedMoveTree(ctx context.Context, plan copyPlan) error {
	source, from, err := scopeRoot(plan.from)
	if err != nil {
		return err
	}
	defer source.Close()
	destination, to, err := scopeRoot(plan.to)
	if err != nil {
		return err
	}
	defer destination.Close()
	a, b := make([]byte, 1024*1024), make([]byte, 1024*1024)
	for _, n := range plan.nodes {
		if err := ctx.Err(); err != nil {
			return err
		}
		src, dst := filepath.Join(from, n.Rel), filepath.Join(to, n.Rel)
		target, err := destination.Lstat(dst)
		if err != nil {
			return err
		}
		if target.Mode() != n.Mode {
			return errCopyDelivery
		}
		attrs, err := fileutils.ReadCopyAttributes(destination, dst)
		if err != nil || attributeDigest(attrs) != n.AttrHash {
			return errors.Join(err, errCopyDelivery)
		}
		if n.Mode.IsRegular() {
			if target.Size() != n.Size {
				return errCopyDelivery
			}
			if err := compareScopedMoveFiles(ctx, source, destination, src, dst, n.Size, a, b); err != nil {
				return err
			}
		} else if n.Mode&fs.ModeSymlink != 0 {
			if link, err := destination.Readlink(dst); err != nil || link != n.Link {
				return errors.Join(err, errCopyDelivery)
			}
		}
	}
	seen := make(map[string]struct{})
	err = fs.WalkDir(destination.FS(), filepath.ToSlash(to), func(name string, _ fs.DirEntry, err error) error {
		seen[name] = struct{}{}
		return err
	})
	planned := make(map[string]struct{}, len(plan.nodes))
	for _, n := range plan.nodes {
		planned[filepath.ToSlash(filepath.Join(to, n.Rel))] = struct{}{}
	}
	if err != nil || !maps.Equal(seen, planned) {
		return errors.Join(err, errCopyDelivery)
	}
	return nil
}

func compareScopedMoveFiles(ctx context.Context, source, dest *os.Root, src, dst string, remain int64, a, b []byte) error {
	from, err := source.Open(src)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := dest.Open(dst)
	if err != nil {
		return err
	}
	defer to.Close()
	for remain > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(int64(len(a)), remain)
		if _, err := io.ReadFull(from, a[:n]); err != nil {
			return err
		}
		if _, err := io.ReadFull(to, b[:n]); err != nil {
			return err
		}
		if !bytes.Equal(a[:n], b[:n]) {
			return errCopyDelivery
		}
		remain -= n
	}
	return nil
}

func cleanScopedMoveStages(u *users.User, j CopyJob, cancel bool) error {
	for i, t := range j.targets {
		p, err := readCopyPart(j.ID, i)
		if err != nil {
			return err
		}
		if p.sum == "" {
			continue
		}
		if cancel {
			dir, err := partDir(t, j.ID, i)
			if err != nil {
				return err
			}
			if err := removeCopyStage(dir); err != nil {
				return err
			}
			ReleaseQuota(partSession(j.ID, i))
		}
		stage, err := scopedMoveSourceStage(t, j.ID, i)
		if err != nil {
			return err
		}
		if _, err := os.Lstat(filepath.Join(stage, "item")); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if !p.done {
			// A paused/revoked move can have published the copy without
			// moving the original. Preserve any parked original for recovery.
			continue
		}
		to, err := jobEntry(u, t.ToSource, transferTarget(t, p).ToPath)
		if err != nil {
			return err
		}
		info, err := os.Lstat(to.real)
		if err != nil {
			return err
		}
		id, err := identity(info)
		if err != nil || id != p.publish {
			return errors.Join(err, errCopyDelivery)
		}
		if err := removeCopyStage(stage); err != nil {
			return err
		}
	}
	return nil
}

func executeScopedRenameMove(ctx context.Context, u *users.User, t CopyTarget, from, to finderEntry, guard string, size int64, session string) error {
	src, fromRel, err := scopeRoot(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, toRel, err := scopeRoot(to)
	if err != nil {
		return err
	}
	defer dst.Close()
	srcParent, err := src.Open(filepath.Dir(fromRel))
	if err != nil {
		return err
	}
	defer srcParent.Close()
	dstParent, err := dst.Open(filepath.Dir(toRel))
	if err != nil {
		return err
	}
	defer dstParent.Close()
	action := "move"
	if from.idx.Path != to.idx.Path {
		action = "copy"
	}
	checks := BuildCopyMoveReserveChecks(u, t.ToSource, to.idx.Path, from.indexPath, to.indexPath, action, size, 0, "", 0)
	if err := ReserveQuota(session, checks); err != nil {
		return errors.Join(ErrFinderQuota, err)
	}
	defer ReleaseQuota(session)
	if err := authorizeFinderJobTarget(ctx, "move", t); err != nil {
		return err
	}
	// Check the captured source and avoid the legacy copy/unlink fallback when a
	// mount changes during this item. A retry uses the scoped cross-device path.
	if current, err := jobIdentity(from); err != nil || current != guard {
		return errors.Join(errJobChanged, err)
	}
	if err := finderCommitMutation(func() error {
		return fileutils.RenameExclusiveAt(int(srcParent.Fd()), filepath.Base(fromRel), int(dstParent.Fd()), filepath.Base(toRel))
	}); err != nil {
		return err
	}
	if err := errors.Join(srcParent.Sync(), dstParent.Sync()); err != nil {
		return err
	}
	return runFileCommand(context.WithoutCancel(ctx), u, "recoverMove", t, "", session)
}

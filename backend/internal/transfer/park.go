package transfer

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"path"
	"sync"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"golang.org/x/sys/unix"
)

func (o *operation) retireSource(ctx context.Context) (jobs.Result, error) {
	park, err := o.parkPoint()
	if err != nil {
		return jobs.Result{}, reconcile(err)
	}
	defer park.dir.Close()
	info, parked, err := statExists(park)
	if err != nil {
		return jobs.Result{}, reconcile(err)
	}
	if !parked {
		if o.p.Phase == verified {
			// The private name was durably removed; never touch a new file
			// that a writer created at the old source path.
			if err := park.dir.Sync(); err != nil {
				return jobs.Result{}, reconcile(err)
			}
			return o.finish(ctx, "completed", "")
		}
		to, err := o.freshParent(o.dst, o.p.To, o.p.ToParent)
		if err != nil {
			return o.finish(ctx, "failed", "destination parent changed; source retained")
		}
		dest, err := to.dir.Stat(to.name)
		to.dir.Close()
		if err != nil || !stableRevision(o.p.Destination, dest) {
			return o.finish(ctx, "failed", "destination changed; source retained")
		}
		from, err := o.freshParent(o.src, o.p.From, o.p.FromParent)
		if err != nil {
			return o.finish(ctx, "failed", "source parent changed after destination publication")
		}
		defer from.dir.Close()
		orig, err := from.dir.Stat(from.name)
		if err != nil || !stableRevision(o.p.Origin, orig) {
			return o.finish(ctx, "failed", "source changed after destination publication; source retained")
		}
		if err := o.refresh(ctx); err != nil {
			return o.finish(ctx, "failed", "source access could not be verified; source retained")
		}
		for _, leaf := range o.p.Tree.Nodes {
			if err := o.authorizePath(ctx, o.t.Item.FromSource, path.Join(o.p.From, leaf.Path), policy.View|policy.Delete); err != nil {
				return o.finish(ctx, "failed", "source access was revoked; source retained")
			}
		}
		if err := from.dir.RenameNoReplace(from.name, park.dir, park.name); err != nil {
			if uncertainRename(err) || errors.Is(err, fs.ErrExist) {
				return jobs.Result{}, reconcile(err)
			}
			return o.finish(ctx, "failed", "could not park source after publishing destination")
		}
		if err := o.at(AfterPark); err != nil {
			return jobs.Result{}, err
		}
		if err := syncRename(from.dir, park.dir); err != nil {
			return jobs.Result{}, reconcile(err)
		}
		info, err = park.dir.Stat(park.name)
		if err != nil {
			return jobs.Result{}, reconcile(err)
		}
	} else {
		from, err := o.freshParent(o.src, o.p.From, o.p.FromParent)
		if err != nil {
			return o.beginRestore(ctx, info, "source parent changed while parked; source returned to a visible path")
		}
		defer from.dir.Close()
		if err := syncRename(from.dir, park.dir); err != nil {
			return jobs.Result{}, reconcile(err)
		}
	}
	if err := o.at(BeforeVerify); err != nil {
		return jobs.Result{}, err
	}
	if o.p.Phase == verified {
		if err := o.recoverRetirement(park); err != nil {
			return jobs.Result{}, reconcile(err)
		}
	}
	if err := o.verifyParkAndDestination(ctx, park); err != nil {
		return o.beginRestore(ctx, info, "source or destination changed during move; source returned to a visible path")
	}
	if o.p.Phase != verified {
		o.p.Phase = verified
		if err := o.save(ctx); err != nil {
			return jobs.Result{}, reconcile(err)
		}
		if err := o.at(AfterVerify); err != nil {
			return jobs.Result{}, err
		}
	}
	if err := o.verifyPublishedRevision(ctx); err != nil {
		return o.beginRestore(ctx, info, "destination changed before source cleanup; source returned to a visible path")
	}
	if err := o.removeVerified(park); err != nil {
		if recoverErr := o.recoverRetirement(park); recoverErr != nil {
			return jobs.Result{}, reconcile(errors.Join(err, recoverErr))
		}
		current, statErr := park.dir.Stat(park.name)
		if statErr != nil {
			return jobs.Result{}, reconcile(errors.Join(err, statErr))
		}
		return o.beginRestore(ctx, current, "source cleanup was interrupted; remaining items returned to a visible path")
	}
	if err := park.dir.Sync(); err != nil {
		return jobs.Result{}, reconcile(err)
	}
	return o.finish(ctx, "completed", "")
}

func (o *operation) verifyParkAndDestination(ctx context.Context, park point) error {
	to, err := o.freshParent(o.dst, o.p.To, o.p.ToParent)
	if err != nil {
		return err
	}
	defer to.dir.Close()
	dest, err := to.dir.Stat(to.name)
	if err != nil || !stableRevision(o.p.Destination, dest) {
		return errChanged
	}
	if o.p.Phase == verified {
		if err := o.p.Tree.verify(ctx, to, true, true, true, false); err != nil {
			return err
		}
		return o.p.Tree.verifyRemainder(ctx, park, ".")
	}
	parked, err := park.dir.Stat(park.name)
	if err != nil {
		return err
	}
	// Reserve two places for the caller and destination traversal. All
	// other hash workers share one budget and one set of buffers.
	workers := newTreeWorkers()
	v := o.p.Tree.verifier(make(treeWorkers, max(0, cap(workers)-1)))
	var wait sync.WaitGroup
	var destErr error
	wait.Go(func() {
		destErr = v.walk(ctx, to, ".", true, true, true, false)
	})
	srcErr := v.walk(ctx, park, ".", false, true, true, true)
	wait.Wait()
	if err := errors.Join(srcErr, destErr); err != nil {
		return err
	}
	// Re-stat both trees after the entire hash pass. This catches writes
	// to an early file during the hashing of a sibling or the other tree.
	if err := v.walk(ctx, to, ".", true, true, false, false); err != nil {
		return err
	}
	if err := v.walk(ctx, park, ".", false, true, false, false); err != nil {
		return err
	}
	afterDst, dstErr := to.dir.Stat(to.name)
	afterSrc, srcErr := park.dir.Stat(park.name)
	if dstErr != nil || srcErr != nil || !stableRevision(dest, afterDst) || !stableRevision(parked, afterSrc) {
		return errChanged
	}
	return nil
}

func (o *operation) verifyPublishedRevision(ctx context.Context) error {
	to, err := o.freshParent(o.dst, o.p.To, o.p.ToParent)
	if err != nil {
		return err
	}
	defer to.dir.Close()
	dest, err := to.dir.Stat(to.name)
	if err != nil || !stableRevision(o.p.Destination, dest) {
		return errChanged
	}
	return o.p.Tree.verify(ctx, to, true, true, false, false)
}

func (o *operation) beginRestore(ctx context.Context, info source.WriteInfo, reason string) (jobs.Result, error) {
	o.p.Phase, o.p.Recovery, o.p.Reason = restoring, info, reason
	if err := o.save(ctx); err != nil {
		return jobs.Result{}, reconcile(err)
	}
	return o.restoreSource(ctx)
}

func (o *operation) restoreSource(ctx context.Context) (jobs.Result, error) {
	park, err := o.parkPoint()
	if err != nil {
		return jobs.Result{}, reconcile(err)
	}
	defer park.dir.Close()
	info, exists, err := statExists(park)
	if err != nil {
		return jobs.Result{}, reconcile(err)
	}
	if !exists {
		if o.p.Visible == "" {
			return jobs.Result{}, reconcile(errors.New("park and recovery path unavailable"))
		}
		if err := o.verifyRestored(park.dir); err != nil {
			return jobs.Result{}, err
		}
		return o.finish(ctx, "failed", o.p.Reason)
	}
	if !stableObject(o.p.Recovery, info) {
		return jobs.Result{}, reconcile(errors.New("parked source identity changed during recovery"))
	}
	// Prefer the original parent. If it was removed, find an accessible
	// surviving ancestor within the user's source scope for visible recovery.
	target, fullPath, err := o.recoveryParent(ctx)
	if err != nil {
		return jobs.Result{}, reconcile(err)
	}
	defer target.dir.Close()
	for range 1000 {
		chosen := target.name
		if _, occupied, err := statExists(target); err != nil {
			return jobs.Result{}, reconcile(err)
		} else if occupied {
			chosen, err = pickName(target, info.Mode.IsDir(), "recovered ")
			if err != nil {
				return jobs.Result{}, reconcile(err)
			}
		}
		o.p.Visible = path.Join(path.Dir(fullPath), chosen)
		if err := o.save(ctx); err != nil {
			return jobs.Result{}, reconcile(err)
		}
		err := park.dir.RenameNoReplace(park.name, target.dir, chosen)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return jobs.Result{}, reconcile(err)
		}
		if err := syncRename(park.dir, target.dir); err != nil {
			return jobs.Result{}, reconcile(err)
		}
		if err := o.verifyRestored(park.dir); err != nil {
			return jobs.Result{}, err
		}
		return o.finish(ctx, "failed", o.p.Reason)
	}
	return jobs.Result{}, reconcile(failure(http.StatusConflict, "no available visible recovery name"))
}

func (o *operation) verifyRestored(park *source.WriteDir) error {
	visible, err := openPoint(o.src, source.FilesArea, o.p.Visible)
	if err == nil {
		defer visible.dir.Close()
		info, statErr := visible.dir.Stat(visible.name)
		if statErr == nil && stableObject(o.p.Recovery, info) {
			return reconcile(syncRename(park, visible.dir))
		}
	}
	// The no-replace rename made the source visible, but an external
	// process subsequently changed its pathname. Do not claim its slot.
	o.p.Visible = ""
	o.p.Reason = "source left private storage but its visible path changed during recovery"
	return reconcile(park.Sync())
}

func (o *operation) recoveryParent(ctx context.Context) (point, string, error) {
	for parent := path.Dir(o.p.From); ; parent = path.Dir(parent) {
		name := path.Join(parent, path.Base(o.p.From))
		// Restoring in the original parent returns a previously visible
		// object even if the user's authority has subsequently changed.
		if parent == path.Dir(o.p.From) || o.authorizePath(ctx, o.t.Item.FromSource, name, policy.View|policy.Create) == nil {
			if loc, err := openPoint(o.src, source.FilesArea, name); err == nil {
				return loc, name, nil
			}
		}
		if parent == "/" {
			return point{}, "", errors.New("original source parent unavailable for visible recovery")
		}
	}
}

func restoreName(from, to point, info source.WriteInfo, label string) (string, error) {
	name := to.name
	for range 1000 {
		err := from.dir.RenameNoReplace(from.name, to.dir, name)
		if errors.Is(err, fs.ErrExist) {
			name, err = pickName(to, info.Mode.IsDir(), label)
			if err == nil {
				continue
			}
		}
		if err != nil {
			return "", err
		}
		return name, syncRename(from.dir, to.dir)
	}
	return "", unix.EEXIST
}

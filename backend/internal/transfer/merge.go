package transfer

import (
	"context"
	"errors"
	"net/http"
	"path"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/source"
)

type mergeChild struct {
	Name string
	Info source.WriteInfo
}

func (o *operation) planMerge(ctx context.Context, target source.WriteInfo) error {
	p, err := openPoint(o.src, source.FilesArea, o.p.From)
	if err != nil {
		return err
	}
	defer p.dir.Close()
	dir, err := p.dir.OpenDir(p.name)
	if err != nil {
		return err
	}
	defer dir.Close()
	info, err := dir.Self()
	if err != nil || !stableRevision(o.p.Origin, info) {
		return pathFailure(errChanged)
	}
	names, err := dir.ReadNames()
	if err != nil {
		return err
	}
	for _, name := range names {
		info, err := dir.Stat(name)
		if err != nil {
			return err
		}
		o.p.Children = append(o.p.Children, mergeChild{Name: name, Info: info})
	}
	if o.move() {
		o.p.MergeAttrs, err = dir.UserAttributes()
		if err != nil {
			return err
		}
	}
	o.p.Phase, o.p.MergeTarget = merging, &target
	return o.save(ctx)
}

func (o *operation) merge(ctx context.Context) (jobs.Result, error) {
	result := jobs.Result{}
	// Completed children keep their receipts while a later child waits for
	// input. Traverse the stable list even during cancellation to reconcile
	// the first in-flight child before returning the published effects.
	for _, child := range o.p.Children {
		branch := path.Join(o.branch, child.Name)
		saved, err := o.s.load(ctx, o.t, branch)
		if err != nil {
			return result, err
		}
		if saved.Phase == "" || saved.Phase == waiting {
			if err := o.checkpoint(ctx, result.Copied); err != nil {
				return result, err
			}
			if err := o.checkMergeDirs(child); err != nil {
				o.p.Tree.Bytes, o.p.MergePublished = result.Copied, result.Published
				final, saveErr := o.finish(ctx, "failed", "directory changed during merge")
				final.Published = final.Published || result.Published
				return final, saveErr
			}
		}
		t := o.t
		t.Item.FromPath = path.Join(o.p.From, child.Name)
		t.Item.ToPath = path.Join(o.p.To, child.Name)
		t.Item.ConflictPolicy = "merge"
		if t.Checkpoint != nil {
			base := result.Copied
			t.Checkpoint = func(ctx context.Context, p jobs.Progress) error {
				p.Copied += base
				p.Total += base
				p.Known = false
				return o.t.Checkpoint(ctx, p)
			}
		}
		childResult, err := o.s.run(ctx, t, branch, nil)
		result.Published = result.Published || childResult.Published
		result.Copied += childResult.Copied
		if err != nil {
			return result, err
		}
		if childResult.Conflict != nil {
			result.Conflict = childResult.Conflict
			return result, nil
		}
		if childResult.State == "failed" {
			o.p.Tree.Bytes, o.p.MergePublished = result.Copied, result.Published
			final, err := o.finish(ctx, "failed", childResult.Reason)
			final.Published = result.Published
			final.RecoveryPath, final.RecoverySource = childResult.RecoveryPath, childResult.RecoverySource
			return final, err
		}
	}
	o.p.Tree.Bytes, o.p.MergePublished = result.Copied, result.Published
	if o.move() {
		// A merge is already partly committed. Reconcile the now-empty
		// source directory independently of later pause/cancel requests.
		res, err := o.pruneMerged(context.WithoutCancel(ctx))
		if err != nil || res.State != "" {
			res.Published = res.Published || result.Published
			return res, err
		}
	}
	res, err := o.finish(ctx, "merged", "")
	res.Published = res.Published || result.Published
	return res, err
}

func (o *operation) checkMergeDirs(child mergeChild) error {
	from, err := o.freshParent(o.src, path.Join(o.p.From, child.Name), o.p.Origin)
	if err != nil {
		return err
	}
	defer from.dir.Close()
	info, err := from.dir.Stat(from.name)
	if err != nil || !stableRevision(child.Info, info) {
		return errChanged
	}
	to, err := o.freshParent(o.dst, path.Join(o.p.To, child.Name), *o.p.MergeTarget)
	if err != nil {
		return err
	}
	return to.dir.Close()
}

func (o *operation) pruneMerged(ctx context.Context) (jobs.Result, error) {
	if o.p.Pruned {
		return jobs.Result{}, nil
	}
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
		from, err := o.freshParent(o.src, o.p.From, o.p.FromParent)
		if err != nil {
			return o.finish(ctx, "failed", "merged source parent changed")
		}
		defer from.dir.Close()
		current, exists, err := statExists(from)
		if err != nil {
			return jobs.Result{}, reconcile(err)
		}
		if !exists || !stableObject(o.p.Origin, current) {
			if o.p.Pruning {
				// The merge had already emptied, parked and removed the
				// original directory. Leave any external replacement alone.
				o.p.Pruned = true
				return jobs.Result{}, reconcile(o.save(ctx))
			}
			return o.finish(ctx, "failed", "merged source directory changed")
		}
		dir, err := from.dir.OpenDir(from.name)
		if err != nil {
			return jobs.Result{}, err
		}
		names, err := dir.ReadNames()
		dir.Close()
		if err != nil || len(names) != 0 {
			return jobs.Result{}, err
		}
		o.p.Pruning = true
		if err := o.save(ctx); err != nil {
			return jobs.Result{}, reconcile(err)
		}
		if err := from.dir.RenameNoReplace(from.name, park.dir, park.name); err != nil {
			return jobs.Result{}, reconcile(err)
		}
		if err := syncRename(from.dir, park.dir); err != nil {
			return jobs.Result{}, reconcile(err)
		}
		info, err = park.dir.Stat(park.name)
		if err != nil {
			return jobs.Result{}, reconcile(err)
		}
	}
	if !stableObject(o.p.Origin, info) {
		return o.beginRestore(ctx, info, "source directory changed during merge; source returned to a visible path")
	}
	// rmdir is the emptiness test and deletion in a single syscall.
	if err := park.dir.Remove(park.name, info); err != nil {
		return o.beginRestore(ctx, info, "source directory gained entries during merge; source returned to a visible path")
	}
	o.p.Pruned = true
	err = errors.Join(park.dir.Sync(), o.save(ctx))
	return jobs.Result{}, reconcile(err)
}

func (o *operation) finish(ctx context.Context, state, reason string) (jobs.Result, error) {
	o.p.Phase, o.p.Outcome, o.p.Reason = done, state, reason
	if err := o.save(ctx); err != nil {
		return jobs.Result{}, reconcile(err)
	}
	return o.result(), nil
}

func (o *operation) result() jobs.Result {
	res := jobs.Result{State: o.p.Outcome, Copied: o.p.Tree.Bytes, Reason: o.p.Reason,
		RecoveryPath: o.p.Visible, RecoverySource: o.t.Item.FromSource}
	res.Published = o.p.Destination.Identity.Inode != 0 || o.p.Pruned || o.p.MergePublished
	if o.p.To != "" && (res.Published || o.p.Outcome == "merged") {
		target := o.t.Item
		target.ToPath = o.p.To
		res.Destination = &target
	}
	return res
}

func badUndo() error {
	return failure(http.StatusConflict, "transfer cannot be undone because a published path changed")
}

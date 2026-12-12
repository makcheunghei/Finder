package transfer

import (
	"context"
	"errors"
	"io/fs"
	"path"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/trash"
	"golang.org/x/sys/unix"
)

func (o *operation) resume(ctx context.Context) (jobs.Result, error) {
	switch o.p.Phase {
	case ready:
		ok, res, err := o.publish(ctx)
		if !ok || err != nil {
			return res, err
		}
	case published, verified, restoring:
	default:
		return jobs.Result{}, errors.New("invalid transfer journal phase")
	}
	ctx = context.WithoutCancel(ctx)
	if o.p.Phase == restoring {
		return o.restoreSource(ctx)
	}
	if !o.move() || o.p.Direct {
		return o.finish(ctx, "completed", "")
	}
	return o.retireSource(ctx)
}

func (o *operation) publish(ctx context.Context) (bool, jobs.Result, error) {
	var empty jobs.Result
	to, err := openPoint(o.dst, source.FilesArea, o.p.To)
	if err != nil {
		return o.abortPublication(ctx, pathFailure(err))
	}
	defer to.dir.Close()
	dest, occupied, err := statExists(to)
	if err != nil {
		return false, empty, err
	}
	expected := o.expectedPublication().Stage
	if o.p.Direct {
		expected = o.expectedPublication().Source
	}
	var from point
	if o.p.Direct {
		from, err = openPoint(o.src, source.FilesArea, o.p.From)
	} else {
		from, err = o.stagePoint()
	}
	if err != nil {
		if occupied && stableObject(expected, dest) && errors.Is(err, fs.ErrNotExist) && o.p.Direct {
			return o.savePublished(context.WithoutCancel(ctx), to, nil, dest)
		}
		return o.abortPublication(ctx, pathFailure(err))
	}
	defer from.dir.Close()
	old, fromExists, err := statExists(from)
	if err != nil {
		return false, empty, err
	}
	parent, err := to.dir.Self()
	if err != nil {
		return false, empty, err
	}
	if occupied && stableObject(expected, dest) && (!fromExists || o.p.Direct && !stableObject(expected, old)) && stableObject(o.p.ToParent, parent) {
		// A same-volume move may have left the source name free for another
		// writer. The destination inode is the proof of our publication.
		return o.savePublished(context.WithoutCancel(ctx), to, from.dir, dest)
	}
	if !fromExists || !stableObject(o.p.ToParent, parent) {
		return o.abortPublication(ctx, errChanged)
	}
	if err := o.checkpoint(ctx, o.p.Tree.Bytes); err != nil {
		if errors.Is(err, jobs.ErrCanceled) {
			return o.abortPublication(ctx, err)
		}
		return false, empty, err
	}
	if err := o.refresh(ctx); err != nil {
		return o.abortPublication(ctx, err)
	}
	if err := o.authorize(ctx, o.p.From, o.p.To); err != nil {
		return o.abortPublication(ctx, err)
	}
	if err := o.preflightPublish(ctx, from); err != nil {
		return o.abortPublication(ctx, err)
	}
	// Check live policy again at the transition from reversible work.
	if err := o.checkpoint(ctx, o.p.Tree.Bytes); err != nil {
		return false, empty, err
	}
	ctx = context.WithoutCancel(ctx)
	if o.p.Replace != nil {
		if err := o.replace(ctx); err != nil {
			if errors.Is(err, trash.ErrUncertain) || errors.Is(err, jobs.ErrReconcile) {
				return false, empty, reconcile(err)
			}
			if errors.Is(err, trash.ErrConflict) || errors.Is(err, trash.ErrNotFound) {
				if _, receiptErr := o.s.Trash.Reconcile(ctx, o.trashKey("replace"), o.t.Actor.UserID); errors.Is(receiptErr, trash.ErrNotFound) {
					if observed, exists, stateErr := statExists(to); stateErr == nil && exists {
						if err := o.discardStage(ctx); err != nil {
							return false, empty, reconcile(err)
						}
						res, err := o.rememberConflict(ctx, o.conflict(ctx, o.p.To, observed))
						return false, res, err
					}
				} else if receiptErr != nil {
					return false, empty, reconcile(receiptErr)
				}
			}
			return o.abortPublication(ctx, err)
		}
	}
	current, err := o.freshParent(o.dst, o.p.To, o.p.ToParent)
	if err != nil {
		return o.abortPublication(ctx, err)
	}
	defer current.dir.Close()
	if err := o.authorizePath(ctx, o.t.Item.ToSource, o.p.To, policy.View|policy.Create); err != nil {
		return o.abortPublication(ctx, err)
	}
	if o.p.Direct {
		visible, err := o.freshParent(o.src, o.p.From, o.p.FromParent)
		if err != nil {
			return o.abortPublication(ctx, err)
		}
		defer visible.dir.Close()
		from = visible
	}
	info, err := from.dir.Stat(from.name)
	if err != nil || !stableRevision(expected, info) {
		return o.abortPublication(ctx, errChanged)
	}
	if err := from.dir.RenameNoReplace(from.name, current.dir, current.name); err != nil {
		if errors.Is(err, fs.ErrExist) && o.p.TrashID == "" {
			// A recovering or retried journal will never overwrite the
			// collision. Discard its stage, then ask about the new edition.
			target, exists, statErr := statExists(current)
			if statErr == nil && exists {
				if err := o.discardStage(ctx); err != nil {
					return false, empty, reconcile(err)
				}
				res, err := o.rememberConflict(ctx, o.conflict(ctx, o.p.To, target))
				return false, res, err
			}
		}
		if uncertainRename(err) {
			return false, empty, reconcile(err)
		}
		return o.abortPublication(ctx, pathFailure(err))
	}
	if err := o.at(AfterPublish); err != nil {
		return false, empty, err
	}
	info, err = current.dir.Stat(current.name)
	if err != nil {
		return false, empty, reconcile(errChanged)
	}
	if !stableObject(expected, info) {
		// An external writer may have replaced the destination immediately
		// after rename. Without an identity match, leave both visible names
		// alone. For a staged move the source has not been parked.
		reason := "destination changed after publication; source retained"
		if o.p.Direct {
			reason = "rename result could not be verified; inspect source and destination"
		}
		o.p.Destination = expected
		res, err := o.finish(ctx, "failed", reason)
		return false, res, err
	}
	return o.savePublished(ctx, current, from.dir, info)
}

func (o *operation) preflightPublish(ctx context.Context, input point) error {
	visible, err := o.freshParent(o.src, o.p.From, o.p.FromParent)
	if err != nil {
		return err
	}
	defer visible.dir.Close()
	if err := o.p.Tree.verify(ctx, visible, false, false, false, false); err != nil {
		return pathFailure(err)
	}
	for _, entry := range o.p.Tree.Nodes {
		if err := o.authorize(ctx, path.Join(o.p.From, entry.Path), path.Join(o.p.To, entry.Path)); err != nil {
			return err
		}
	}
	if o.p.Direct {
		return nil
	}
	return pathFailure(o.p.Tree.verify(ctx, input, true, false, false, false))
}

func (o *operation) freshParent(disk *source.Source, name string, expected source.WriteInfo) (point, error) {
	p, err := openPoint(disk, source.FilesArea, name)
	if err != nil {
		return point{}, pathFailure(err)
	}
	c, err := p.dir.Self()
	if err != nil || !stableObject(expected, c) {
		p.dir.Close()
		return point{}, pathFailure(errors.Join(errChanged, err))
	}
	return p, nil
}

func (o *operation) savePublished(ctx context.Context, to point, from *source.WriteDir, info source.WriteInfo) (bool, jobs.Result, error) {
	if err := syncRename(from, to.dir); err != nil {
		return false, jobs.Result{}, reconcile(err)
	}
	o.p.Phase, o.p.Destination = published, info
	if err := o.save(ctx); err != nil {
		return false, jobs.Result{}, reconcile(err)
	}
	return true, jobs.Result{}, nil
}

func (o *operation) replace(ctx context.Context) error {
	if o.p.TrashID != "" {
		return nil
	}
	entry, err := o.s.Trash.Put(ctx, trash.PutRequest{
		Key: o.trashKey("replace"), OwnerID: o.t.Actor.UserID,
		Source: o.t.Item.ToSource, Path: o.p.To, Expected: o.p.Replace, ExpectedParent: &o.p.ToParent,
		Authorize: func(name string, action policy.Action) error {
			return o.authorizePath(ctx, o.t.Item.ToSource, name, action|policy.Modify)
		},
	})
	if err != nil {
		return err
	}
	o.p.TrashID = entry.ID
	return reconcile(o.save(ctx))
}

func (o *operation) abortPublication(ctx context.Context, why error) (bool, jobs.Result, error) {
	ctx = context.WithoutCancel(ctx)
	if o.p.Replace != nil {
		if err := o.rollbackReplacement(ctx); err != nil {
			return false, jobs.Result{}, err
		}
	}
	// If the staged inode is gone, an attempted publication may have briefly
	// become visible and then been removed. Never recreate it on retry.
	if !o.p.Direct {
		stage, err := o.stagePoint()
		if err != nil {
			return false, jobs.Result{}, reconcile(err)
		}
		_, exists, err := statExists(stage)
		stage.dir.Close()
		if err != nil {
			return false, jobs.Result{}, reconcile(err)
		}
		if !exists {
			o.p.Destination = o.expectedPublication().Stage
			res, err := o.finish(ctx, "failed", "destination publication could not be reconciled; source retained")
			return false, res, err
		}
	}
	if err := o.discardStage(ctx); err != nil {
		return false, jobs.Result{}, reconcile(err)
	}
	return false, jobs.Result{}, why
}

func (o *operation) rollbackReplacement(ctx context.Context) error {
	if o.p.TrashID == "" {
		entry, err := o.s.Trash.Reconcile(ctx, o.trashKey("replace"), o.t.Actor.UserID)
		if errors.Is(err, trash.ErrNotFound) {
			return nil
		}
		if err != nil {
			return reconcile(err)
		}
		o.p.TrashID = entry.ID
	}
	_, err := o.s.Trash.Restore(ctx, trash.RestoreRequest{
		Key: o.trashKey("rollback"), OwnerID: o.t.Actor.UserID, TrashID: o.p.TrashID,
		ToPath: o.p.To, ExpectedParent: &o.p.ToParent,
	})
	// A third party can claim the original name. Keep the previous edition
	// accessible in Trash and leave the third party's pathname alone.
	var missing *trash.MissingParent
	if errors.Is(err, trash.ErrConflict) || errors.As(err, &missing) {
		return nil
	}
	return reconcile(err)
}

func (o *operation) trashKey(purpose string) trash.Key {
	return trash.Key{JobID: o.t.JobID, Ordinal: o.t.Ordinal, Purpose: "transfer:" + journalKey(o.t, o.branch) + ":" + purpose}
}

func syncRename(from, to *source.WriteDir) error {
	if from == nil || from == to {
		return to.Sync()
	}
	return errors.Join(from.Sync(), to.Sync())
}

func uncertainRename(err error) bool {
	return errors.Is(err, unix.EIO) || errors.Is(err, unix.EINTR) || errors.Is(err, unix.ETIMEDOUT)
}

func reconcile(err error) error {
	if err == nil {
		return nil
	}
	return errors.Join(jobs.ErrReconcile, err)
}

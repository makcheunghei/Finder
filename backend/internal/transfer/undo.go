package transfer

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"path"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/trash"
)

type undoRef struct {
	ID      string
	Ordinal int64
}

type undoEntry struct {
	Destination source.WriteInfo
	Directory   source.WriteInfo
	Staged      bool
	Tree        manifest
}

func undoReference(t jobs.Task) json.RawMessage {
	raw, _ := json.Marshal(undoRef{t.JobID, t.Ordinal})
	return raw
}

func (s Service) undo(ctx context.Context, t jobs.Task) (jobs.Result, error) {
	var ref undoRef
	if err := json.Unmarshal(t.Undo.Data, &ref); err != nil || ref.ID == "" || ref.Ordinal < 0 {
		return jobs.Result{}, badUndo()
	}
	var owner string
	if err := s.DB.Reader.QueryRowContext(ctx, `SELECT user_id FROM finder_jobs WHERE id=?`, ref.ID).Scan(&owner); err != nil || owner != t.Actor.UserID {
		return jobs.Result{}, badUndo()
	}
	original := t
	original.JobID, original.Ordinal, original.Item = ref.ID, ref.Ordinal, t.Undo.Item
	t.Item, t.Undo, t.Decision = original.Item, nil, nil
	t.Item.ConflictPolicy, t.AutoName = "", false
	changed, err := s.undoBranch(ctx, t, original, ".")
	return jobs.Result{Published: changed}, err
}

func (s Service) undoBranch(ctx context.Context, t, original jobs.Task, branch string) (bool, error) {
	p, err := s.load(ctx, original, branch)
	if err != nil || p.Phase == "" {
		return false, err
	}
	if p.MergeTarget != nil {
		if p.Pruned {
			if err := s.recreateMergeDir(ctx, t, branch, p); err != nil {
				return false, err
			}
		}
		changed := p.Pruned
		for i := len(p.Children) - 1; i >= 0; i-- {
			undone, err := s.undoBranch(ctx, t, original, path.Join(branch, p.Children[i].Name))
			changed = changed || undone
			if err != nil {
				return changed, err
			}
		}
		return changed, nil
	}
	if p.Phase != done || p.Destination.Identity.Inode == 0 {
		return false, nil
	}
	t.Item.FromPath, t.Item.ToPath = p.From, p.To
	o := operation{s: s, t: t, branch: "undo:" + branch}
	if t.Kind == "copy" || p.Outcome != "completed" {
		if err := o.undoCopy(ctx, p); err != nil {
			return false, err
		}
	} else {
		reverse := t
		reverse.Item.FromSource, reverse.Item.ToSource = t.Item.ToSource, t.Item.FromSource
		reverse.Item.FromPath, reverse.Item.ToPath = p.To, p.From
		check := undoEntry{Destination: p.Destination, Directory: p.ToParent, Staged: !p.Direct, Tree: p.Tree}
		res, err := s.run(ctx, reverse, "undo:"+branch, &check)
		if err != nil {
			return res.Published, err
		}
		if res.Conflict != nil || res.State != "completed" {
			return res.Published, badUndo()
		}
	}
	if p.TrashID != "" {
		_, err := s.Trash.Restore(context.WithoutCancel(ctx), trash.RestoreRequest{
			Key: o.trashKey("undo-replace"), OwnerID: t.Actor.UserID,
			TrashID: p.TrashID, ToPath: p.To, ExpectedParent: &p.ToParent,
			Authorize: func(name string, action policy.Action) error {
				return o.authorizePath(ctx, t.Item.ToSource, name, action)
			},
		})
		if errors.Is(err, trash.ErrUncertain) {
			return true, reconcile(err)
		}
		if err != nil {
			return true, failure(http.StatusConflict, "transfer reversed; previous edition remains in Trash")
		}
	}
	return true, nil
}

func (o *operation) undoCopy(ctx context.Context, p plan) error {
	owner := o.t.Actor.UserID
	key := o.trashKey("undo-copy")
	if _, err := o.s.Trash.Reconcile(context.WithoutCancel(ctx), key, owner); err == nil {
		return nil
	} else if !errors.Is(err, trash.ErrNotFound) {
		return reconcile(err)
	}
	if err := o.checkpoint(ctx, 0); err != nil {
		return err
	}
	disk := o.s.Sources[o.t.Item.ToSource]
	if disk == nil {
		return badUndo()
	}
	current, err := o.freshParent(disk, p.To, p.ToParent)
	if err != nil {
		return badUndo()
	}
	defer current.dir.Close()
	info, err := current.dir.Stat(current.name)
	if err != nil || !stableRevision(p.Destination, info) {
		return badUndo()
	}
	if err := p.Tree.verify(ctx, current, !p.Direct, true, !p.Direct, false); err != nil {
		return badUndo()
	}
	_, err = o.s.Trash.Put(context.WithoutCancel(ctx), trash.PutRequest{
		Key: key, OwnerID: owner, Source: o.t.Item.ToSource, Path: p.To, Expected: &p.Destination, ExpectedParent: &p.ToParent,
		Authorize: func(name string, action policy.Action) error {
			return o.authorizePath(ctx, o.t.Item.ToSource, name, action)
		},
	})
	if errors.Is(err, trash.ErrUncertain) {
		return reconcile(err)
	}
	return err
}

func (s Service) recreateMergeDir(ctx context.Context, t jobs.Task, branch string, original plan) error {
	branch = "undo-dir:" + branch
	receipt, err := s.load(ctx, t, branch)
	if err != nil || receipt.Phase == done {
		return err
	}
	disk := s.Sources[t.Item.FromSource]
	if disk == nil {
		return badUndo()
	}
	target, err := openPoint(disk, source.FilesArea, original.From)
	if err != nil {
		return badUndo()
	}
	defer target.dir.Close()
	staged, err := openPoint(disk, source.StageArea, journalKey(t, branch))
	if err != nil {
		return err
	}
	defer staged.dir.Close()
	op := operation{s: s, t: t}
	if err := op.authorizePath(ctx, t.Item.FromSource, original.From, policy.View|policy.Create); err != nil {
		return err
	}
	actual, exists, err := statExists(target)
	if err != nil {
		return err
	}
	if exists {
		if receipt.Phase != ready || !stableObject(receipt.Origin, actual) {
			return badUndo()
		}
	} else {
		if err := op.checkpoint(ctx, 0); err != nil {
			return err
		}
		if receipt.Phase != ready {
			receipt = plan{Phase: preparing}
			if err := s.save(ctx, t, branch, receipt); err != nil {
				return err
			}
			if err := wipeStage(staged); err != nil {
				return err
			}
			if err := staged.dir.Mkdir(staged.name, 0700); err != nil {
				return err
			}
			dir, err := staged.dir.OpenDir(staged.name)
			if err != nil {
				return err
			}
			err = errors.Join(dir.SetUserAttributes(original.MergeAttrs),
				dir.SetMetadata(original.Origin.Mode, original.Origin.Modified), dir.Sync())
			dir.Close()
			if err != nil {
				return err
			}
			receipt.Origin, err = staged.dir.Stat(staged.name)
			if err != nil {
				return err
			}
			receipt.Phase = ready
			if err := staged.dir.Sync(); err != nil {
				return err
			}
			if err := s.save(ctx, t, branch, receipt); err != nil {
				return err
			}
		}
		if err := staged.dir.RenameNoReplace(staged.name, target.dir, target.name); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return badUndo()
			}
			return err
		}
	}
	ctx = context.WithoutCancel(ctx)
	if err := syncRename(staged.dir, target.dir); err != nil {
		return reconcile(err)
	}
	receipt.Phase = done
	return reconcile(s.save(ctx, t, branch, receipt))
}

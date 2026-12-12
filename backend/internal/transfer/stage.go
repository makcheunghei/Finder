package transfer

import (
	"context"
	"errors"
	"io/fs"
	"path"

	"finder.local/backend/internal/jobs"
)

func (o *operation) snapshot(ctx context.Context, src point) error {
	var walk func(point, string) error
	walk = func(loc point, relative string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := o.authorize(ctx, path.Join(o.p.From, relative), path.Join(o.p.To, relative)); err != nil {
			return err
		}
		info, err := loc.dir.Stat(loc.name)
		if err != nil {
			return err
		}
		o.p.Tree.Nodes = append(o.p.Tree.Nodes, node{Path: relative, Source: info})
		if !info.Mode.IsDir() {
			return nil
		}
		dir, err := loc.dir.OpenDir(loc.name)
		if err != nil {
			return err
		}
		defer dir.Close()
		names, err := dir.ReadNames()
		if err != nil {
			return err
		}
		for _, name := range names {
			if err := walk(point{dir, name}, path.Join(relative, name)); err != nil {
				return err
			}
		}
		return nil
	}
	return pathFailure(walk(src, "."))
}

func (o *operation) stage(ctx context.Context, src point) error {
	stage, err := o.stagePoint()
	if err != nil {
		return err
	}
	defer stage.dir.Close()
	o.p.Phase = preparing
	if err := o.save(ctx); err != nil {
		return err
	}
	c := copier{ctx: ctx, task: o.t, from: o.p.From, to: o.p.To, move: o.move(), workers: newTreeWorkers(),
		progress: jobs.Progress{Known: !o.p.Origin.Mode.IsDir(), Total: o.p.Origin.Size}}
	nodes, err := c.copy(src, stage, ".")
	if err == nil {
		err = stage.dir.Sync()
	}
	if err == nil && !stableRevision(o.p.Origin, nodes[0].Source) {
		err = errChanged
	}
	if err != nil {
		// Process termination keeps the preparing receipt for the next worker.
		if ctx.Err() == nil {
			err = errors.Join(err, o.discardStage(ctx))
		}
		return pathFailure(err)
	}
	o.p.Tree = manifest{Nodes: nodes, Bytes: c.progress.Copied}
	o.p.Tree.aggregate()
	return nil
}

func (o *operation) discardStage(ctx context.Context) error {
	if !o.p.Direct {
		stage, err := o.stagePoint()
		if err != nil {
			return err
		}
		defer stage.dir.Close()
		if err := wipeStage(stage); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := stage.dir.Sync(); err != nil {
			return err
		}
	}
	return o.s.forget(ctx, o.t, o.branch)
}

func (o *operation) expectedPublication() node {
	return o.p.Tree.Nodes[0]
}

package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"path"
	"strings"

	"finder.local/backend/internal/archive"
	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"golang.org/x/sys/unix"
)

// A direct extraction owns each new child, never the destination directory.
// This locator is stored only in the private journal, not accepted over HTTP.
type archivePart struct {
	Wrapper, Name     string
	Container, Parent source.Identity
}

// The traversal in archive.Capture is depth-first. Rebase each subtree so
// publication, restart recovery and Undo use the normal single-object proofs.
func (o *archiveJob) parts(parent source.Identity) ([]archiveStage, error) {
	var parts []archiveStage
	for _, m := range o.data.Members[1:] {
		name, sub, nested := strings.Cut(m.Name, "/")
		if !nested {
			if len(parts) >= 10000 {
				return nil, archive.ErrLimit
			}
			parts = append(parts, archiveStage{Inputs: o.data.Inputs, Part: &archivePart{
				Wrapper: o.name, Name: name, Container: o.data.Members[0].Info.Identity, Parent: parent}})
			sub = "."
		}
		if len(parts) == 0 || parts[len(parts)-1].Part.Name != name {
			return nil, archive.ErrInvalid
		}
		p := &parts[len(parts)-1]
		m.Name = sub
		p.Members = append(p.Members, m)
		if m.Info.Mode.IsRegular() {
			p.Bytes += m.Info.Size
		}
	}
	return parts, nil
}

func (o *archiveJob) partItem(part archiveStage) jobs.Item {
	item := o.task.Item
	item.ToPath = path.Join(item.ToPath, part.Part.Name)
	dir := part.Members[0].Info.Mode.IsDir()
	item.Options = jobs.Options{Directory: &dir, ConflictPolicy: "keepBoth"}
	return item
}

func (o *archiveJob) splitExtract(ctx context.Context) (jobs.Result, error) {
	parts, err := o.commitParts(ctx)
	if err != nil || len(parts) == 0 {
		if !errors.Is(err, jobs.ErrPaused) && !errors.Is(err, jobs.ErrReconcile) {
			err = errors.Join(err, o.discard())
		}
		return jobs.Result{}, err
	}
	o.task.Item = o.partItem(parts[0])
	o.data = parts[0]
	return o.runPart(ctx)
}

// Atomically replace the original work item and add siblings. No filesystem
// renames occur before commit, so a restart sees either the whole stage or
// all of its children. Mark each as started for cancellation cleanup.
func (o *archiveJob) commitParts(ctx context.Context) ([]archiveStage, error) {
	item := o.task.Item
	relative := strings.TrimPrefix(item.ToPath, "/")
	if relative == "" {
		relative = "."
	}
	parent, err := o.to.OpenWriteDir(source.FilesArea, relative)
	if err != nil {
		return nil, browseFileError(err)
	}
	defer parent.Close()
	info, err := parent.Self()
	if err != nil || !info.Identity.Known() {
		return nil, errors.Join(archive.ErrChanged, err)
	}
	parts, err := o.parts(info.Identity)
	if err != nil || len(parts) == 0 {
		return nil, err
	}
	id := o.task.JobID
	err = store.Write(ctx, o.app.db.Writer, func(tx *sql.Tx) error {
		if err := mutationCommitState(ctx, tx, o.task); err != nil {
			return err
		}
		var next int64
		if err := tx.QueryRowContext(ctx, "SELECT max(ordinal)+1 FROM finder_job_items WHERE job_id=?", id).Scan(&next); err != nil {
			return err
		}
		if next+int64(len(parts))-1 > 10000 {
			return archive.ErrLimit
		}
		for i, part := range parts {
			target := o.partItem(part)
			ordinal := o.task.Ordinal
			if i == 0 {
				raw, err := json.Marshal(target.Options)
				if err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, "UPDATE finder_job_items SET to_path=?,target=? WHERE job_id=? AND ordinal=?", target.ToPath, string(raw), id, ordinal); err != nil {
					return err
				}
			} else {
				ordinal = next
				next++
				if err := jobs.InsertItem(ctx, tx, id, ordinal, target, nil); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, "UPDATE finder_job_work SET attempts=max(attempts,1),copied=?,total=?,known=1 WHERE job_id=? AND ordinal=?", part.Bytes, part.Bytes, id, ordinal); err != nil {
				return err
			}
			if err := writeArchiveStage(ctx, tx, jobs.Task{JobID: id, Ordinal: ordinal}, part); err != nil {
				return err
			}
		}
		return nil
	})
	return parts, err
}

func (o *archiveJob) runPart(ctx context.Context) (jobs.Result, error) {
	p := o.data.Part
	if len(o.data.Members) == 0 || p.Name != path.Base(o.task.Item.ToPath) || o.task.Item.ExistingDirectory {
		return jobs.Result{}, archive.ErrChanged
	}
	base := o.stage
	dir, err := base.OpenDir(p.Wrapper)
	if errors.Is(err, fs.ErrNotExist) && o.receipt.Published != nil {
		return o.finished()
	}
	if err != nil {
		return jobs.Result{}, err
	}
	defer dir.Close()
	info, err := dir.Self()
	if err != nil || !info.Identity.Same(p.Container) {
		return jobs.Result{}, errors.Join(archive.ErrChanged, err)
	}
	o.stage, o.name = dir, p.Name
	result, err := o.run(ctx)
	if errors.Is(err, jobs.ErrPaused) || errors.Is(err, jobs.ErrReconcile) || ctx.Err() != nil {
		return result, err
	}
	if err != nil && o.receipt.StageName == "" {
		err = errors.Join(err, o.discard())
	}
	// rmdir never removes a sibling waiting to publish.
	if removeErr := base.Remove(p.Wrapper, info); removeErr == nil {
		err = errors.Join(err, base.Sync())
	} else if !errors.Is(removeErr, unix.ENOTEMPTY) && !errors.Is(removeErr, fs.ErrNotExist) {
		err = errors.Join(err, removeErr)
	}
	return result, err
}

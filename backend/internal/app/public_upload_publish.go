package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"path"
	"strings"

	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"golang.org/x/sys/unix"
)

func (t publicUploadTarget) openParent() (*source.WriteDir, error) {
	relative := strings.TrimPrefix(path.Dir(t.canonical), "/")
	if relative == "" {
		relative = "."
	}
	parent, err := t.disk.OpenWriteDir(source.FilesArea, relative)
	if err != nil {
		return nil, browseFileError(err)
	}
	info, err := parent.Self()
	if err != nil || !t.roots.Parent.Same(info.Identity) {
		_ = parent.Close()
		if err != nil {
			return nil, err
		}
		return nil, errPublicUploadConflict
	}
	root, err := statPreviewSharePath(t.disk, t.share.root)
	if err != nil || !t.roots.Root.Same(root.Identity) {
		_ = parent.Close()
		return nil, errPublicUploadConflict
	}
	return parent, nil
}

func (t publicUploadTarget) requireAbsent() error {
	parent, err := t.openParent()
	if err != nil {
		return err
	}
	defer parent.Close()
	_, err = parent.Stat(path.Base(t.canonical))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err == nil:
		return errPublicUploadConflict
	default:
		return browseFileError(err)
	}
}

func publishPublicUpload(target publicUploadTarget, stage *source.WriteDir, stageName string,
	expected source.WriteInfo) (source.WriteInfo, error) {
	var zero source.WriteInfo
	staged, err := stage.Stat(stageName)
	if err != nil || !sameMutationRevision(expected, staged) {
		return zero, errPublicUploadConflict
	}
	parent, err := target.openParent()
	if err != nil {
		return zero, err
	}
	defer parent.Close()
	name := path.Base(target.canonical)
	if err := stage.RenameNoReplace(stageName, parent, name); err != nil {
		if errors.Is(err, fs.ErrExist) || errors.Is(err, unix.ENOTEMPTY) {
			return zero, errPublicUploadConflict
		}
		return zero, err
	}
	moved, err := parent.Stat(name)
	if err != nil || moved.Links != 1 || !mutationMovedObject(expected, moved) {
		return zero, errPublicUploadConflict
	}
	if err := errors.Join(stage.Sync(), parent.Sync()); err != nil {
		return zero, err
	}
	return target.findPublishedUpload(moved, sameMutationRevision)
}

func (t publicUploadTarget) findPublishedUpload(expected source.WriteInfo,
	matches func(source.WriteInfo, source.WriteInfo) bool) (source.WriteInfo, error) {
	var zero source.WriteInfo
	parent, err := t.openParent()
	if err != nil {
		return zero, err
	}
	defer parent.Close()
	info, err := parent.Stat(path.Base(t.canonical))
	if err != nil || !matches(expected, info) {
		return zero, errPublicUploadConflict
	}
	return info, nil
}

func (a *App) finishPublicUpload(ctx context.Context, target publicUploadTarget, state publicUploadState) error {
	return store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		if err := a.recheckPublicUpload(ctx, tx, target); err != nil {
			return err
		}
		stage, err := target.disk.OpenWriteDir(source.StageArea, ".")
		if err != nil {
			return err
		}
		defer stage.Close()
		stageName := publicUploadStageName(state.id)
		_, err = stage.Stat(stageName)
		var visible source.WriteInfo
		switch {
		case err == nil:
			visible, err = publishPublicUpload(target, stage, stageName, state.stage)
		case errors.Is(err, fs.ErrNotExist):
			// The writer transaction can fail after rename. Verify that the
			// file is the staged inode and its bytes match the committed
			// ranges before finalizing the already-recorded publication intent.
			visible, err = recoverPublicUpload(ctx, tx, target, stage, state)
		}
		if err != nil {
			return err
		}
		revision, err := json.Marshal(visible)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
UPDATE finder_public_uploads SET state='complete', final_revision=?
WHERE id=? AND state='publishing'`, string(revision), state.id)
		return err
	})
}

func recoverPublicUpload(ctx context.Context, tx *sql.Tx, target publicUploadTarget,
	stage *source.WriteDir, state publicUploadState) (source.WriteInfo, error) {
	visible, err := target.findPublishedUpload(state.stage, mutationMovedObject)
	if err != nil {
		return visible, err
	}
	parent, err := target.openParent()
	if err != nil {
		return visible, err
	}
	defer parent.Close()
	f, err := parent.Open(path.Base(target.canonical))
	if err != nil {
		return visible, errPublicUploadConflict
	}
	defer f.Close()
	if err := verifyPublicUploadPrefix(ctx, tx, f, visible, state.id, state.received); err != nil {
		return visible, err
	}
	if err := errors.Join(stage.Sync(), parent.Sync()); err != nil {
		return visible, err
	}
	return target.findPublishedUpload(visible, sameMutationRevision)
}

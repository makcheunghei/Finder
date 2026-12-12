package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"strings"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/source"
)

type uploadAncestor struct {
	original, state string
	receipt         mutationReceipt
}

// Walk only declared ancestors. A manifest may target a pre-existing
// directory directly, without declaring it as a directory item.
func (a *App) uploadAncestors(ctx context.Context, task jobs.Task) ([]uploadAncestor, error) {
	var ancestors []uploadAncestor
	for parent := path.Dir(task.Item.ToPath); parent != "/" && parent != "."; parent = path.Dir(parent) {
		var entry uploadAncestor
		var raw sql.NullString
		err := a.db.Reader.QueryRowContext(ctx, `
SELECT state,mutation_receipt FROM finder_job_items
WHERE job_id=? AND to_source=? AND upload_path=? AND ordinal<?
`, task.JobID, task.Item.ToSource, parent, task.Ordinal).Scan(&entry.state, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if raw.Valid {
			if err := json.Unmarshal([]byte(raw.String), &entry.receipt); err != nil {
				return nil, err
			}
		}
		entry.original = parent
		ancestors = append(ancestors, entry)
	}
	return ancestors, nil
}

func (a *App) uploadLockPath(ctx context.Context, task jobs.Task) (string, error) {
	ancestors, err := a.uploadAncestors(ctx, task)
	if err != nil {
		return "", err
	}
	if len(ancestors) == 0 {
		return path.Dir(task.Item.ToPath), nil
	}
	return path.Dir(ancestors[len(ancestors)-1].original), nil
}

func (a *App) uploadDestination(ctx context.Context, task jobs.Task, disk *source.Source) (target string, skipped bool, err error) {
	ancestors, err := a.uploadAncestors(ctx, task)
	if err != nil {
		return "", false, err
	}
	for _, ancestor := range ancestors {
		receipt := ancestor.receipt
		if ancestor.state == "skipped" {
			return "", true, nil
		}
		var expected *source.WriteInfo
		switch ancestor.state {
		case "merged":
			expected = receipt.Merged
		case "completed":
			expected = receipt.Published
		}
		if expected == nil || !expected.Mode.IsDir() || receipt.Path == "" {
			return "", false, mutationFailure(http.StatusConflict, "upload parent was not created")
		}
		parent, err := disk.OpenWriteDir(source.FilesArea, mutationParent(receipt.Path))
		if err != nil {
			return "", false, browseFileError(err)
		}
		info, statErr := parent.Stat(path.Base(receipt.Path))
		_ = parent.Close()
		if statErr != nil || !expected.Identity.Same(info.Identity) || !info.Mode.IsDir() {
			return "", false, mutationFailure(http.StatusConflict, "upload parent changed")
		}
	}
	if len(ancestors) == 0 {
		return task.Item.ToPath, false, nil
	}
	nearest := ancestors[0]
	return nearest.receipt.Path + strings.TrimPrefix(task.Item.ToPath, nearest.original), false, nil
}

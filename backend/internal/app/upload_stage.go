package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/upload"
)

func (a *App) verifyUploadInputPrefix(ctx context.Context, tx *sql.Tx, job workspaceJob,
	items []workspaceItemRow, inputs []workspaceJobInputRow) error {
	if job.Kind != "upload" || job.State == "cancelled" || job.State == "cancelling" {
		return nil
	}
	for _, input := range inputs {
		// Ready inputs can already have moved to their final paths. The
		// worker verifies those bytes before publication.
		if input.Ready || input.Offset == 0 {
			continue
		}
		for len(items) > 0 && items[0].ordinal < input.Ordinal {
			items = items[1:]
		}
		if len(items) == 0 || items[0].ordinal != input.Ordinal {
			return upload.ErrPrefix
		}
		state, err := readUploadState(ctx, tx, job.ID, input.Ordinal)
		if err != nil {
			return err
		}
		if err := verifyResumableUpload(ctx, tx, a.sources[items[0].ToSource], job.ID, input.Ordinal, state); err != nil {
			return err
		}
	}
	return nil
}

func verifyResumableUpload(ctx context.Context, tx *sql.Tx, disk *source.Source, id string, ordinal int64, state uploadState) error {
	if disk == nil || !state.identity.Known() {
		return upload.ErrPrefix
	}
	receipts, err := uploadReceipts(ctx, tx, id, ordinal)
	if err != nil {
		return err
	}
	dir, err := disk.OpenWriteDir(source.StageArea, ".")
	if err != nil {
		return err
	}
	defer dir.Close()
	_, err = verifyUploadFile(ctx, dir, uploadStageName(id, ordinal), state, receipts)
	return err
}

func verifyUploadFile(ctx context.Context, dir *source.WriteDir, name string, state uploadState, receipts []upload.Chunk) (source.WriteInfo, error) {
	file, err := dir.Open(name)
	if err != nil {
		return source.WriteInfo{}, errors.Join(upload.ErrPrefix, err)
	}
	defer file.Close()
	info, err := source.WriteFileInfo(file)
	if err != nil {
		return source.WriteInfo{}, err
	}
	if !state.identity.Same(info.Identity) || info.Links != 1 ||
		!info.Mode.IsRegular() || info.Size < state.offset || state.ready && info.Size != state.size {
		return source.WriteInfo{}, upload.ErrPrefix
	}
	if err := verifyUploadBytes(ctx, file, info, state, receipts); err != nil {
		return source.WriteInfo{}, err
	}
	return info, nil
}

func verifyUploadBytes(ctx context.Context, file *os.File, info source.WriteInfo, state uploadState, receipts []upload.Chunk) error {
	if err := upload.Verify(ctx, file, state.size, state.offset, receipts); err != nil {
		return err
	}
	after, err := source.WriteFileInfo(file)
	if err != nil {
		return err
	}
	if !sameMutationRevision(info, after) {
		return upload.ErrPrefix
	}
	return nil
}

func (a *App) cancelUpload(ctx context.Context, jobID string) error {
	rows, err := a.db.Reader.QueryContext(ctx, `
SELECT it.ordinal,it.to_source,inp.size,inp.offset,inp.staged_identity,it.mutation_receipt,
  j.kind='mkdir' OR coalesce(json_extract(it.target,'$.directory'),0)=1
FROM finder_job_items it JOIN finder_jobs j ON j.id=it.job_id
LEFT JOIN finder_job_inputs inp ON inp.job_id=it.job_id AND inp.ordinal=it.ordinal
WHERE it.job_id=? AND it.to_source<>''
`, jobID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var failed error
	for rows.Next() {
		var ordinal int64
		var sourceName string
		var size, offset sql.NullInt64
		var rawIdentity, rawReceipt sql.NullString
		var directory bool
		if err := rows.Scan(&ordinal, &sourceName, &size, &offset, &rawIdentity, &rawReceipt, &directory); err != nil {
			return err
		}
		var identity source.Identity
		name := uploadStageName(jobID, ordinal)
		if rawIdentity.Valid {
			if err := json.Unmarshal([]byte(rawIdentity.String), &identity); err != nil {
				return err
			}
		}
		if rawReceipt.Valid {
			var receipt mutationReceipt
			if err := json.Unmarshal([]byte(rawReceipt.String), &receipt); err != nil {
				return err
			}
			if receipt.Published != nil || receipt.Replace != nil && !receipt.ReplaceAborted {
				// Replacement has entered its durable recovery phase.
				continue
			}
			if receipt.StageName != "" {
				name, identity = receipt.StageName, receipt.Stage.Identity
			}
		}
		disk := a.sources[sourceName]
		if disk == nil {
			failed = errors.Join(failed, errForbidden)
			continue
		}
		if !identity.Known() && !size.Valid {
			// A crash before the first receipt can leave an empty create or
			// mkdir stage. No uploaded bytes can have this private name.
			name := mutationStageName(jobs.Task{JobID: jobID, Ordinal: ordinal})
			failed = errors.Join(failed, removeAbandonedMutationStage(disk, name, directory))
			continue
		}
		maxUncommitted := int64(-1)
		if size.Valid && offset.Int64 == 0 {
			maxUncommitted = min(size.Int64, int64(upload.ChunkSize))
		}
		failed = errors.Join(failed, removeUnpublishedStage(disk, name, identity, maxUncommitted))
	}
	return errors.Join(failed, rows.Err())
}

func removeUnpublishedStage(disk *source.Source, name string, identity source.Identity, maxUncommitted int64) error {
	if disk == nil {
		return errForbidden
	}
	stage, err := disk.OpenWriteDir(source.StageArea, ".")
	if err != nil {
		return err
	}
	defer stage.Close()
	info, err := stage.Stat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !identity.Same(info.Identity) &&
		(identity.Known() || maxUncommitted < 0 || !info.Mode.IsRegular() || info.Links != 1 || info.Size > maxUncommitted) {
		return fmt.Errorf("unpublished stage identity changed: %w", upload.ErrPrefix)
	}
	if err := stage.Remove(name, info); err != nil {
		return err
	}
	return stage.Sync()
}

func removeAbandonedMutationStage(disk *source.Source, name string, directory bool) error {
	stage, err := disk.OpenWriteDir(source.StageArea, ".")
	if err != nil {
		return err
	}
	defer stage.Close()
	info, err := stage.Stat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if directory && !info.Mode.IsDir() ||
		!directory && (!info.Mode.IsRegular() || info.Links != 1 || info.Size != 0) {
		return upload.ErrPrefix
	}
	// Remove uses rmdir for directories, so nonempty stages are retained.
	if err := stage.Remove(name, info); err != nil {
		return err
	}
	return stage.Sync()
}

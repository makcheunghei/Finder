package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"

	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"finder.local/backend/internal/upload"
)

type publicUploadState struct {
	id, binding, destination, phase string
	total, received                 int64
	roots                           publicUploadRoots
	stage, final                    source.WriteInfo
}

func publicUploadStageName(id string) string { return "public-upload-" + id }

func (a *App) uploadPublicChunk(ctx context.Context, target publicUploadTarget,
	headers publicUploadHeaders, body []byte) (publicUploadReceipt, error) {
	receipt := publicUploadReceipt{Total: headers.total}
	unlock, err := a.lockJobPaths(ctx, target.lockPath())
	if err != nil {
		return receipt, err
	}
	defer unlock()
	block := upload.Chunk{Offset: headers.offset, Size: int64(len(body)), SHA256: digest(body)}
	state, err := a.reservePublicUpload(ctx, target, headers)
	if err != nil {
		return receipt, err
	}
	err = store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		if err := a.recheckPublicUpload(ctx, tx, target); err != nil {
			return err
		}
		if state.phase == "receiving" {
			if err := target.requireAbsent(); err != nil {
				return err
			}
		}
		if state.phase != "receiving" || block.Offset < state.received {
			return replayPublicChunk(ctx, tx, target, state, block)
		}
		if block.Offset != state.received {
			return errPublicUploadConflict
		}
		after, err := appendPublicChunk(ctx, tx, target, state, block, body)
		if err != nil {
			return err
		}
		state.stage = after
		state.received += block.Size
		if state.received == state.total {
			state.phase = "publishing"
		}
		revision, err := json.Marshal(after)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
UPDATE finder_public_uploads SET received=?, state=?, stage_revision=?,
  receipts=json_insert(receipts,?,json_array(?,?))
WHERE id=?
`, state.received, state.phase, string(revision), publicReceiptPath(block.Offset), block.Size, block.SHA256, state.id)
		return err
	})
	if err != nil {
		return receipt, err
	}
	if state.phase == "publishing" {
		if err := a.finishPublicUpload(ctx, target, state); err != nil {
			return receipt, err
		}
		state.phase = "complete"
	}
	receipt.Offset = block.Offset + block.Size
	receipt.Complete = receipt.Offset == state.total && state.phase == "complete"
	return receipt, nil
}

func (a *App) reservePublicUpload(ctx context.Context, target publicUploadTarget,
	headers publicUploadHeaders) (publicUploadState, error) {
	var state publicUploadState
	sessionKey := digest([]byte(headers.session))
	err := store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		if err := a.recheckPublicUpload(ctx, tx, target); err != nil {
			return err
		}
		var roots, stage string
		var final sql.NullString
		err := tx.QueryRowContext(ctx, `
SELECT id,binding,destination,total,received,state,roots,stage_revision,final_revision
FROM finder_public_uploads WHERE share_hash=? AND session_digest=?
`, target.share.hash, sessionKey).Scan(&state.id, &state.binding, &state.destination,
			&state.total, &state.received, &state.phase, &roots, &stage, &final)
		if err == nil {
			if err := errors.Join(json.Unmarshal([]byte(roots), &state.roots),
				json.Unmarshal([]byte(stage), &state.stage)); err != nil {
				return err
			}
			if final.Valid {
				if err := json.Unmarshal([]byte(final.String), &state.final); err != nil {
					return err
				}
			}
			if state.binding != target.binding() || state.destination != target.canonical ||
				state.total != headers.total || !state.roots.same(target.roots) {
				return errPublicUploadConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if headers.offset != 0 {
			return errPublicUploadConflict
		}
		if err := target.requireAbsent(); err != nil {
			return err
		}
		id, err := newShareKey()
		if err != nil {
			return err
		}
		state = publicUploadState{id: id, binding: target.binding(), destination: target.canonical,
			phase: "receiving", total: headers.total, roots: target.roots}
		rawRoots, err := json.Marshal(state.roots)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
INSERT INTO finder_public_uploads(id,share_hash,session_digest,binding,destination,roots,total) VALUES (?,?,?,?,?,?,?)
`, id, target.share.hash, sessionKey, state.binding, state.destination, string(rawRoots), state.total)
		return err
	})
	return state, err
}

func publicReceiptPath(offset int64) string {
	return `$."` + strconv.FormatInt(offset, 10) + `"`
}

func replayPublicChunk(ctx context.Context, tx *sql.Tx, target publicUploadTarget,
	state publicUploadState, block upload.Chunk) error {
	var size sql.NullInt64
	var hash sql.NullString
	path := publicReceiptPath(block.Offset)
	err := tx.QueryRowContext(ctx, `
SELECT json_extract(receipts,?||'[0]'),json_extract(receipts,?||'[1]')
FROM finder_public_uploads WHERE id=?
`, path, path, state.id).Scan(&size, &hash)
	if errors.Is(err, sql.ErrNoRows) || err == nil &&
		(!size.Valid || !hash.Valid || size.Int64 != block.Size || hash.String != block.SHA256) {
		return errPublicUploadConflict
	}
	if err != nil {
		return err
	}
	if state.phase == "complete" {
		_, err := target.findPublishedUpload(state.final, sameMutationRevision)
		return err
	}
	if state.phase == "receiving" {
		stage, err := target.disk.OpenWriteDir(source.StageArea, ".")
		if err != nil {
			return err
		}
		defer stage.Close()
		f, err := stage.Open(publicUploadStageName(state.id))
		if err != nil {
			return upload.ErrPrefix
		}
		defer f.Close()
		_, err = validatePublicStage(ctx, tx, f, state)
		return err
	}
	return nil
}

func appendPublicChunk(ctx context.Context, tx *sql.Tx, target publicUploadTarget, state publicUploadState,
	block upload.Chunk, body []byte) (source.WriteInfo, error) {
	var zero source.WriteInfo
	stage, err := target.disk.OpenWriteDir(source.StageArea, ".")
	if err != nil {
		return zero, err
	}
	defer stage.Close()
	name := publicUploadStageName(state.id)
	f, err := stage.OpenStaged(name)
	creating := errors.Is(err, fs.ErrNotExist) && !state.stage.Identity.Known() && state.received == 0
	if creating {
		f, err = stage.Create(name, 0600)
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = upload.ErrPrefix
		}
		return zero, err
	}
	defer f.Close()
	info, err := validatePublicStage(ctx, tx, f, state)
	if err != nil {
		return zero, err
	}
	if info.Size > state.received {
		if err := f.Truncate(state.received); err != nil {
			return zero, err
		}
	}
	if n, err := f.WriteAt(body, block.Offset); err != nil || n != len(body) {
		return zero, errors.Join(io.ErrShortWrite, err)
	}
	if err := f.Sync(); err != nil {
		return zero, err
	}
	if !state.stage.Identity.Known() {
		if err := stage.Sync(); err != nil {
			return zero, err
		}
	}
	after, err := source.WriteFileInfo(f)
	if err == nil && (!after.Identity.Same(info.Identity) || after.Size != block.Offset+block.Size || after.Links != 1) {
		return zero, upload.ErrPrefix
	}
	return after, err
}

func validatePublicStage(ctx context.Context, tx *sql.Tx, f *os.File, state publicUploadState) (source.WriteInfo, error) {
	info, err := source.WriteFileInfo(f)
	if err != nil {
		return info, err
	}
	if !info.Identity.Known() || !info.Mode.IsRegular() || info.Links != 1 || info.Size < state.received ||
		state.stage.Identity.Known() && !state.stage.Identity.Same(info.Identity) ||
		!state.stage.Identity.Known() && (state.received != 0 || info.Size > upload.ChunkSize) {
		return info, upload.ErrPrefix
	}
	if state.received > 0 && !sameMutationRevision(state.stage, info) {
		err = verifyPublicUploadPrefix(ctx, tx, f, info, state.id, state.received)
	}
	return info, err
}

// Public receipts describe actual contiguous ranges, which need not be aligned
// to the authenticated job client's fixed block grid.
func verifyPublicUploadPrefix(ctx context.Context, tx *sql.Tx, f *os.File, before source.WriteInfo,
	id string, received int64) error {
	rows, err := tx.QueryContext(ctx, `
SELECT cast(part.key AS INTEGER),json_extract(part.value,'$[0]'),json_extract(part.value,'$[1]')
FROM finder_public_uploads AS pending, json_each(pending.receipts) AS part
WHERE pending.id=? ORDER BY 1
`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	var next int64
	for rows.Next() {
		var block upload.Chunk
		if err := rows.Scan(&block.Offset, &block.Size, &block.SHA256); err != nil {
			return err
		}
		if block.Offset != next || block.Size < 0 || block.Size > received-next {
			return upload.ErrPrefix
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		hash := sha256.New()
		count, err := io.Copy(hash, io.NewSectionReader(f, block.Offset, block.Size))
		if err != nil || count != block.Size || fmt.Sprintf("%x", hash.Sum(nil)) != block.SHA256 {
			return upload.ErrPrefix
		}
		next += block.Size
	}
	if err := rows.Err(); err != nil {
		return err
	}
	after, err := source.WriteFileInfo(f)
	if err == nil && (next != received || !sameMutationRevision(before, after)) {
		err = upload.ErrPrefix
	}
	return err
}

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
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"

	"finder.local/backend/internal/httpdeadline"
	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"finder.local/backend/internal/upload"
	"golang.org/x/sys/unix"
)

func (a *App) mountUpload(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/finder/jobs/{id}/input/{ordinal}", a.putUploadChunk)
}

// prepareUpload is part of the job creation transaction. Directories are
// manifest items but have no byte input. Empty files still accept a zero-byte PUT.
func (a *App) prepareUpload(ctx context.Context, tx *sql.Tx, jobID string, items []jobs.Item) error {
	type destination struct{ source, path string }
	ordinals := make(map[destination]int, len(items))
	for ordinal, item := range items {
		key := destination{item.ToSource, item.ToPath}
		if _, exists := ordinals[key]; exists {
			return mutationFailure(http.StatusBadRequest, "duplicate upload destination")
		}
		ordinals[key] = ordinal
	}
	for ordinal, item := range items {
		for parent := path.Dir(item.ToPath); parent != "/" && parent != "."; parent = path.Dir(parent) {
			if index, exists := ordinals[destination{item.ToSource, parent}]; exists &&
				(index >= ordinal || !uploadDirectory(items[index])) {
				return mutationFailure(http.StatusBadRequest, "invalid upload directory order")
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE finder_job_items SET upload_path=? WHERE job_id=? AND ordinal=?",
			item.ToPath, jobID, ordinal); err != nil {
			return err
		}
		if uploadDirectory(item) {
			if item.Size != nil && *item.Size != 0 {
				return &jobs.Failure{Code: http.StatusBadRequest, Reason: "upload directory has a byte size"}
			}
			continue
		}
		if item.Size == nil || *item.Size < 0 {
			return &jobs.Failure{Code: http.StatusBadRequest, Reason: "upload file requires a nonnegative size"}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO finder_job_inputs (job_id,ordinal,size) VALUES (?,?,?)",
			jobID, ordinal, *item.Size); err != nil {
			return err
		}
	}
	return nil
}

func uploadDirectory(item jobs.Item) bool { return item.Directory != nil && *item.Directory }

type uploadState struct {
	size, offset int64
	ready        bool
	identity     source.Identity
	revision     source.WriteInfo
}

func readUploadState(ctx context.Context, tx *sql.Tx, jobID string, ordinal int64) (uploadState, error) {
	var state uploadState
	var raw, revision sql.NullString
	err := tx.QueryRowContext(ctx, `
SELECT size,offset,ready,staged_identity,staged_revision FROM finder_job_inputs WHERE job_id=? AND ordinal=?
`, jobID, ordinal).Scan(&state.size, &state.offset, &state.ready, &raw, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return state, errNotFound
	}
	if err != nil {
		return state, err
	}
	if raw.Valid {
		err = json.Unmarshal([]byte(raw.String), &state.identity)
		if err == nil && !state.identity.Known() {
			err = upload.ErrPrefix
		}
	}
	if err == nil && revision.Valid {
		err = json.Unmarshal([]byte(revision.String), &state.revision)
		if err == nil && !state.identity.Same(state.revision.Identity) {
			err = upload.ErrPrefix
		}
	}
	return state, err
}

func uploadNumber(value string) (int64, error) {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 0 || strconv.FormatInt(n, 10) != value {
		return 0, upload.ErrRange
	}
	return n, nil
}

func uploadTimeout(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor == 1 {
		w.Header().Set("Connection", "close")
	}
	fail(w, http.StatusRequestTimeout, "upload body timed out")
}

func (a *App) putUploadChunk(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	if match, err := workspaceWriteUsername(r, s.User.Username); err != nil || !match {
		a.failure(w, errForbidden)
		return
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(values["offset"]) != 1 {
		fail(w, http.StatusBadRequest, "one upload offset is required")
		return
	}
	offset, offsetErr := uploadNumber(values.Get("offset"))
	ordinal, ordinalErr := uploadNumber(r.PathValue("ordinal"))
	if offsetErr != nil || ordinalErr != nil {
		fail(w, http.StatusBadRequest, "invalid upload offset or ordinal")
		return
	}
	if r.ContentLength > upload.ChunkSize {
		fail(w, http.StatusRequestEntityTooLarge, "upload chunk exceeds 4 MiB")
		return
	}
	id, err := jobs.CanonicalID(r.PathValue("id"))
	if err != nil {
		a.failure(w, errNotFound)
		return
	}
	reader, finish := httpdeadline.Upload(w, http.MaxBytesReader(w, r.Body, upload.ChunkSize))
	body, err := io.ReadAll(reader)
	finish()
	if err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			uploadTimeout(w, r)
			return
		}
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			fail(w, http.StatusRequestEntityTooLarge, "upload chunk exceeds 4 MiB")
			return
		}
		if r.Context().Err() == nil {
			fail(w, http.StatusBadRequest, "incomplete upload body")
		}
		return
	}
	receipt, queued, err := a.acceptUploadChunk(r.Context(), s, id, ordinal, offset, body)
	if err != nil {
		switch {
		case errors.Is(err, upload.ErrRange), errors.Is(err, upload.ErrPrefix), errors.Is(err, errJobState):
			fail(w, http.StatusConflict, err.Error())
		case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT):
			fail(w, http.StatusInsufficientStorage, "insufficient upload storage")
		default:
			a.failure(w, err)
		}
		return
	}
	if queued {
		a.wakeJobs()
	}
	writeJSON(w, http.StatusOK, receipt)
}

// workspaceWriteUsername mirrors the cutover protection used by the clients
// on writes, while allowing callers that omit the optional header.
func workspaceWriteUsername(r *http.Request, current string) (bool, error) {
	values := r.Header.Values("X-Finder-Username")
	if len(values) == 0 {
		return true, nil
	}
	if len(values) != 1 {
		return false, nil
	}
	name, err := url.PathUnescape(values[0])
	return name == current, err
}

func (a *App) acceptUploadChunk(ctx context.Context, s session, id string, ordinal, offset int64, body []byte) (workspaceJobInputRow, bool, error) {
	var receipt workspaceJobInputRow
	var queued bool
	defer a.lockInputJob(id)()
	err := store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		target, err := a.lockJobInput(ctx, tx, s, id, ordinal)
		if err != nil {
			return err
		}
		state, err := readUploadState(ctx, tx, id, ordinal)
		if err != nil {
			return err
		}
		acl, err := a.policy.Snapshot(ctx, s.User.Principal)
		if err != nil {
			return err
		}
		clientPath, err := acl.ClientPath(target.ToSource, target.ToPath)
		if err != nil {
			return errForbidden
		}
		block, err := upload.Describe(state.size, offset, body)
		if err != nil {
			return err
		}
		receipt = workspaceJobInputRow{Ordinal: ordinal, Name: clientPath, Size: state.size,
			Offset: offset + block.Size, Ready: offset+block.Size == state.size}
		var jobState string
		if err := tx.QueryRowContext(ctx, "SELECT state FROM finder_jobs WHERE id=?", id).Scan(&jobState); err != nil {
			return err
		}
		if jobState == "cancelling" || jobState == "cancelled" {
			return errJobState
		}
		if offset < state.offset || state.ready {
			if err := replayUploadChunk(ctx, tx, id, ordinal, state, block); err != nil {
				return err
			}
			if !state.ready {
				return verifyResumableUpload(ctx, tx, a.sources[target.ToSource], id, ordinal, state)
			}
			return nil
		}
		if offset != state.offset || jobState != "waiting" {
			return errJobState
		}
		revision, err := appendUploadChunk(ctx, tx, a.sources[target.ToSource], id, ordinal, state, block, body)
		if err != nil {
			return err
		}
		if block.Size != 0 {
			if _, err := tx.ExecContext(ctx, `
INSERT INTO finder_job_input_chunks (job_id,ordinal,offset,size,sha256) VALUES (?,?,?,?,?)
`, id, ordinal, block.Offset, block.Size, block.SHA256); err != nil {
				return err
			}
		}
		raw, err := json.Marshal(revision.Identity)
		if err != nil {
			return err
		}
		rawRevision, err := json.Marshal(revision)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE finder_job_inputs SET offset=?,ready=?,staged_identity=?,staged_revision=? WHERE job_id=? AND ordinal=?
`, receipt.Offset, receipt.Ready, string(raw), string(rawRevision), id, ordinal); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `
UPDATE finder_jobs SET
  updated=?,
  details=json_set(details,'$.received', (SELECT coalesce(sum(offset),0) FROM finder_job_inputs WHERE job_id=?)),
  state=CASE WHEN EXISTS(SELECT 1 FROM finder_job_inputs WHERE job_id=? AND ready=0)
    THEN 'waiting' ELSE 'queued' END,
  actions=CASE WHEN EXISTS(SELECT 1 FROM finder_job_inputs WHERE job_id=? AND ready=0)
    THEN actions ELSE '["cancel","pause"]' END
WHERE id=? AND state='waiting'
`, a.clock().Unix(), id, id, id, id)
		if err != nil {
			return err
		}
		rows, err := result.RowsAffected()
		if err != nil || rows != 1 {
			return errors.Join(errJobState, err)
		}
		if receipt.Ready {
			var waiting bool
			if err := tx.QueryRowContext(ctx, "SELECT state='waiting' FROM finder_jobs WHERE id=?", id).Scan(&waiting); err != nil {
				return err
			}
			queued = !waiting
		}
		return nil
	})
	return receipt, queued, err
}

func replayUploadChunk(ctx context.Context, tx *sql.Tx, id string, ordinal int64, state uploadState, block upload.Chunk) error {
	if state.size == 0 && state.ready {
		return nil
	}
	var size int64
	var digest string
	err := tx.QueryRowContext(ctx, `
SELECT size,sha256 FROM finder_job_input_chunks WHERE job_id=? AND ordinal=? AND offset=?
`, id, ordinal, block.Offset).Scan(&size, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return errJobState
	}
	if err != nil {
		return err
	}
	if size != block.Size || digest != block.SHA256 {
		return upload.ErrPrefix
	}
	return nil
}

func uploadStageName(id string, ordinal int64) string {
	return fmt.Sprintf("upload-%x", sha256.Sum256(fmt.Appendf(nil, "%s:%d", id, ordinal)))
}

func appendUploadChunk(ctx context.Context, tx *sql.Tx, disk *source.Source, id string, ordinal int64,
	state uploadState, block upload.Chunk, body []byte) (source.WriteInfo, error) {
	var zero source.WriteInfo
	if disk == nil {
		return zero, errForbidden
	}
	dir, err := disk.OpenWriteDir(source.StageArea, ".")
	if err != nil {
		return zero, err
	}
	defer dir.Close()
	name := uploadStageName(id, ordinal)
	file, err := dir.OpenStaged(name)
	if errors.Is(err, fs.ErrNotExist) && state.offset == 0 && !state.identity.Known() {
		file, err = dir.Create(name, 0600)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return zero, upload.ErrPrefix
	}
	if err != nil {
		return zero, err
	}
	defer file.Close()
	info, err := source.WriteFileInfo(file)
	if err != nil {
		return zero, err
	}
	if !info.Identity.Known() || info.Links != 1 || !info.Mode.IsRegular() ||
		state.identity.Known() && !state.identity.Same(info.Identity) ||
		!state.identity.Known() && (state.offset != 0 || info.Size > upload.ChunkSize) ||
		info.Size < state.offset {
		return zero, upload.ErrPrefix
	}
	if state.offset != 0 && !sameMutationRevision(state.revision, info) {
		// An interrupted SQLite commit can leave a tail. A changed revision
		// at the expected length can also mean the prefix was overwritten.
		receipts, err := uploadReceipts(ctx, tx, id, ordinal)
		if err != nil {
			return zero, err
		}
		if err := verifyUploadBytes(ctx, file, info, state, receipts); err != nil {
			return zero, err
		}
	}
	if info.Size > state.offset {
		if err := file.Truncate(state.offset); err != nil {
			return zero, err
		}
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if len(body) != 0 {
		if n, err := file.WriteAt(body, block.Offset); err != nil || n != len(body) {
			return zero, errors.Join(io.ErrShortWrite, err)
		}
	}
	if err := file.Sync(); err != nil {
		return zero, err
	}
	if !state.identity.Known() {
		if err := dir.Sync(); err != nil {
			return zero, err
		}
	}
	after, err := source.WriteFileInfo(file)
	if err != nil {
		return zero, err
	}
	if !info.Identity.Same(after.Identity) || after.Links != 1 || after.Size != block.Offset+block.Size {
		return zero, upload.ErrPrefix
	}
	return after, nil
}

func uploadReceipts(ctx context.Context, tx *sql.Tx, id string, ordinal int64) ([]upload.Chunk, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT offset,size,sha256 FROM finder_job_input_chunks WHERE job_id=? AND ordinal=? ORDER BY offset
`, id, ordinal)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var receipts []upload.Chunk
	for rows.Next() {
		var block upload.Chunk
		if err := rows.Scan(&block.Offset, &block.Size, &block.SHA256); err != nil {
			return nil, err
		}
		receipts = append(receipts, block)
	}
	return receipts, rows.Err()
}

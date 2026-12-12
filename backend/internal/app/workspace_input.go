package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"finder.local/backend/internal/upload"
)

type workspaceJobInputRow struct {
	Ordinal int64    `json:"ordinal"`
	Name    string   `json:"name"`
	Size    int64    `json:"size"`
	Offset  int64    `json:"offset"`
	Ready   bool     `json:"ready"`
	Chunks  []string `json:"chunks,omitempty"`
}

type uploadPrefixConflict struct{}

func (uploadPrefixConflict) Error() string { return upload.ErrPrefix.Error() }
func (uploadPrefixConflict) Unwrap() error { return errConflict }

func (a *App) workspaceJobInput(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	verify := r.URL.Query().Get("verify")
	if verify != "" && verify != "true" && verify != "false" {
		fail(w, http.StatusBadRequest, "invalid verify option")
		return
	}
	check := verify == "true"
	if check && a.gray() {
		fail(w, http.StatusForbidden, "stage verification unavailable in read-only trial")
		return
	}
	if check {
		// Keep the stage stable while comparing it with the SQLite snapshot.
		defer a.lockInputJob(r.PathValue("id"))()
	}
	ctx := r.Context()
	a.readWorkspaceJob(w, r, s.User.Principal, func(tx *sql.Tx, job workspaceJob, items []workspaceItemRow) (any, error) {
		inputs, err := loadWorkspaceJobInput(ctx, tx, job.ID, items, check)
		if err != nil || !check {
			return inputs, err
		}
		if err := a.verifyUploadInputPrefix(ctx, tx, job, items, inputs); err != nil {
			if errors.Is(err, upload.ErrPrefix) {
				return nil, uploadPrefixConflict{}
			}
			return nil, err
		}
		return inputs, nil
	})
}

func loadWorkspaceJobInput(ctx context.Context, tx *sql.Tx, id string, items []workspaceItemRow, verify bool) ([]workspaceJobInputRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT ordinal,size,offset,ready FROM finder_job_inputs WHERE job_id = ? ORDER BY ordinal`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	inputs := make([]workspaceJobInputRow, 0)
	for rows.Next() {
		var input workspaceJobInputRow
		if err := rows.Scan(&input.Ordinal, &input.Size, &input.Offset, &input.Ready); err != nil {
			return nil, err
		}
		for len(items) > 0 && items[0].ordinal < input.Ordinal {
			items = items[1:]
		}
		if len(items) == 0 || items[0].ordinal != input.Ordinal || items[0].ToPath == "" {
			return nil, fmt.Errorf("job %s input has no destination", id)
		}
		input.Name = items[0].ToPath
		inputs = append(inputs, input)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if verify {
		if err := verifyWorkspaceInput(ctx, tx, id, inputs); err != nil {
			return nil, err
		}
	}
	return inputs, nil
}

// Emit only a contiguous prefix of recorded hashes with the exact block
// boundaries used by the Apple and Web reattach callers.
func verifyWorkspaceInput(ctx context.Context, tx *sql.Tx, id string, inputs []workspaceJobInputRow) error {
	rows, err := tx.QueryContext(ctx, `SELECT ordinal, offset, size, sha256 FROM finder_job_input_chunks
		WHERE job_id = ? ORDER BY ordinal, offset`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	n, received := 0, int64(0)
	invalid := fmt.Errorf("job %s has inconsistent input receipts", id)
	for rows.Next() {
		var ordinal, offset, size int64
		var digest string
		if err := rows.Scan(&ordinal, &offset, &size, &digest); err != nil {
			return err
		}
		for n < len(inputs) && inputs[n].Ordinal < ordinal && inputs[n].Offset == received {
			n++
			received = 0
		}
		if n == len(inputs) || ordinal != inputs[n].Ordinal || offset != received ||
			size > inputs[n].Offset-received || size != upload.ChunkSize && size != inputs[n].Size-received {
			return invalid
		}
		inputs[n].Chunks = append(inputs[n].Chunks, digest)
		received += size
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for ; n < len(inputs); n++ {
		if inputs[n].Offset != received {
			return invalid
		}
		received = 0
	}
	return nil
}

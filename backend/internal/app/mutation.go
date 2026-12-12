package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
)

type mutationReceipt struct {
	Path           string               `json:"path,omitempty"`
	StageName      string               `json:"stageName,omitempty"`
	Stage          source.WriteInfo     `json:"stage"`
	Parent         source.Identity      `json:"parent"`
	Replace        *source.WriteInfo    `json:"replace,omitempty"`
	Rollback       bool                 `json:"rollback,omitempty"`
	ReplaceAborted bool                 `json:"replaceAborted,omitempty"`
	TrashID        string               `json:"trashId,omitempty"`
	Published      *source.WriteInfo    `json:"published,omitempty"`
	Skipped        bool                 `json:"skipped,omitempty"`
	Merged         *source.WriteInfo    `json:"merged,omitempty"`
	UndoExpected   *source.WriteInfo    `json:"undoExpected,omitempty"`
	UndoDone       bool                 `json:"undoDone,omitempty"`
	Mark           *mutationMarkReceipt `json:"mark,omitempty"`
}

type mutationReceiptReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func loadMutationReceipt(ctx context.Context, reader mutationReceiptReader, task jobs.Task) (mutationReceipt, error) {
	var receipt mutationReceipt
	var raw sql.NullString
	err := reader.QueryRowContext(ctx, "SELECT mutation_receipt FROM finder_job_items WHERE job_id=? AND ordinal=?",
		task.JobID, task.Ordinal).Scan(&raw)
	if err == nil && raw.Valid {
		err = json.Unmarshal([]byte(raw.String), &receipt)
	}
	return receipt, err
}

func writeMutationReceipt(ctx context.Context, tx *sql.Tx, task jobs.Task, receipt mutationReceipt) error {
	raw, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "UPDATE finder_job_items SET mutation_receipt=? WHERE job_id=? AND ordinal=?",
		string(raw), task.JobID, task.Ordinal)
	if err != nil {
		return err
	}
	count, err := res.RowsAffected()
	if err != nil || count != 1 {
		return errors.Join(errConflict, err)
	}
	return nil
}

func (a *App) saveMutationReceipt(ctx context.Context, task jobs.Task, receipt mutationReceipt) error {
	return store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		return writeMutationReceipt(ctx, tx, task, receipt)
	})
}

func (a *App) executeMutation(ctx context.Context, task jobs.Task) (jobs.Result, error) {
	if task.Undo != nil {
		return a.undoMutation(ctx, task)
	}
	switch task.Kind {
	case "tag", "pin", "unpin", "shortcut":
		return a.executeLibraryMutation(ctx, task)
	case "create", "mkdir", "upload":
		return a.publishMutation(ctx, task)
	default:
		return jobs.Result{}, &jobs.Failure{Code: http.StatusBadRequest, Reason: "unsupported mutation"}
	}
}

func mutationAuthorize(ctx context.Context, task jobs.Task, src, canonical string, action policy.Action) error {
	if task.Authorize == nil {
		return errForbidden
	}
	if valid, err := policy.CanonicalPath(canonical); err != nil || valid != canonical || src == "" {
		return &jobs.Failure{Code: http.StatusBadRequest, Reason: "mutation requires a canonical path"}
	}
	return task.Authorize(ctx, src, canonical, action)
}

func mutationCheckpoint(ctx context.Context, task jobs.Task) error {
	if task.Checkpoint != nil {
		return task.Checkpoint(ctx, jobs.Progress{})
	}
	return ctx.Err()
}

// Read the job state under the SQLite writer reservation so a control
// request and the executor agree on which operation crossed the boundary.
func mutationCommitState(ctx context.Context, reader mutationReceiptReader, task jobs.Task) error {
	var state string
	if err := reader.QueryRowContext(ctx, "SELECT state FROM finder_jobs WHERE id=?", task.JobID).Scan(&state); err != nil {
		return err
	}
	switch state {
	case "running":
		return nil
	case "paused", "pausing":
		return jobs.ErrPaused
	case "cancelled", "cancelling":
		return jobs.ErrCanceled
	default:
		return errJobState
	}
}

func mutationStop(err error) bool {
	return errors.Is(err, jobs.ErrPaused) || errors.Is(err, jobs.ErrCanceled)
}

func mutationStageName(task jobs.Task) string {
	return fmt.Sprintf("mutation-%x", sha256.Sum256(fmt.Appendf(nil, "%s:%d", task.JobID, task.Ordinal)))
}

func sameMutationRevision(a, b source.WriteInfo) bool {
	return a.Identity.Same(b.Identity) && a.Mode == b.Mode && a.Size == b.Size &&
		a.Modified.Equal(b.Modified) && a.Changed.Equal(b.Changed) && a.Links == b.Links
}

// The conflict token binds replacement to one stable incarnation and revision.
// Changed time catches in-place writes even when size and mtime are restored.
func mutationFingerprint(meta source.WriteInfo) string {
	return fmt.Sprintf("%d:%s:%d:%d:%d:%d", meta.Identity.Inode, workspaceGeneration(meta.Identity),
		meta.Changed.UnixNano(), meta.Modified.UnixNano(), meta.Mode, meta.Size)
}

func mutationParent(canonical string) string {
	parent := strings.TrimPrefix(path.Dir(canonical), "/")
	if parent == "" {
		return "."
	}
	return parent
}

func mutationFailure(code int, reason string) error {
	return &jobs.Failure{Code: code, Reason: reason}
}

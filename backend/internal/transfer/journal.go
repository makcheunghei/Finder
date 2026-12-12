// Package transfer executes journaled, no-replace filesystem transfers.
package transfer

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
)

type phase string

const (
	preparing phase = "preparing"
	waiting   phase = "waiting"
	ready     phase = "ready"
	published phase = "published"
	verified  phase = "verified"
	restoring phase = "restoring"
	done      phase = "done"
	merging   phase = "merging"
)

type plan struct {
	Phase       phase
	From, To    string
	FromParent  source.WriteInfo
	ToParent    source.WriteInfo
	Origin      source.WriteInfo
	Destination source.WriteInfo
	Direct      bool
	Tree        manifest
	Replace     *source.WriteInfo
	TrashID     string
	Visible     string
	Recovery    source.WriteInfo
	Reason      string
	// Directory merges record their work list before publishing any child.
	Children       []mergeChild
	MergeTarget    *source.WriteInfo
	MergeAttrs     []source.UserAttribute
	Pruning        bool
	Pruned         bool
	MergePublished bool
	Outcome        string
}

func journalKey(t jobs.Task, branch string) string {
	h := sha256.New()
	for _, field := range []string{t.JobID, strconv.FormatInt(t.Ordinal, 10), branch} {
		writeDigestField(h, []byte(field))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s Service) load(ctx context.Context, t jobs.Task, branch string) (plan, error) {
	var raw []byte
	err := s.DB.Reader.QueryRowContext(ctx, `SELECT plan FROM finder_transfer_journal WHERE job_id=? AND ordinal=? AND branch=?`,
		t.JobID, t.Ordinal, branch).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return plan{}, nil
	}
	var p plan
	if err == nil {
		err = json.Unmarshal(raw, &p)
	}
	return p, err
}

func (s Service) save(ctx context.Context, t jobs.Task, branch string, p plan) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	report, err := json.Marshal(p.report(branch))
	if err != nil {
		return err
	}
	return store.Write(ctx, s.DB.Writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO finder_transfer_journal(job_id,ordinal,branch,plan,report)
			VALUES(?,?,?,?,?) ON CONFLICT(job_id,ordinal,branch) DO UPDATE SET plan=excluded.plan,report=excluded.report`,
			t.JobID, t.Ordinal, branch, raw, string(report))
		return err
	})
}

func (s Service) forget(ctx context.Context, t jobs.Task, branch string) error {
	return store.Write(ctx, s.DB.Writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM finder_transfer_journal WHERE job_id=? AND ordinal=? AND branch=?`,
			t.JobID, t.Ordinal, branch)
		return err
	})
}

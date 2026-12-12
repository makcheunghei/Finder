package jobs

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func CanonicalID(id string) (string, error) {
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' {
		return "", errors.New("invalid job ID")
	}
	raw, err := hex.DecodeString(strings.ReplaceAll(id, "-", ""))
	if err != nil || len(raw) != 16 {
		return "", errors.New("invalid job ID")
	}
	return strings.ToLower(id), nil
}

func Class(task Task, c Conflict) string {
	return strings.Join([]string{task.Kind, task.Item.FromSource, task.Item.ToSource, c.Source, c.TargetKind, c.Class}, "\x00")
}

func SetState(ctx context.Context, tx *sql.Tx, id, state string, now time.Time) error {
	var conflicting, retryable, retargetable, hasUndo, reversing, pending bool
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM finder_job_work WHERE job_id=? AND token IS NOT NULL),
		EXISTS(SELECT 1 FROM finder_job_items JOIN finder_job_work USING(job_id,ordinal)
			WHERE job_id=? AND state='failed' AND retryable=1 AND published=0),
		EXISTS(SELECT 1 FROM finder_job_items JOIN finder_job_work USING(job_id,ordinal)
			WHERE job_id=? AND state IN ('failed','conflict') AND retargetable=1 AND published=0),
		EXISTS(SELECT 1 FROM finder_job_undo_steps WHERE job_id=?),
		EXISTS(SELECT 1 FROM finder_job_execution WHERE undo_for=?),
		EXISTS(SELECT 1 FROM finder_job_items JOIN finder_job_work USING(job_id,ordinal)
			WHERE job_id=? AND state IN ('running','suspended','queued','conflict'))`, id, id, id, id, id, id).
		Scan(&conflicting, &retryable, &retargetable, &hasUndo, &reversing, &pending); err != nil {
		return err
	}
	actions := []string{}
	restart := false
	switch state {
	case "queued", "running":
		actions = append(actions, "cancel", "pause")
	case "waiting":
		actions = append(actions, "cancel", "pause", "input")
	case "waitingJob", "pausing":
		actions = append(actions, "cancel")
	case "paused":
		actions = append(actions, "cancel", "resume")
	case "failed":
		if conflicting {
			actions = append(actions, "resolve", "cancel")
		} else {
			if !pending {
				actions = append(actions, "dismiss")
			}
			if pending || retryable || retargetable {
				actions = append(actions, "cancel")
			}
			if retryable && !reversing {
				actions = append(actions, "restart")
				restart = true
			}
		}
		if retargetable && !reversing {
			actions = append(actions, "retarget")
		}
	case "completed", "cancelled":
		actions = append(actions, "dismiss")
	}
	undoable := hasUndo && !reversing && !conflicting && !pending &&
		(state == "failed" || state == "completed" || state == "cancelled")
	if undoable {
		actions = append(actions, "undo")
	}
	raw, err := json.Marshal(actions)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE finder_jobs SET state=?,actions=?,restart=?,updated=?,
		rate=CASE WHEN ?='running' THEN rate ELSE 0 END,
		details=json_set(details,'$.undoable',json(?)) WHERE id=?`,
		state, string(raw), restart, now.Unix(), state, fmt.Sprint(undoable), id)
	return err
}

func clearConflicts(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE finder_job_work SET token=NULL,conflict=NULL,decision=NULL
		WHERE job_id=?`, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE finder_jobs SET details=json_remove(details,'$.conflict') WHERE id=?`, id)
	return err
}

func (e *Engine) finishItem(ctx context.Context, tx *sql.Tx, c *claim, result Result, runErr error, status string) error {
	id, ordinal := c.task.JobID, c.task.Ordinal
	if result.Conflict != nil && runErr == nil && !c.task.Canceling {
		if err := recordResult(ctx, tx, c, result); err != nil {
			return err
		}
		return saveConflict(ctx, tx, c.task, *result.Conflict, status != "cancelling")
	}
	state := result.State
	if state == "" {
		state = "completed"
	}
	var failure *Failure
	var stopped bool
	switch {
	case errors.Is(runErr, ErrPaused):
		state, stopped = "suspended", true
	case errors.Is(runErr, ErrCanceled):
		state, stopped = "cancelled", true
	case errors.Is(runErr, ErrWaitingInput):
		state, stopped = "queued", true
	case errors.As(runErr, &failure):
		state = "failed"
	case runErr != nil || result.Conflict != nil:
		state = "failed"
		if runErr != nil {
			e.cfg.Log.Printf("job %s item %d: %v", id, ordinal, runErr)
		}
	}
	switch state {
	case "completed", "merged", "skipped", "failed", "suspended", "cancelled", "queued":
	default:
		return errors.New("invalid delegate result state")
	}
	if err := recordResult(ctx, tx, c, result); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE finder_job_items SET state=? WHERE job_id=? AND ordinal=?`, state, id, ordinal); err != nil {
		return err
	}
	retryable := failure != nil && failure.Retryable && !result.Published
	retargetable := failure != nil && failure.Retargetable && !result.Published
	var receipt any
	if state == "failed" {
		issue := itemFailure{Code: 409, Reason: result.Reason, RecoverySource: result.RecoverySource, RecoveryPath: result.RecoveryPath}
		if failure != nil {
			issue.Reason, issue.RetrySource, issue.RetryPath = failure.Reason, failure.RetrySource, failure.RetryPath
			if failure.Code >= 400 && failure.Code < 600 {
				issue.Code = failure.Code
			}
		}
		if issue.Reason == "" {
			issue.Reason = "job item requires review"
		}
		if issue.RecoverySource == "" && issue.RecoveryPath != "" {
			issue.RecoverySource = c.task.Item.FromSource
		}
		raw, err := json.Marshal(issue)
		if err != nil {
			return err
		}
		receipt = string(raw)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE finder_job_work SET retryable=?,retargetable=?,token=NULL,conflict=NULL,
		failure=?,decision=CASE WHEN ? THEN decision END WHERE job_id=? AND ordinal=?`,
		retryable, retargetable, receipt, stopped && state != "cancelled", id, ordinal); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE finder_jobs SET details=json_remove(details,'$.conflict') WHERE id=?`, id)
	return err
}

type itemFailure struct {
	Code           int    `json:"code"`
	Reason         string `json:"reason"`
	RetrySource    string `json:"retrySource"`
	RetryPath      string `json:"retryPath"`
	RecoverySource string `json:"recoverySource"`
	RecoveryPath   string `json:"recoveryPath"`
}

func recordResult(ctx context.Context, tx *sql.Tx, c *claim, result Result) error {
	id, ordinal := c.task.JobID, c.task.Ordinal
	if result.Destination != nil && result.Destination.ToSource != "" && result.Conflict == nil {
		if _, err := tx.ExecContext(ctx, `UPDATE finder_job_items SET to_source=?,to_path=? WHERE job_id=? AND ordinal=?`,
			result.Destination.ToSource, result.Destination.ToPath, id, ordinal); err != nil {
			return err
		}
	}
	copied := max(result.Copied, 0)
	if _, err := tx.ExecContext(ctx, `UPDATE finder_job_work SET published=max(published,?),
		copied=max(copied,?),total=max(total,?) WHERE job_id=? AND ordinal=?`,
		result.Published, copied, copied, id, ordinal); err != nil {
		return err
	}
	if result.Undo != nil && c.task.Undo == nil {
		raw, err := json.Marshal(result.Undo)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO finder_job_undo_steps(job_id,ordinal,step) VALUES (?,?,?)
			ON CONFLICT(job_id,ordinal) DO UPDATE SET step=excluded.step`, id, ordinal, string(raw)); err != nil {
			return err
		}
	}
	return nil
}

func refreshFailure(ctx context.Context, tx *sql.Tx, id string) error {
	// While a collision is open its ordinal and path take precedence. A
	// subsequent successful item must not hide an earlier failed item.
	_, err := tx.ExecContext(ctx, `WITH first_failure AS (
			SELECT w.ordinal,w.failure FROM finder_job_work w JOIN finder_job_items i USING(job_id,ordinal)
			WHERE w.job_id=? AND i.state='failed' AND w.failure IS NOT NULL
			ORDER BY (w.retargetable AND NOT w.published) DESC,
				(json_extract(w.failure,'$.recoveryPath')<>'') DESC,w.ordinal LIMIT 1
		)
		UPDATE finder_jobs SET
			reason=COALESCE((SELECT json_extract(failure,'$.reason') FROM first_failure),''),
			details=json_patch(json_remove(details,'$.code','$.ordinal','$.retrySource','$.retryPath',
				'$.recoverySource','$.recoveryPath'),
				COALESCE((SELECT json_remove(json_set(failure,'$.ordinal',ordinal),'$.reason') FROM first_failure),'{}'))
		WHERE id=? AND json_type(details,'$.conflict') IS NULL`, id, id)
	return err
}

func saveConflict(ctx context.Context, tx *sql.Tx, task Task, conflict Conflict, allowApplyAll bool) error {
	if conflict.Source == "" || conflict.Path == "" || conflict.Fingerprint == "" || len(conflict.Choices) == 0 {
		return errors.New("delegate conflict is missing identity or choices")
	}
	// A merge can encounter many child collisions within a single ordinal.
	// The previous child's decision does not consume the class rule. A
	// repeat at the same path, however, could be an external replacement
	// and must receive a new explicit decision.
	previous := task.Decision
	newCollision := previous == nil || previous.Source != "" && previous.Path != "" &&
		(previous.Source != conflict.Source || previous.Path != conflict.Path)
	if allowApplyAll && newCollision {
		var choice string
		err := tx.QueryRowContext(ctx, `SELECT choice FROM finder_job_apply_all WHERE job_id=? AND class=?`,
			task.JobID, Class(task, conflict)).Scan(&choice)
		if err == nil && slices.Contains(conflict.Choices, choice) {
			return resolveItem(ctx, tx, task.JobID, task.Ordinal, conflict, choice)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	token := NewID()
	raw, err := json.Marshal(conflict)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE finder_job_work SET conflict=?,token=?,decision=NULL,retargetable=?
		WHERE job_id=? AND ordinal=?`, string(raw), token, task.Kind == "restore", task.JobID, task.Ordinal); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE finder_job_items SET state='conflict' WHERE job_id=? AND ordinal=?`,
		task.JobID, task.Ordinal); err != nil {
		return err
	}
	choices, err := json.Marshal(conflict.Choices)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE finder_jobs SET reason='目的地已有同名項目',details=json_set(details,
		'$.code',409,'$.ordinal',?,'$.retrySource',?,'$.retryPath',?,
		'$.conflict',json_object('token',?,'ordinal',?,'source',?,'path',?,'targetKind',?,'choices',json(?))) WHERE id=?`,
		task.Ordinal, conflict.Source, conflict.Path, token, task.Ordinal, conflict.Source, conflict.Path, conflict.TargetKind, string(choices), task.JobID)
	return err
}

func resolveItem(ctx context.Context, tx *sql.Tx, id string, ordinal int64, conflict Conflict, choice string) error {
	decision := Decision{Choice: choice, Fingerprint: conflict.Fingerprint, Source: conflict.Source, Path: conflict.Path}
	raw, err := json.Marshal(decision)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE finder_job_work SET decision=?,token=NULL,conflict=NULL,retargetable=0
		WHERE job_id=? AND ordinal=?`, string(raw), id, ordinal); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE finder_job_items SET state='queued' WHERE job_id=? AND ordinal=?`, id, ordinal); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE finder_jobs SET reason='', details=json_remove(details,'$.conflict','$.code',
		'$.ordinal','$.retrySource','$.retryPath') WHERE id=?`, id)
	return err
}

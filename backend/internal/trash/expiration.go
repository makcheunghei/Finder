package trash

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"
)

const cleanupBatchSize = 128

func retentionRequest(target CleanupTarget) CleanupRequest {
	return CleanupRequest{
		Key:    Key{JobID: "retention", Purpose: target.ID},
		Target: target, Retention: true,
	}
}

// RecoverCleanup resumes scheduled work and repairs receipts whose owning
// job no longer exists. Grant-bound cleanup remains owned by the job engine.
func (s Service) RecoverCleanup(ctx context.Context) error {
	var failures error
	for after := ""; ; {
		rows, err := s.DB.Reader.QueryContext(ctx, `
SELECT c.trash_id,c.owner_id,c.source_name,c.original_path,c.generation,c.deleted_ns,c.mode
FROM finder_trash_cleanup c
WHERE c.state IN ('prepared','removing') AND c.trash_id>?
  AND (c.mode='retention' OR (c.grant_bound=0 AND NOT EXISTS (SELECT 1 FROM finder_job_execution e WHERE e.job_id=c.job_id)))
ORDER BY c.trash_id LIMIT ?`, after, cleanupBatchSize)
		if err != nil {
			return err
		}
		type receipt struct {
			target CleanupTarget
			mode   string
		}
		var batch []receipt
		for rows.Next() {
			var r receipt
			t := &r.target
			if err := rows.Scan(&t.ID, &t.OwnerID, &t.Source, &t.Path, &t.Generation, &t.DeletedNS, &r.mode); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, r := range batch {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if disk := s.Sources[r.target.Source]; disk == nil || disk.ReadOnly {
				continue
			}
			failures = errors.Join(failures, s.recoverCleanup(ctx, r.target, r.mode))
		}
		if len(batch) < cleanupBatchSize {
			return failures
		}
		after = batch[len(batch)-1].target.ID
	}
}

func (s Service) recoverCleanup(ctx context.Context, target CleanupTarget, mode string) error {
	var err error
	if mode == "retention" {
		req := retentionRequest(target)
		req.Checkpoint = ctx.Err
		_, err = s.Cleanup(ctx, req)
	} else {
		plan, readErr := readCleanupPlan(ctx, s.DB.Reader, target.ID)
		if readErr != nil {
			return readErr
		}
		durable := context.WithoutCancel(ctx)
		if plan.state == "prepared" {
			// Without a surviving job there is no authority to start removal.
			_, err = s.stageCleanup(durable, plan, CleanupRequest{}, true)
		} else if plan.state == "removing" {
			_, err = s.removeCleanup(durable, plan, nil)
		}
	}
	return ordinaryCleanupOutcome(err)
}

// Expire walks candidates in batches without holding a read cursor open
// across filesystem work. Cleanup rechecks policy and reservations
// in the writer transaction before moving any object.
func (s Service) Expire(ctx context.Context, sourceName string, now time.Time) error {
	var days int
	err := s.DB.Reader.QueryRowContext(ctx, `SELECT days FROM retention WHERE source=? AND enabled=1`,
		sourceName).Scan(&days)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	cutoff := retentionCutoff(now, days)
	var failures error
	var after CleanupTarget
	after.DeletedNS = math.MinInt64
	for ctx.Err() == nil {
		rows, err := s.DB.Reader.QueryContext(ctx, `
SELECT t.id,t.user_id,t.original_path,coalesce(t.generation,''),t.deleted_ns
FROM finder_trash t
WHERE t.source_name=? AND t.state='trashed' AND t.deleted_ns<=?
  AND (t.deleted_ns,t.id)>(?,?)
  AND NOT EXISTS (SELECT 1 FROM finder_trash_cleanup c WHERE c.trash_id=t.id)
ORDER BY t.deleted_ns,t.id LIMIT ?`, sourceName, cutoff, after.DeletedNS, after.ID, cleanupBatchSize)
		if err != nil {
			return errors.Join(failures, err)
		}
		var batch []CleanupTarget
		for rows.Next() {
			t := CleanupTarget{Source: sourceName}
			if err := rows.Scan(&t.ID, &t.OwnerID, &t.Path, &t.Generation, &t.DeletedNS); err != nil {
				rows.Close()
				return errors.Join(failures, err)
			}
			batch = append(batch, t)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return errors.Join(failures, err)
		}
		for _, target := range batch {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			req := retentionRequest(target)
			req.Checkpoint = ctx.Err
			_, err := s.Cleanup(ctx, req)
			failures = errors.Join(failures, ordinaryCleanupOutcome(err))
		}
		if len(batch) < cleanupBatchSize {
			return failures
		}
		after = batch[len(batch)-1]
	}
	return ctx.Err()
}

func retentionCutoff(now time.Time, days int) int64 {
	return now.Add(-time.Duration(days) * 24 * time.Hour).UnixNano()
}

func ordinaryCleanupOutcome(err error) error {
	switch {
	case errors.Is(err, ErrPending):
		return err
	case errors.Is(err, ErrCleanupProtected), errors.Is(err, ErrCleanupNotDue), errors.Is(err, ErrNotFound):
		return nil
	default:
		return err
	}
}

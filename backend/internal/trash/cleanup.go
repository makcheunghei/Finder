package trash

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
)

var (
	ErrCleanupProtected = errors.New("trash item is reserved by recoverable work")
	ErrCleanupChanged   = errors.New("trash item no longer matches the confirmed object")
	ErrCleanupNotDue    = errors.New("trash item is no longer due for retention")
	ErrCleanupReview    = errors.New("trash cleanup requires review")
)

const (
	AfterCleanupPlan   Point = "after-cleanup-plan"
	AfterCleanupRename Point = "after-cleanup-rename"
	AfterCleanupUnlink Point = "after-cleanup-unlink"
	AfterCleanupSync   Point = "after-cleanup-sync"
)

type CleanupTarget struct {
	ID, OwnerID, Source, Path, Generation string
	DeletedNS                             int64
}

type CleanupRequest struct {
	Key
	Target CleanupTarget
	// Retention is a source policy and does not impersonate a file owner.
	Retention  bool
	Canceling  bool
	Checkpoint func() error
	Authorize  func(string, policy.Action) error
	// Guard remains active after quarantine, when cancellation no longer
	// interrupts the durability protocol. A denial stops further vault access.
	Guard func(string) error
}

type CleanupResult struct {
	Removed bool
	Started bool
}

type cleanupPlan struct {
	key, job, mode, state string
	target                CleanupTarget
	vault                 source.WriteInfo
	nodes                 []cleanupNode
}

func (p cleanupPlan) quarantine() string { return ".purge-" + p.key }

func cleanupTarget(ctx context.Context, db rowReader, owner, id string) (CleanupTarget, string, error) {
	target := CleanupTarget{ID: id, OwnerID: owner}
	var vault, state string
	err := db.QueryRowContext(ctx, `SELECT source_name,original_path,coalesce(generation,''),deleted_ns,coalesce(vault_path,''),state
FROM finder_trash WHERE id=? AND user_id=?`, id, owner).
		Scan(&target.Source, &target.Path, &target.Generation, &target.DeletedNS, &vault, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return target, "", ErrNotFound
	}
	if err == nil && state == "trashed" && vault != id {
		return target, state, ErrCleanupChanged
	}
	return target, state, err
}

func ReadCleanupTarget(ctx context.Context, db rowReader, owner, id string) (CleanupTarget, error) {
	target, state, err := cleanupTarget(ctx, db, owner, id)
	if err == nil && state != "trashed" {
		err = ErrNotFound
	}
	return target, err
}

func readCleanupPlan(ctx context.Context, db rowReader, id string) (cleanupPlan, error) {
	var p cleanupPlan
	p.target.ID = id
	var vault, nodes string
	err := db.QueryRowContext(ctx, `SELECT op_key,job_id,mode,state,owner_id,source_name,original_path,
generation,deleted_ns,vault_object,nodes FROM finder_trash_cleanup WHERE trash_id=?`, id).
		Scan(&p.key, &p.job, &p.mode, &p.state, &p.target.OwnerID, &p.target.Source,
			&p.target.Path, &p.target.Generation, &p.target.DeletedNS, &vault, &nodes)
	if err == nil {
		err = errors.Join(json.Unmarshal([]byte(vault), &p.vault), json.Unmarshal([]byte(nodes), &p.nodes))
	}
	return p, err
}

func (s Service) Cleanup(ctx context.Context, req CleanupRequest) (CleanupResult, error) {
	key, err := req.Key.value()
	t := req.Target
	if err != nil || !validCleanupID(t.ID) || !canonicalItem(t.Path) || t.OwnerID == "" {
		return CleanupResult{}, ErrForbidden
	}
	mode := "manual"
	if req.Retention {
		mode = "retention"
	}
	existing, err := readCleanupPlan(ctx, s.DB.Reader, t.ID)
	switch {
	case err == nil:
		if existing.target != t {
			return CleanupResult{}, ErrCleanupChanged
		}
		if existing.key != key || existing.mode != mode {
			if existing.state == "done" {
				return CleanupResult{}, ErrNotFound
			}
			return CleanupResult{}, ErrCleanupProtected
		}
		switch existing.state {
		case "done":
			return CleanupResult{Removed: true, Started: true}, nil
		case "review":
			return CleanupResult{Started: true}, ErrCleanupReview
		case "removing":
			return s.removeCleanup(context.WithoutCancel(ctx), existing, req.Guard)
		}
	case !errors.Is(err, sql.ErrNoRows):
		return CleanupResult{}, err
	default:
		if req.Canceling {
			return CleanupResult{}, nil
		}
		if req.Checkpoint != nil {
			if err := req.Checkpoint(); err != nil {
				return CleanupResult{}, err
			}
		}
		existing = cleanupPlan{key: key, job: req.JobID, mode: mode, state: "prepared", target: t}
		existing, err = s.prepareCleanup(ctx, existing, req)
		if err != nil {
			return CleanupResult{}, err
		}
		if err := s.at(AfterCleanupPlan); err != nil {
			return CleanupResult{}, errors.Join(ErrPending, err)
		}
	}

	var stop error
	if !req.Canceling && req.Checkpoint != nil {
		stop = req.Checkpoint()
	}
	durable := context.WithoutCancel(ctx)
	started, err := s.stageCleanup(durable, existing, req, req.Canceling || stop != nil)
	if err != nil {
		return CleanupResult{}, err
	}
	if !started {
		return CleanupResult{}, stop
	}
	return s.removeCleanup(durable, existing, req.Guard)
}

func (s Service) cleanupAllowed(ctx context.Context, tx *sql.Tx, req CleanupRequest) error {
	target, state, err := cleanupTarget(ctx, tx, req.Target.OwnerID, req.Target.ID)
	if err != nil {
		return err
	}
	if state != "trashed" {
		if state == "restoring" {
			return ErrCleanupProtected
		}
		return ErrNotFound
	}
	if target != req.Target {
		return ErrCleanupChanged
	}
	if req.Retention {
		var days int
		err := tx.QueryRowContext(ctx, `SELECT days FROM retention WHERE source=? AND enabled=1`, target.Source).Scan(&days)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrCleanupNotDue
		}
		if err != nil {
			return err
		}
		if target.DeletedNS > retentionCutoff(s.now(), days) {
			return ErrCleanupNotDue
		}
	} else if req.Authorize == nil {
		return ErrForbidden
	} else if err := req.Authorize(target.Path, policy.View|policy.Delete); err != nil {
		return err
	}
	protected, err := cleanupProtected(ctx, tx, target)
	if err == nil && protected {
		return ErrCleanupProtected
	}
	return err
}

func (s Service) prepareCleanup(ctx context.Context, p cleanupPlan, req CleanupRequest) (cleanupPlan, error) {
	err := store.Write(ctx, s.DB.Writer, func(tx *sql.Tx) error {
		if err := s.cleanupAllowed(ctx, tx, req); err != nil {
			return err
		}
		if _, err := readCleanupPlan(ctx, tx, p.target.ID); err == nil {
			return ErrCleanupProtected
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var recorded source.WriteInfo
		if err := json.Unmarshal([]byte(p.target.Generation), &recorded); err != nil || !recorded.Identity.Known() {
			return ErrCleanupChanged
		}
		disk, err := s.disk(p.target.Source)
		if err != nil {
			return err
		}
		vault, err := disk.OpenWriteDir(source.TrashArea, ".")
		if err != nil {
			return err
		}
		defer vault.Close()
		p.vault, err = vault.Self()
		if err != nil {
			return err
		}
		info, err := vault.Stat(p.target.ID)
		if err != nil || !sameRevision(recorded, info, false) {
			return ErrCleanupChanged
		}
		if err := inventoryCleanup(ctx, vault, p.target.ID, ".", info, &p.nodes, p.target.Path, req.Guard); err != nil {
			return err
		}
		if err := authorizeCleanup(req, p.nodes); err != nil {
			return err
		}
		vaultObject, err := json.Marshal(p.vault)
		if err != nil {
			return err
		}
		nodes, err := json.Marshal(p.nodes)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO finder_trash_cleanup
(trash_id,op_key,job_id,owner_id,source_name,original_path,generation,deleted_ns,mode,state,vault_object,nodes,grant_bound)
VALUES(?,?,?,?,?,?,?,?,?,'prepared',?,?,?)`, p.target.ID, p.key, p.job, p.target.OwnerID, p.target.Source,
			p.target.Path, p.target.Generation, p.target.DeletedNS, p.mode, string(vaultObject), string(nodes), req.Guard != nil)
		return err
	})
	return p, err
}

func (s Service) cleanupVault(p cleanupPlan) (*source.WriteDir, error) {
	disk, err := s.disk(p.target.Source)
	if err != nil {
		return nil, err
	}
	vault, err := disk.OpenWriteDir(source.TrashArea, ".")
	if err != nil {
		return nil, err
	}
	current, err := vault.Self()
	if err != nil || !sameDirectory(p.vault, current, false) {
		_ = vault.Close()
		return nil, errors.Join(ErrCleanupReview, err)
	}
	return vault, nil
}

// Reserving the writer across the rename and state transition makes the
// last ACL/policy/protection check the cutover to irreversible cleanup.
func (s Service) stageCleanup(ctx context.Context, p cleanupPlan, req CleanupRequest, stop bool) (bool, error) {
	var started bool
	var outcome error
	err := store.Write(ctx, s.DB.Writer, func(tx *sql.Tx) error {
		current, err := readCleanupPlan(ctx, tx, p.target.ID)
		if err != nil {
			return err
		}
		if current.key != p.key || len(current.nodes) == 0 {
			return ErrCleanupReview
		}
		if current.state != "prepared" {
			started = current.state == "removing" || current.state == "done"
			if !started {
				outcome = ErrCleanupReview
			}
			return nil
		}
		if req.Guard != nil {
			if err := req.Guard(p.target.Path); err != nil {
				return err
			}
		}
		vault, err := s.cleanupVault(current)
		if err != nil {
			return err
		}
		defer vault.Close()
		root := current.nodes[0].Info
		original, present, err := statEntry(vault, p.target.ID)
		if err != nil {
			return err
		}
		staged, quarantined, err := statEntry(vault, p.quarantine())
		if err != nil {
			return err
		}
		if present && quarantined || quarantined && !sameRenamedObject(root, staged, false) ||
			present && !sameRevision(root, original, false) {
			outcome = ErrCleanupReview
			return markCleanupReview(ctx, tx, p, "vault identity changed before cleanup")
		}

		if !stop {
			outcome = s.cleanupAllowed(ctx, tx, req)
			if outcome == nil {
				outcome = authorizeCleanup(req, current.nodes)
			}
		}
		if stop || outcome != nil {
			if quarantined {
				if err := vault.RenameNoReplace(p.quarantine(), vault, p.target.ID); err != nil {
					return err
				}
				// A rename can change ctime. Keep the original generation as
				// the confirmation fence, with evidence of the allowed return.
				back, err := vault.Stat(p.target.ID)
				if err != nil || !sameRenamedObject(root, back, true) {
					outcome = ErrCleanupReview
					return markCleanupReview(ctx, tx, p, "returned vault identity could not be verified")
				}
				if err := refreshReturnedCleanup(ctx, tx, p, back); err != nil {
					return err
				}
				if err := vault.Sync(); err != nil {
					return err
				}
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM finder_trash_cleanup WHERE trash_id=? AND state='prepared'`, p.target.ID)
			return err
		}

		if !present && !quarantined {
			outcome = ErrCleanupReview
			return markCleanupReview(ctx, tx, p, "vault object missing before cleanup")
		}
		if !quarantined {
			if err := vault.RenameNoReplace(p.target.ID, vault, p.quarantine()); err != nil {
				return err
			}
			if err := s.at(AfterCleanupRename); err != nil {
				return err
			}
			staged, err = vault.Stat(p.quarantine())
			if err != nil || !sameRenamedObject(root, staged, false) {
				outcome = ErrCleanupReview
				return markCleanupReview(ctx, tx, p, "quarantined object does not match inventory")
			}
		}
		if err := vault.Sync(); err != nil {
			return err
		}
		if err := invalidatePurgedUndo(ctx, tx, p.target.ID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE finder_trash_cleanup SET state='removing' WHERE trash_id=? AND state='prepared'`, p.target.ID)
		started = err == nil
		return err
	})
	if err != nil {
		return false, errors.Join(ErrPending, err)
	}
	return started, outcome
}

func refreshReturnedCleanup(ctx context.Context, tx *sql.Tx, p cleanupPlan, actual source.WriteInfo) error {
	data, err := json.Marshal(actual)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE finder_trash SET generation=? WHERE id=? AND generation=?`,
		string(data), p.target.ID, p.target.Generation)
	if err != nil {
		return err
	}
	// Only the original manual work (e.g. Pause/Resume) keeps its pin.
	// Separately confirmed jobs must inspect the newly returned generation.
	_, err = tx.ExecContext(ctx, `UPDATE finder_purge_targets SET generation=? WHERE job_id=? AND trash_id=? AND generation=?`,
		string(data), p.job, p.target.ID, p.target.Generation)
	return err
}

func markCleanupReview(ctx context.Context, tx *sql.Tx, p cleanupPlan, reason string) error {
	_, err := tx.ExecContext(ctx, `UPDATE finder_trash_cleanup SET state='review',reason=? WHERE trash_id=? AND op_key=?`,
		reason, p.target.ID, p.key)
	return err
}

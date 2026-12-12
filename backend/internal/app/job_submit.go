package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"path"
	"slices"
	"strings"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/store"
)

type jobLabels struct{ icon, verb string }

var labelsByJobKind = map[string]jobLabels{
	"mkdir": {"folder", "新增資料夾"}, "create": {"file", "新增檔案"}, "upload": {"upload", "上傳"},
	"rename": {"folder", "重新命名"}, "copy": {"copy", "複製"}, "move": {"folder", "移動"},
	"tag": {"tag", "標籤"}, "pin": {"star", "加入最愛"}, "unpin": {"star", "移除最愛"},
	"shortcut": {"folder", "編輯捷徑"}, "trash": {"trash", "移至回收筒"}, "restore": {"trash", "還原"},
	"archive": {"archive", "壓縮"}, "extract": {"archive", "解壓縮"}, "purge": {"trash", "永久清理"},
	"empty": {"trash", "清空回收筒"}, "reindex": {"folder", "重建搜尋索引"},
}

func jobJSON(w http.ResponseWriter, r *http.Request, data any, optional bool) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20))
	decoder.DisallowUnknownFields()
	err := decoder.Decode(data)
	if optional && errors.Is(err, io.EOF) || err == nil && decoder.Decode(new(any)) == io.EOF {
		return true
	}
	var size *http.MaxBytesError
	if errors.As(err, &size) {
		fail(w, http.StatusRequestEntityTooLarge, "job request too large")
	} else {
		fail(w, http.StatusBadRequest, "invalid job JSON")
	}
	return false
}

func (a *App) requireJobSession(w http.ResponseWriter, r *http.Request) (session, bool) {
	s, ok := a.requireSession(w, r)
	if !ok {
		return s, false
	}
	if match, err := workspaceWriteUsername(r, s.User.Username); err != nil || !match {
		a.failure(w, errForbidden)
		return s, false
	}
	return s, true
}

func (a *App) submitJob(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireJobSession(w, r)
	if !ok {
		return
	}
	var input jobs.Request
	if !jobJSON(w, r, &input, false) {
		return
	}
	a.createJobResponse(w, r, s, input, http.StatusAccepted)
}

func (a *App) createJobResponse(w http.ResponseWriter, r *http.Request, s session, input jobs.Request, status int) {
	input, hash, err := jobRequestHash(input)
	if err != nil {
		a.jobFailure(w, err)
		return
	}
	ctx := r.Context()
	var id string
	var response workspaceJob
	err = store.Write(ctx, a.db.Writer, func(tx *sql.Tx) error {
		if err := a.guardSession(ctx, tx, s); err != nil {
			return err
		}
		acl, err := a.policy.Snapshot(ctx, s.User.Principal)
		if err != nil {
			return err
		}
		var oldHash []byte
		err = tx.QueryRowContext(ctx, `SELECT j.id,e.request_hash FROM finder_jobs j
			LEFT JOIN finder_job_execution e ON e.job_id=j.id WHERE j.user_id=? AND j.request_id=?`,
			s.User.UserID, input.RequestID).Scan(&id, &oldHash)
		switch {
		case err == nil && bytes.Equal(oldHash, hash[:]):
		case err == nil:
			// Check visibility before revealing that this request ID already
			// exists, even when a scope was narrowed after submission.
			if _, _, err := readWorkspaceOwnedJob(ctx, tx, acl, s.User.UserID, id); err != nil {
				return err
			}
			return errJobPayload
		case errors.Is(err, sql.ErrNoRows):
			id, err = a.insertJob(ctx, tx, s.User.Principal, acl, input, hash[:])
			if err != nil {
				return err
			}
		default:
			return err
		}
		var items []workspaceItemRow
		response, items, err = readWorkspaceOwnedJob(ctx, tx, acl, s.User.UserID, id)
		response.setTargets(items)
		return err
	})
	if err != nil {
		a.jobFailure(w, err)
		return
	}
	a.wakeJobs()
	writeJSON(w, status, response)
}

func jobRequestHash(input jobs.Request) (jobs.Request, [32]byte, error) {
	var err error
	input.RequestID, err = jobs.CanonicalID(input.RequestID)
	if err != nil {
		return input, [32]byte{}, errJobInput
	}
	if !jobKindSupported(input.Kind) {
		return input, [32]byte{}, errJobKind
	}
	if input.UndoJob != "" {
		input.UndoJob, err = jobs.CanonicalID(input.UndoJob)
		if err != nil || input.Kind != "restore" || len(input.Items) != 0 {
			return input, [32]byte{}, errJobInput
		}
	}
	if err := validateJobEnvelope(input); err != nil {
		return input, [32]byte{}, errJobInput
	}
	raw, err := json.Marshal(input)
	return input, sha256.Sum256(raw), err
}

func (a *App) insertJob(ctx context.Context, tx *sql.Tx, who policy.Principal, acl *policy.Snapshot, request jobs.Request, hash []byte) (string, error) {
	var anchorSource, anchorPath, destination, name string
	state := "queued"
	id := jobs.NewID()
	var undo any
	items := slices.Clone(request.Items)
	var err error
	switch {
	case request.UndoJob != "":
		anchorSource, anchorPath, name, err = a.checkUndoParent(ctx, tx, acl, who.UserID, request.UndoJob)
		if err != nil {
			return "", err
		}
		undo, state = request.UndoJob, "waitingJob"
	case isPurgeJob(request.Kind):
		items, anchorSource, anchorPath, err = a.preparePurgeJob(ctx, tx, who, acl, request)
		if err != nil {
			return "", err
		}
		name = path.Base(anchorPath)
		if len(items) == 0 {
			name = anchorSource
		}
	default:
		if request.Kind == "reindex" && !who.Admin {
			return "", errForbidden
		}
		if request.Kind == "restore" {
			for _, item := range items {
				if item.TrashID == "" || item.FromSource != "" || item.FromPath != "" {
					return "", errJobInput
				}
			}
			items, err = a.prepareTrashJob(ctx, tx, who, request.Kind, items)
			if err != nil {
				return "", err
			}
		}
		if err := normalizeJobItems(acl, request.Kind, items); err != nil {
			return "", err
		}
		anchorSource, anchorPath = items[0].FromSource, items[0].FromPath
		if items[0].ToSource != "" {
			anchorSource, anchorPath = items[0].ToSource, items[0].ToPath
			destination = path.Dir(anchorPath)
		}
		name = path.Base(anchorPath)
		if request.Kind == "extract" && items[0].ExistingDirectory {
			destination = anchorPath
			name = path.Base(items[0].FromPath)
		}
		if request.Kind == "reindex" && (request.Items[0].FromPath == "" || request.Items[0].FromPath == "/") {
			name = anchorSource
		}
	}
	labels := labelsByJobKind[request.Kind]
	now := a.clock()
	if _, err := tx.ExecContext(ctx, `INSERT INTO finder_jobs
		(id,user_id,request_id,kind,state,source_name,path,destination,name,icon,verb,count,created,updated)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, who.UserID, request.RequestID, request.Kind, state, anchorSource, anchorPath, destination, name,
		labels.icon, labels.verb, len(items), now.Unix(), now.Unix()); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO finder_job_execution(job_id,request_hash,auto_name,undo_for) VALUES (?,?,?,?)`,
		id, hash, request.AutoName, undo); err != nil {
		return "", err
	}
	for ordinal, item := range items {
		if err := jobs.InsertItem(ctx, tx, id, int64(ordinal), item, nil); err != nil {
			return "", err
		}
	}
	if request.Kind == "trash" && undo == nil {
		if err := a.prepareTrashPins(ctx, tx, id, items); err != nil {
			return "", err
		}
	}
	if isPurgeJob(request.Kind) {
		if err := a.preparePurgePins(ctx, tx, id, items); err != nil {
			return "", err
		}
	}
	if request.Kind == "upload" {
		if err := a.prepareUpload(ctx, tx, id, items); err != nil {
			return "", err
		}
		var expected, pending int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(sum(size),0),count(*) FILTER (WHERE ready=0)
			FROM finder_job_inputs WHERE job_id=?`, id).Scan(&expected, &pending); err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE finder_jobs SET total=?,known=1,
			details=json_set(details,'$.expected',?,'$.received',0) WHERE id=?`, expected, expected, id); err != nil {
			return "", err
		}
		if pending != 0 {
			state = "waiting"
		}
	}
	if err := jobs.SetState(ctx, tx, id, state, now); err != nil {
		return "", err
	}
	if request.UndoJob != "" {
		var parentState string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM finder_jobs WHERE id=?`, request.UndoJob).Scan(&parentState); err != nil {
			return "", err
		}
		if err := jobs.SetState(ctx, tx, request.UndoJob, parentState, now); err != nil {
			return "", err
		}
	}
	return id, nil
}

func (a *App) checkUndoParent(ctx context.Context, tx *sql.Tx, acl *policy.Snapshot, owner, id string) (string, string, string, error) {
	parent, _, err := readWorkspaceOwnedJob(ctx, tx, acl, owner, id)
	if err != nil {
		return "", "", "", err
	}
	var managed, dismissed, already, receipts, conflicting, pending bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM finder_job_execution WHERE undo_for=?),
		EXISTS(SELECT 1 FROM finder_job_undo_steps WHERE job_id=?),
		EXISTS(SELECT 1 FROM finder_job_work WHERE job_id=? AND token IS NOT NULL),
		EXISTS(SELECT 1 FROM finder_job_execution WHERE job_id=j.id),dismissed,
		EXISTS(SELECT 1 FROM finder_job_items JOIN finder_job_work USING(job_id,ordinal)
			WHERE job_id=j.id AND state IN ('running','suspended','queued','conflict'))
		FROM finder_jobs j WHERE id=?`,
		id, id, id, id).Scan(&already, &receipts, &conflicting, &managed, &dismissed, &pending); err != nil {
		return "", "", "", err
	}
	terminal := slices.Contains([]string{"completed", "cancelled", "failed"}, parent.State)
	if !managed || dismissed || already || conflicting || terminal && (!receipts || pending) || !terminal && parent.Kind != "trash" {
		return "", "", "", errJobState
	}
	if err := a.validatePurgeUndo(ctx, tx, owner, id); err != nil {
		return "", "", "", err
	}
	return parent.source, parent.path, parent.Name, nil
}

func normalizeJobItems(acl *policy.Snapshot, kind string, items []jobs.Item) error {
	if len(items) == 0 {
		return errJobInput
	}
	var uploadSize int64
	for i := range items {
		item := &items[i]
		if kind == "archive" || kind == "extract" {
			if err := normalizeArchiveJobItem(acl, kind, item); err != nil {
				return err
			}
			continue
		}
		if item.ArchiveFormat != "" || len(item.Paths) != 0 || item.ExistingDirectory && kind != "mkdir" || (kind != "restore" && item.TrashID != "") ||
			(kind != "tag" && (item.Tag != "" || item.Enabled != nil)) || (kind != "shortcut" && item.Alias != "") {
			return errJobInput
		}
		if kind == "tag" && (item.Tag == "" || item.Enabled == nil) {
			return errJobInput
		}
		if item.ConflictPolicy != "" && item.ConflictPolicy != "keepBoth" && item.ConflictPolicy != "skip" &&
			!((kind == "copy" || kind == "move") && (item.ConflictPolicy == "replace" || item.ConflictPolicy == "merge")) {
			return errJobInput
		}
		if kind == "upload" {
			if item.Size == nil && (item.Directory == nil || !*item.Directory) {
				return errJobInput
			}
			if item.Size != nil {
				if *item.Size < 0 || *item.Size > math.MaxInt64-uploadSize {
					return errJobInput
				}
				uploadSize += *item.Size
			}
		}
		if kind != "restore" {
			if kind == "reindex" {
				if err := normalizeReindexTarget(item); err != nil {
					return err
				}
			}
			if err := resolveJobItem(acl, kind, item); err != nil {
				return err
			}
		}
		if err := validateCanonicalJobItem(acl, kind, *item); err != nil {
			return err
		}
	}
	return nil
}

func resolveJobItem(acl *policy.Snapshot, kind string, item *jobs.Item) error {
	from, to := jobRights(kind, *item)
	for _, p := range []struct {
		source string
		path   *string
		action policy.Action
	}{{item.FromSource, &item.FromPath, from}, {item.ToSource, &item.ToPath, to}} {
		if p.action == 0 {
			if p.source != "" || *p.path != "" {
				return errJobInput
			}
			continue
		}
		if canonical, err := policy.CanonicalPath(*p.path); err != nil || canonical != *p.path || p.source == "" {
			return errJobInput
		}
		resolved, err := acl.Resolve(p.source, *p.path, p.action)
		if err != nil {
			return errForbidden
		}
		*p.path = resolved
	}
	return nil
}

func jobRequestDisplayPath(p string) bool {
	canonical, err := policy.CanonicalPath(p)
	return err == nil && canonical == p && p != "/" && !strings.ContainsRune(p, 0)
}

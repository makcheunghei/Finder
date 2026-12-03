package state

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
	"github.com/gtsteffaniak/filebrowser/backend/internal/logger"
)

// The request is immutable. Resolved names, the empty-trash snapshot and per-item
// receipts survive closing a client and are never rebuilt when a request is replayed.
type FinderJobRequest struct {
	RequestID      string       `json:"requestId"`
	Kind           string       `json:"kind"`
	Items          []CopyTarget `json:"items,omitempty"`
	Source         string       `json:"source,omitempty"`
	Confirmed      bool         `json:"confirmed,omitempty"`
	UndoJob        string       `json:"undoJob,omitempty"`
	AutoName       bool         `json:"autoName,omitempty"`
	GrantRef       string       `json:"-"`
	ConflictPolicy string       `json:"-"`
	ConfirmationID string       `json:"-"`
}
type JobExecutor func(context.Context, *users.User, string, CopyTarget, string, string) error

var runFileCommand JobExecutor
var errJobInput = errors.New("等待裝置傳送檔案")
var errJobChanged = errors.New("選取的項目已變更。請核對資料夾並重新選取。")
var errJobUncertain = errors.New("服務中斷後未能核實上次搬移結果。請核對來源及目的地。")
var jobCreate sync.Mutex

// Roll back unfinished work without replacing the error that caused the caller to return.
func rollbackFinderTx(tx *sql.Tx) {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		logger.Warningf("Finder transaction rollback failed: %v", err)
	}
}

type JobFailure struct {
	Code    int
	Message string
}

func (e *JobFailure) Error() string { return e.Message }
func jobError(e error) (int, string) {
	var failure *JobFailure
	switch {
	case errors.As(e, &failure):
		return failure.Code, failure.Message
	case errors.Is(e, ErrFinderConflict), errors.Is(e, fs.ErrExist):
		return 409, "目的地已有同名項目，請改名或選擇另一個位置。"
	case errors.Is(e, errJobChanged), errors.Is(e, errJobUncertain):
		return 409, e.Error()
	case errors.Is(e, ErrFinderRequest):
		return 409, ErrFinderRequest.Error()
	case errors.Is(e, ErrFinderParent):
		return 422, ErrFinderParent.Error()
	case errors.Is(e, ErrFinderPermission), errors.Is(e, fs.ErrPermission):
		return 403, ErrFinderPermission.Error()
	case errors.Is(e, syscall.ENOSPC):
		return 507, "目的磁碟空間不足，請騰出空間再繼續。"
	case errors.Is(e, ErrFinderQuota):
		return 507, ErrFinderQuota.Error()
	case errors.Is(e, sql.ErrNoRows), errors.Is(e, fs.ErrNotExist):
		return 404, "找不到指定項目。"
	case errors.Is(e, ErrFinderPath):
		return 400, ErrFinderPath.Error()
	case errors.Is(e, ErrFinderOffline):
		return 503, ErrFinderOffline.Error()
	default:
		return 500, copyReason(e)
	}
}
func FinderJobError(e error) (int, string) { return jobError(e) }
func jobPath(p string) bool {
	clean, e := utils.SanitizePath(p)
	return e == nil && strings.HasPrefix(p, "/") && path.Clean(p) == p && clean != "/" && !strings.ContainsRune(p, 0)
}

// Only scope-relative Finder addresses leave the server. Both the logical and
// canonical path are checked even when a job is resumed from another client.
func jobEntry(u *users.User, source, relative string) (finderEntry, error) {
	var entry finderEntry
	if !jobPath(relative) {
		return entry, ErrFinderPath
	}
	idx := indexing.GetIndex(source)
	scope, e := u.GetScopeForSourceName(source)
	if idx == nil || e != nil {
		return entry, ErrFinderPermission
	}
	full := utils.JoinScopedIndexPath(scope, relative)
	if !AccessPermitted(idx.Path, utils.IndexPathFromNormalized(full, true), u.Username) {
		return entry, ErrFinderPermission
	}
	real, e := idx.GetRealPathForRemoval(scope, full)
	if e != nil {
		return entry, ErrFinderPermission
	}
	if !AccessPermittedAtRealPath(idx, u.Username, real, false) {
		return entry, ErrFinderPermission
	}
	entry = finderEntry{idx, scope, relative, full, real}
	return entry, nil
}
func jobIdentity(entry finderEntry) (string, error) {
	info, e := os.Lstat(entry.real)
	if e != nil {
		return "", e
	}
	id, e := identity(info)
	if e != nil {
		return "", e
	}
	return fmt.Sprintf("%s/%d/%d/%d", id, info.Size(), info.ModTime().UnixNano(), info.Mode()), nil
}
func writeRights(u *users.User, source string, need string) error {
	idx := indexing.GetIndex(source)
	p, e := u.FilePermsForSourceName(source)
	if idx == nil || e != nil || idx.Config.ReadOnly {
		return ErrFinderPermission
	}
	ok := map[string]bool{"create": p.Create, "modify": p.Modify, "delete": p.Delete}[need]
	if !ok {
		return ErrFinderPermission
	}
	return nil
}
func prepareJobItem(u *users.User, kind string, t *CopyTarget) (string, error) {
	switch kind {
	case "pin", "unpin", "shortcut":
		item, _, _, _, e := resolveFinderMark(u, t.FromSource, t.FromPath)
		if e != nil {
			return "", e
		}
		if item.Type != "directory" || t.FromPath == "/" {
			return "", ErrFinderPath
		}
		if kind == "shortcut" && (strings.TrimSpace(t.Alias) == "" || len([]rune(t.Alias)) > 255) {
			return "", ErrFinderPath
		}
		entry, e := jobEntry(u, t.FromSource, t.FromPath)
		if e != nil {
			return "", e
		}
		return jobIdentity(entry)
	case "trash", "rename", "move", "tag":
		need := "modify"
		if kind == "trash" {
			need = "delete"
		}
		if e := writeRights(u, t.FromSource, need); e != nil {
			return "", e
		}
		from, e := jobEntry(u, t.FromSource, t.FromPath)
		if e != nil {
			return "", e
		}
		if kind == "rename" || kind == "move" {
			if e = writeRights(u, t.ToSource, "modify"); e != nil {
				return "", e
			}
			to, e := jobEntry(u, t.ToSource, t.ToPath)
			if e != nil {
				return "", e
			}
			if within(from.real, to.real) {
				return "", ErrFinderPath
			}
			if kind == "rename" {
				if t.FromSource != t.ToSource || path.Dir(t.FromPath) != path.Dir(t.ToPath) {
					return "", ErrFinderPath
				}
				if e = vacant(to); e != nil {
					return "", e
				}
			}
		}
		if kind == "tag" && (strings.TrimSpace(t.Tag) == "" || len([]rune(t.Tag)) > 64) {
			return "", ErrFinderPath
		}
		return jobIdentity(from)
	case "restore", "purge", "empty":
		if _, e := uuid.Parse(t.TrashID); e != nil {
			return "", ErrFinderPath
		}
		entry, e := getTrash(t.TrashID)
		if e != nil {
			return "", e
		}
		if !entry.allowed(u) {
			return "", ErrFinderPermission
		}
		if entry.State != "trashed" {
			return "", sql.ErrNoRows
		}
		t.FromSource, t.FromPath, t.ToSource = entry.Source, entry.Path, entry.Source
		if kind == "restore" {
			if t.ToPath == "" {
				t.ToPath = entry.Path
			}
			if !jobPath(t.ToPath) {
				return "", ErrFinderPath
			}
			// Destination availability can change while a restore is queued. Authorize
			// the source here, then let the worker report a recoverable missing parent.
			return "", writeRights(u, entry.Source, "create")
		}
		return "", writeRights(u, entry.Source, "delete")
	case "reindex":
		if !u.Permissions.Admin || indexing.GetIndex(t.FromSource) == nil || (t.FromPath != "/" && !jobPath(t.FromPath)) {
			return "", ErrFinderPermission
		}
		return "", nil
	case "mkdir", "create", "upload", "archive", "extract":
		if e := writeRights(u, t.ToSource, "create"); e != nil {
			return "", e
		}
		if !jobPath(t.ToPath) || t.Size < 0 {
			return "", ErrFinderPath
		}
		if kind == "upload" { // The manifest can contain parent folders that will be published first.
			_, e := jobEntry(u, t.ToSource, t.ToPath)
			return "", e
		}
		if _, e := resolveFinderEntry(u, t.ToSource, t.ToPath, true); e != nil {
			return "", e
		}
		if kind == "archive" || kind == "extract" {
			rights, e := u.FilePermsForSourceName(t.FromSource)
			if e != nil || !rights.Download || !rights.View {
				return "", ErrFinderPermission
			}
			sources := t.Paths
			if kind == "extract" {
				sources = []string{t.FromPath}
			}
			if len(sources) == 0 {
				return "", ErrFinderPath
			}
			hash := sha256.New()
			for _, name := range sources {
				from, e := jobEntry(u, t.FromSource, name)
				if e != nil {
					return "", e
				}
				id, e := jobIdentity(from)
				if e != nil {
					return "", e
				}
				fmt.Fprintln(hash, id)
			}
			return fmt.Sprintf("%x", hash.Sum(nil)), nil
		}
		return "", nil
	default:
		return "", ErrFinderPath
	}
}
func vacant(e finderEntry) error {
	_, err := os.Lstat(e.real)
	if err == nil {
		return ErrFinderConflict
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
func snapshotTrash(u *users.User, source string) ([]CopyTarget, error) {
	rows, e := sqlDb.DB().Query("SELECT "+trashColumns+" FROM finder_trash WHERE owner=? AND state='trashed' AND (?='' OR source=?) ORDER BY id", fmt.Sprint(u.ID), source, source)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	items := []CopyTarget{}
	for rows.Next() {
		t, e := scanTrash(rows)
		if e != nil {
			return nil, e
		}
		if t.allowed(u) {
			if writeRights(u, t.Source, "delete") != nil {
				continue
			}
			items = append(items, CopyTarget{TrashID: t.ID})
		}
	}
	return items, rows.Err()
}
func undoTargets(u *users.User, id string) ([]CopyTarget, error) {
	j, e := getCopy(u.ID, id)
	if e != nil {
		return nil, e
	}
	if j.Kind != "trash" {
		return nil, ErrFinderPath
	}
	rows, e := sqlDb.DB().Query("SELECT t.id FROM finder_command_parts p JOIN finder_trash t ON p.trash_id=t.id WHERE p.job=? AND t.state='trashed' ORDER BY p.ordinal", id)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	items := []CopyTarget{}
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		items = append(items, CopyTarget{TrashID: id})
	}
	return items, rows.Err()
}
func createName(u *users.User, t CopyTarget) (string, error) {
	to, e := resolveFinderEntry(u, t.ToSource, t.ToPath, true)
	if e != nil {
		return "", e
	}
	base, ext := path.Base(t.ToPath), ""
	if !t.Directory {
		ext = path.Ext(base)
		base = strings.TrimSuffix(base, ext)
	}
	name := base + ext
	for n := 2; ; n++ {
		if _, e = os.Lstat(filepath.Join(filepath.Dir(to.real), name)); errors.Is(e, fs.ErrNotExist) {
			return path.Join(path.Dir(t.ToPath), name), nil
		} else if e != nil {
			return "", e
		}
		name = fmt.Sprintf("%s %d%s", base, n, ext)
	}
}
func CreateFinderJob(u *users.User, req FinderJobRequest) (CopyJob, error) {
	return CreateFinderJobContext(context.Background(), u, req)
}

func CreateFinderJobContext(ctx context.Context, u *users.User, req FinderJobRequest) (CopyJob, error) {
	if err := ensureFinderJobAuthority(); err != nil {
		return CopyJob{}, err
	}
	binding, err := finderJobBinding(u.ID, req.GrantRef)
	if err != nil {
		return CopyJob{}, err
	}
	a := finderJobAuthority{owner: u.ID, policy: req.ConflictPolicy, binding: binding}.withRef(req.GrantRef)

	if !finderJobValidPolicy(req.ConflictPolicy) {
		return CopyJob{}, ErrFinderPath
	}
	ctx, err = finderJobAuthorizationContext(ctx, a)
	if err != nil {
		return CopyJob{}, err
	}
	if req.Kind == "copy" {
		return createFinderCopy(ctx, u, req.RequestID, req.Items, req.GrantRef == "")
	}
	var zero CopyJob
	rid, e := uuid.Parse(req.RequestID)
	if e != nil {
		return zero, ErrFinderPath
	}
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("finder-copy/%d/%s", u.ID, rid))).String()
	if req.GrantRef != "" {
		req.RequestID = rid.String()
	}
	raw, e := json.Marshal(req)
	if e != nil {
		return zero, e
	}
	if req.ConflictPolicy != "" || req.ConfirmationID != "" {
		options, err := json.Marshal([]string{req.ConflictPolicy, req.ConfirmationID})
		if err != nil {
			return zero, err
		}
		raw = append(raw, options...)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	jobCreate.Lock()
	defer jobCreate.Unlock()
	var previous string
	e = sqlDb.DB().QueryRow("SELECT request_hash FROM finder_commands WHERE job=?", id).Scan(&previous)
	if e == nil {
		if previous != digest {
			return zero, ErrFinderRequest
		}
		j, err := getCopy(u.ID, id)
		if err == nil && req.GrantRef != "" {
			err = authorizeFinderJob(ctx, j, "control")
		}
		return j, err
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return zero, e
	}
	if prior, err := getCopy(u.ID, id); err == nil && prior.Kind == "copy" {
		return zero, ErrFinderRequest
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return zero, err
	}
	if req.Kind == "purge" && req.GrantRef != "" && req.ConfirmationID == "" {
		return zero, ErrFinderPurgeConfirmation
	}
	if (req.Kind == "purge" || req.Kind == "empty") && !req.Confirmed && req.GrantRef == "" {
		return zero, &JobFailure{400, "請先確認永久清理。"}
	}
	if len(req.Items) > 10000 {
		return zero, ErrFinderPath
	}
	e = nil
	items := append([]CopyTarget(nil), req.Items...)
	deferredUndo := false
	switch {
	case req.Kind == "empty":
		if req.Source != "" {
			if e = writeRights(u, req.Source, "delete"); e != nil {
				return zero, e
			}
		} else {
			permitted := false
			for name := range settings.Config.Server.NameToSource {
				if writeRights(u, name, "delete") == nil {
					permitted = true
					break
				}
			}
			if !permitted {
				return zero, ErrFinderPermission
			}
		}
		if len(items) > 0 {
			return zero, ErrFinderPath
		}
		items, e = snapshotTrash(u, req.Source)
	case req.UndoJob != "":
		if req.Kind != "restore" || len(items) > 0 {
			return zero, ErrFinderPath
		}
		prior, err := getCopy(u.ID, req.UndoJob)
		if err != nil {
			return zero, err
		}
		if prior.Kind != "trash" {
			return zero, ErrFinderPath
		}

		if a.ref != "" {
			for _, target := range prior.targets {
				target.ToSource, target.ToPath = target.FromSource, target.FromPath
				if err := authorizeFinderJobTarget(ctx, "restore", target); err != nil {
					return zero, err
				}
			}
		}
		deferredUndo = prior.State != "completed" && prior.State != "cancelled" && prior.State != "failed"
		if !deferredUndo {
			items, e = undoTargets(u, req.UndoJob)
		}
	case len(items) == 0:
		return zero, ErrFinderPath
	}
	if e != nil {
		return zero, e
	}
	guards := make([]string, len(items))
	seen := map[string]bool{}
	for i := range items {
		t := &items[i]
		if req.AutoName {
			if req.Kind != "mkdir" && req.Kind != "archive" && req.Kind != "extract" {
				return zero, ErrFinderPath
			}
			t.ToPath, e = createName(u, *t)
			if e != nil {
				return zero, e
			}
		}
		if req.ConflictPolicy != "" && (req.Kind == "archive" || req.Kind == "extract") {
			t.ConflictPolicy = req.ConflictPolicy
		}
		if a.ref != "" {
			if e = authorizeFinderJobSubmissionTarget(ctx, u, req.Kind, *t); e != nil {
				return zero, e
			}
		}
		guards[i], e = prepareJobItem(u, req.Kind, t)
		if e == nil && a.ref == "" && req.Kind == "restore" && len(items) == 1 && req.UndoJob == "" {
			var to finderEntry
			to, e = resolveFinderEntry(u, t.ToSource, t.ToPath, true)
			if e == nil {
				e = vacant(to)
			}
		}
		if e != nil {
			return zero, e
		}
		key := t.ToSource + "\x00" + t.ToPath
		switch req.Kind {
		case "trash", "pin", "unpin", "shortcut":
			key = t.FromSource + "\x00" + t.FromPath
		case "restore", "empty", "purge":
			key = t.TrashID
		case "tag":
			key = t.FromSource + "\x00" + t.FromPath + "\x00" + t.Tag
		}
		if seen[key] {
			return zero, ErrFinderConflict
		}
		seen[key] = true
	}
	var purgeSnapshot string
	if req.Kind == "purge" && req.GrantRef != "" {
		finderOps.Lock()
		defer finderOps.Unlock()
		guards, purgeSnapshot, e = finderPurgeGuards(ctx, u, items)
		if e != nil {
			return zero, e
		}
	}
	spec, e := json.Marshal(items)
	if e != nil {
		return zero, e
	}
	now := time.Now().UnixMilli()
	status := "queued"
	if req.Kind == "upload" {
		status = "waiting"
	}
	if deferredUndo {
		status = "waitingJob"
	} else if len(items) == 0 {
		status = "completed"
	}
	tx, e := sqlDb.DB().Begin()
	if e != nil {
		return zero, e
	}
	defer rollbackFinderTx(tx)
	if req.Kind == "purge" && req.GrantRef != "" {
		if e = consumeFinderPurgeConfirmation(tx, u.ID, req.ConfirmationID, purgeSnapshot); e != nil {
			return zero, e
		}
	}
	if req.Kind == "empty" && req.GrantRef != "" {
		return zero, ErrFinderPermission
	}
	if e = a.save(tx, id); e != nil {
		return zero, e
	}
	if _, e = tx.Exec("INSERT INTO finder_copies(id,owner,spec,state,known,total,created,updated) VALUES(?,?,?,?,1,?,?,?)", id, fmt.Sprint(u.ID), string(spec), status, len(items), now, now); e != nil {
		return zero, e
	}
	if _, e = tx.Exec("INSERT INTO finder_commands(job,kind,request_hash) VALUES(?,?,?)", id, req.Kind, digest); e != nil {
		return zero, e
	}
	if req.UndoJob != "" {
		if _, e = tx.Exec("INSERT INTO finder_job_dependencies(job,parent) VALUES(?,?)", id, req.UndoJob); e != nil {
			return zero, e
		}
	}
	for i, t := range items {
		tid := t.TrashID
		if req.Kind == "trash" {
			tid = uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("%s/trash/%d", id, i))).String()
		}
		if _, e = tx.Exec("INSERT INTO finder_copy_parts(job,ordinal,size) VALUES(?,?,?)", id, i, t.Size); e != nil {
			return zero, e
		}
		if _, e = tx.Exec("INSERT INTO finder_command_parts(job,ordinal,guard,trash_id,ready) VALUES(?,?,?,?,?)", id, i, guards[i], tid, req.Kind != "upload" || t.Directory || t.Size == 0); e != nil {
			return zero, e
		}
	}
	if e = tx.Commit(); e != nil {
		return zero, e
	}
	copyWorkers.Lock()
	defer copyWorkers.Unlock()
	if deferredUndo {
		scheduleFinderUndosLocked(req.UndoJob)
	}
	if status == "queued" || status == "waiting" && jobInputReady(id) {
		launchCopyLocked(u.ID, id)
	}
	return getCopy(u.ID, id)
}

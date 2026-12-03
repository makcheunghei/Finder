package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing"
	"github.com/gtsteffaniak/filebrowser/backend/internal/logger"
)

type CopyTarget struct {
	ArchiveFormat  string   `json:"archiveFormat,omitempty"`
	ConflictPolicy string   `json:"conflictPolicy,omitempty"`
	Alias          string   `json:"alias,omitempty"`
	TrashID        string   `json:"trashId,omitempty"`
	Paths          []string `json:"paths,omitempty"`
	Tag            string   `json:"tag,omitempty"`
	Enabled        bool     `json:"enabled,omitempty"`
	Size           int64    `json:"size,omitempty"`
	Directory      bool     `json:"directory,omitempty"`
	FromSource     string   `json:"fromSource"`
	FromPath       string   `json:"fromPath"`
	ToSource       string   `json:"toSource"`
	ToPath         string   `json:"toPath"`
}
type CopyJob struct {
	Conflict    *TransferConflict `json:"conflict,omitempty"`
	Skipped     int               `json:"skipped,omitempty"`
	Icon        string            `json:"icon"`
	RetrySource string            `json:"retrySource,omitempty"`
	Verb        string            `json:"verb"`
	Actions     []string          `json:"actions"`
	Received    int64             `json:"received,omitempty"`
	Expected    int64             `json:"expected,omitempty"`
	Kind        string            `json:"kind"`
	Code        int               `json:"code,omitempty"`
	Ordinal     int               `json:"ordinal,omitempty"`
	RetryPath   string            `json:"retryPath,omitempty"`
	Undoable    bool              `json:"undoable,omitempty"`
	ID          string            `json:"id"`
	State       string            `json:"state"`
	Destination string            `json:"destination"`
	Name        string            `json:"name"`
	Count       int               `json:"count"`
	Completed   int               `json:"completed"`
	Total       int64             `json:"total"`
	Copied      int64             `json:"copied"`
	Known       bool              `json:"known"`
	Current     string            `json:"current"`
	Reason      string            `json:"reason"`
	Restart     bool              `json:"restart"`
	Rate        float64           `json:"rate"`
	Created     int64             `json:"created"`
	Updated     int64             `json:"updated"`
	targets     []CopyTarget
}

var ErrCopyAction = errors.New("工作狀態已改變，請重新開啟複製進度")
var errCopyChanged = errors.New("來源內容或目的地已變更。可重新複製未完成的項目。")
var errCopyPartial = errors.New("已保存的部分與來源不符。可重新複製未完成的項目。")
var copyWorkers = struct {
	sync.Mutex
	service context.Context
	active  map[string]context.CancelFunc
	slots   chan struct{}
	running sync.WaitGroup
}{service: context.Background(), active: make(map[string]context.CancelFunc), slots: make(chan struct{}, 2)}

const jobSelect = `SELECT j.id,j.spec,j.state,j.total,j.copied,j.completed,j.known,j.current,j.reason,j.restart,j.rate,j.created,j.updated,
 COALESCE(c.kind,'copy'),COALESCE(c.code,0),COALESCE(c.ordinal,0),
 CASE WHEN c.kind='trash' THEN EXISTS(SELECT 1 FROM finder_command_parts p JOIN finder_trash t ON p.trash_id=t.id WHERE p.job=j.id AND t.state='trashed') ELSE 0 END,
 COALESCE((SELECT p.destination FROM finder_command_parts p WHERE c.kind='restore' AND p.job=j.id AND p.ordinal=c.ordinal),'')
, CASE WHEN c.kind='upload' THEN (SELECT COALESCE(SUM(received),0) FROM finder_command_parts p WHERE p.job=j.id) ELSE 0 END, CASE WHEN c.kind='upload' THEN (SELECT COALESCE(SUM(size),0) FROM finder_copy_parts p WHERE p.job=j.id) ELSE 0 END
, COALESCE((SELECT detail FROM finder_transfer_conflicts f WHERE f.job=j.id AND f.choice='' AND j.state='failed'),''),
 (SELECT COUNT(*) FROM finder_transfer_parts p WHERE p.job=j.id AND p.outcome='skipped')
 FROM finder_copies j LEFT JOIN finder_commands c ON c.job=j.id `

func scanCopy(row interface{ Scan(...any) error }) (CopyJob, error) {
	var j CopyJob
	var spec, conflict string
	err := row.Scan(&j.ID, &spec, &j.State, &j.Total, &j.Copied, &j.Completed, &j.Known, &j.Current, &j.Reason, &j.Restart, &j.Rate, &j.Created, &j.Updated, &j.Kind, &j.Code, &j.Ordinal, &j.Undoable, &j.RetryPath, &j.Received, &j.Expected, &conflict, &j.Skipped)
	if err != nil {
		return j, err
	}
	if err = json.Unmarshal([]byte(spec), &j.targets); err != nil {
		return j, err
	}
	if conflict != "" {
		if err = json.Unmarshal([]byte(conflict), &j.Conflict); err != nil {
			return j, err
		}
		j.Ordinal = j.Conflict.Ordinal
		j.Code = 409
	}
	j.Count = len(j.targets)
	if j.Count > 0 {
		first := j.targets[0]
		j.Name = path.Base(first.FromPath)
		folder := path.Dir(first.ToPath)
		j.Destination = path.Base(folder)
		if folder == "/" {
			j.Destination = first.ToSource
		}
		for _, t := range j.targets[1:] {
			if t.ToSource != first.ToSource || path.Dir(t.ToPath) != folder {
				j.Destination = "多個位置"
				break
			}
		}
	}
	if j.Kind == "restore" && j.RetryPath == "" && j.Ordinal >= 0 && j.Ordinal < len(j.targets) {
		j.RetryPath = j.targets[j.Ordinal].ToPath
	}
	if j.Count > 0 && (j.Name == "." || j.Name == "/") {
		j.Name = path.Base(j.targets[0].ToPath)
	}
	j.setControls()
	return j, nil
}
func getCopy(owner uint64, id string) (CopyJob, error) {
	return scanCopy(sqlDb.DB().QueryRow(jobSelect+"WHERE j.owner=? AND j.id=?", fmt.Sprint(owner), id))
}
func FinderCopies(owner uint64) ([]CopyJob, error) {
	return listFinderJobs(owner, true)
}
func FinderJobByID(owner uint64, id string) (CopyJob, error) { return getCopy(owner, id) }
func FinderJobs(owner uint64) ([]CopyJob, error)             { return listFinderJobs(owner, false) }
func listFinderJobs(owner uint64, copiesOnly bool) ([]CopyJob, error) {
	filter := ""
	if copiesOnly {
		filter = " AND c.job IS NULL"
	}
	rows, err := sqlDb.DB().Query(jobSelect+"WHERE j.owner=? AND j.hidden=0"+filter+" ORDER BY j.created DESC,j.id", fmt.Sprint(owner))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs := []CopyJob{}
	for rows.Next() {
		j, e := scanCopy(rows)
		if e != nil {
			return nil, e
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}
func checkCopyTarget(u *users.User, t CopyTarget) error {
	for _, p := range []string{t.FromPath, t.ToPath} {
		clean, err := utils.SanitizePath(p)
		if err != nil || !strings.HasPrefix(p, "/") || clean == "/" || path.Clean(p) != p || strings.ContainsRune(p, 0) {
			return ErrFinderPath
		}
	}
	from, err := u.FilePermsForSourceName(t.FromSource)
	if err != nil || !from.Download || !from.View {
		return ErrFinderPermission
	}
	to, err := u.FilePermsForSourceName(t.ToSource)
	idx := indexing.GetIndex(t.ToSource)
	if err != nil || !to.Create || idx == nil || idx.Config.ReadOnly {
		return ErrFinderPermission
	}
	if t.FromSource == t.ToSource && (t.FromPath == t.ToPath || strings.HasPrefix(t.ToPath, t.FromPath+"/")) {
		return ErrFinderPath
	}
	return nil
}
func CreateFinderCopy(u *users.User, requestID string, items []CopyTarget) (CopyJob, error) {
	if err := ensureFinderJobAuthority(); err != nil {
		return CopyJob{}, err
	}
	return createFinderCopy(context.Background(), u, requestID, items, false)
}
func createFinderCopy(ctx context.Context, u *users.User, requestID string, items []CopyTarget, duplicates bool) (CopyJob, error) {
	a := finderJobAuthorityFrom(ctx)
	parsed, err := uuid.Parse(requestID)
	if err != nil || len(items) == 0 || len(items) > 1000 {
		return CopyJob{}, ErrFinderPath
	}
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("finder-copy/%d/%s", u.ID, parsed))).String()
	spec, err := json.Marshal(items)
	if err != nil {
		return CopyJob{}, err
	}
	copyWorkers.Lock()
	defer copyWorkers.Unlock()
	current, err := getCopy(u.ID, id)
	if err == nil {
		if current.Kind != "copy" {
			return CopyJob{}, ErrFinderRequest
		}
		saved, _ := json.Marshal(current.targets)
		{
			var original string
			e := sqlDb.DB().QueryRow("SELECT input FROM finder_copy_intents WHERE job=?", id).Scan(&original)
			if e == nil {
				saved = []byte(original)
			} else if !errors.Is(e, sql.ErrNoRows) {
				return CopyJob{}, e
			}
		}
		if a.ref != "" {
			prior, e := loadFinderJobAuthority(u.ID, id)
			if e != nil {
				return CopyJob{}, e
			}
			if prior.policy != a.policy {
				return CopyJob{}, ErrFinderRequest
			}
			if e = authorizeFinderJob(ctx, current, "control"); e != nil {
				return CopyJob{}, e
			}
		}
		if string(saved) != string(spec) {
			return CopyJob{}, ErrFinderRequest
		}
		return current, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return CopyJob{}, err
	}
	original := string(spec)
	if duplicates {
		items = append([]CopyTarget(nil), items...)
		for i, t := range items {
			if t.FromSource == t.ToSource && t.FromPath == t.ToPath {
				from, e := jobEntry(u, t.FromSource, t.FromPath)
				if e != nil {
					return CopyJob{}, e
				}
				fi, e := os.Lstat(from.real)
				if e != nil {
					return CopyJob{}, e
				}
				name := path.Base(t.FromPath)
				ext := ""
				if !fi.IsDir() && strings.LastIndex(name, ".") > 0 {
					ext = path.Ext(name)
				}
				t.ToPath = path.Join(path.Dir(t.FromPath), strings.TrimSuffix(name, ext)+"的副本"+ext)
				t.Directory = fi.IsDir()
				t.ToPath, e = createName(u, t)
				if e != nil {
					return CopyJob{}, e
				}
				items[i] = t
			}
		}
		spec, err = json.Marshal(items)
		if err != nil {
			return CopyJob{}, err
		}
	}
	seen := make(map[[2]string]bool)
	for _, t := range items {
		if err = authorizeFinderJobSubmissionTarget(ctx, u, "copy", t); err != nil {
			return CopyJob{}, err
		}
		if targetErr := checkCopyTarget(u, t); targetErr != nil {
			return CopyJob{}, targetErr
		}
		key := [2]string{t.ToSource, t.ToPath}
		if seen[key] {
			return CopyJob{}, ErrFinderConflict
		}
		seen[key] = true
	}
	now := time.Now().UnixMilli()
	tx, err := sqlDb.DB().Begin()
	if err != nil {
		return CopyJob{}, err
	}
	defer rollbackFinderTx(tx)
	if err = a.save(tx, id); err != nil {
		return CopyJob{}, err
	}
	if _, err = tx.Exec("INSERT INTO finder_copies(id,owner,spec,state,created,updated) VALUES(?,?,?,'queued',?,?)", id, fmt.Sprint(u.ID), string(spec), now, now); err != nil {
		return CopyJob{}, err
	}
	if duplicates || a.ref != "" {
		if _, err = tx.Exec("INSERT INTO finder_copy_intents(job,input) VALUES(?,?)", id, original); err != nil {
			return CopyJob{}, err
		}
	}
	for i := range items {
		if _, err = tx.Exec("INSERT INTO finder_copy_parts(job,ordinal) VALUES(?,?)", id, i); err != nil {
			return CopyJob{}, err
		}
	}
	if err = tx.Commit(); err != nil {
		return CopyJob{}, err
	}
	launchCopyLocked(u.ID, id)
	return getCopy(u.ID, id)
}
func setCopyState(id, state, reason string, restart bool) error {
	_, err := sqlDb.DB().Exec("UPDATE finder_copies SET state=?,reason=?,restart=?,rate=0,updated=? WHERE id=?", state, reason, restart, time.Now().UnixMilli(), id)
	return err
}
func ControlFinderCopy(owner uint64, id, action string) (CopyJob, error) {
	return ControlFinderMCPJob(context.Background(), owner, "", id, action)
}

func ControlFinderMCPJob(ctx context.Context, owner uint64, ref, id, action string) (CopyJob, error) {
	var prior, nextAuthority finderJobAuthority
	activate := action == "resume" || action == "restart"
	if activate {
		var err error
		ctx, prior, nextAuthority, err = finderJobControlAuthority(ctx, owner, id, ref)
		if err != nil {
			return CopyJob{}, err
		}
	}
	copyWorkers.Lock()
	defer copyWorkers.Unlock()
	j, err := getCopy(owner, id)
	if err != nil {
		return j, err
	}
	if activate && nextAuthority.ref != "" {
		if err := validateFinderJobControlAuthority(ctx, owner, j, prior, nextAuthority); err != nil {
			return j, err
		}
	}
	var next string
	switch action {
	case "pause":
		switch j.State {
		case "paused", "pausing":
			return j, nil
		case "queued", "preparing", "running", "waiting":
			next = "pausing"
		default:
			return j, ErrCopyAction
		}
	case "resume", "restart":
		if j.State == "failed" && !j.canResumeFailure() {
			return j, ErrCopyAction
		}
		if action == "restart" && j.State == "restarting" {
			return j, nil
		}
		switch j.State {
		case "queued", "preparing", "running":
			return j, nil
		case "paused", "failed", "waiting":
		default:
			return j, ErrCopyAction
		}
		if action == "resume" && j.Kind == "upload" && !jobInputReady(id) {
			if e := setCopyState(id, "waiting", "", false); e != nil {
				return j, e
			}
			return getCopy(owner, id)
		}
		if action == "restart" && !j.Restart || action == "resume" && j.Restart {
			return j, ErrCopyAction
		}
		next = "queued"
		if action == "restart" {
			next = "restarting"
		}
	case "cancel":
		if j.State == "cancelled" || j.State == "cancelling" {
			return j, nil
		}
		if j.State == "completed" {
			return j, ErrCopyAction
		}
		next = "cancelling"
	case "dismiss":
		if j.State != "completed" && j.State != "cancelled" {
			return j, ErrCopyAction
		}
		_, err = sqlDb.DB().Exec("UPDATE finder_copies SET hidden=1 WHERE owner=? AND id=?", fmt.Sprint(owner), id)
		return j, err
	default:
		return j, ErrFinderPath
	}
	if activate && nextAuthority.ref != "" {
		tx, err := sqlDb.DB().Begin()
		if err != nil {
			return j, err
		}
		defer rollbackFinderTx(tx)
		if err = nextAuthority.save(tx, id); err != nil {
			return j, err
		}
		if _, err = tx.Exec("UPDATE finder_copies SET state=?,reason='',restart=0,rate=0,updated=? WHERE id=?", next, time.Now().UnixMilli(), id); err != nil {
			return j, err
		}
		if err = tx.Commit(); err != nil {
			return j, err
		}
	} else if err = setCopyState(id, next, "", false); err != nil {
		return j, err
	}
	if cancel := copyWorkers.active[id]; cancel != nil {
		if next == "pausing" || next == "cancelling" {
			cancel()
		}
	} else {
		launchCopyLocked(owner, id)
	}
	return getCopy(owner, id)
}

// A client disconnect never owns the worker. On process restart keep the checkpoint and
// show an explicit resume action. Finish interrupted cancellations automatically.
func StartFinderJobs(service context.Context, executor JobExecutor) error {
	if err := ensureFinderJobAuthority(); err != nil {
		return err
	}
	if err := ensureFinderPurgeConfirmations(); err != nil {
		return err
	}
	runFileCommand = executor
	copyWorkers.Lock()
	defer copyWorkers.Unlock()
	copyWorkers.service = service
	defer scheduleFinderUndosLocked("")
	if _, e := sqlDb.DB().Exec("UPDATE finder_copies SET state=\x27paused\x27,reason=\x27上傳資料已接收，可繼續交付。\x27 WHERE state=\x27waiting\x27 AND NOT EXISTS (SELECT 1 FROM finder_command_parts p WHERE p.job=finder_copies.id AND p.ready=0)"); e != nil {
		return e
	}
	_, err := sqlDb.DB().Exec("UPDATE finder_copies SET state='paused',rate=0,reason='服務已重新啟動，可從已保存位置繼續。' WHERE state IN ('running','queued','preparing','pausing')")
	if err != nil {
		return err
	}
	rows, err := sqlDb.DB().Query("SELECT owner,id FROM finder_copies WHERE state IN ('cancelling','restarting')")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var owner uint64
		var id string
		if err := rows.Scan(&owner, &id); err != nil {
			return err
		}
		launchCopyLocked(owner, id)
	}
	return rows.Err()
}

// DrainFinderJobs waits for workers to persist their checkpoints after the
// service context is cancelled and job submission has stopped.
func DrainFinderJobs(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		// Serialize with a worker launch that began just before cancellation.
		copyWorkers.Lock()
		copyWorkers.Unlock()
		copyWorkers.running.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func scheduleFinderUndosLocked(parent string) {
	if copyWorkers.service.Err() != nil {
		return
	}
	copyWorkers.running.Add(1)
	go func() {
		defer copyWorkers.running.Done()
		wakeFinderUndos(parent)
	}()
}

func launchCopyLocked(owner uint64, id string) {
	if copyWorkers.active[id] != nil || copyWorkers.service.Err() != nil {
		return
	}
	ctx, cancel := context.WithCancel(copyWorkers.service)
	copyWorkers.active[id] = cancel
	copyWorkers.running.Add(1)
	go func() {
		defer copyWorkers.running.Done()
		var workErr error
		select {
		case copyWorkers.slots <- struct{}{}:
			job, e := getCopy(owner, id)
			var a finderJobAuthority
			if e == nil {
				a, e = loadFinderJobAuthority(owner, id)
			}
			switch {
			case e != nil:
				workErr = e
			default:
				ctx = a.context(ctx)
				for {
					ctx, workErr = RefreshFinderJobAuthorization(ctx)
					if workErr != nil && job.State != "cancelling" && job.State != "pausing" {
						break
					}
					if job.Kind == "copy" {
						workErr = executeCopy(ctx, owner, id)
					} else {
						workErr = executeCommand(ctx, owner, job)
					}
					if !errors.Is(workErr, errTransferExpanded) {
						break
					}
					job, workErr = getCopy(owner, id)
					if workErr != nil {
						break
					}
				}
			}
			<-copyWorkers.slots
		case <-ctx.Done():
			workErr = ctx.Err()
		}
		copyWorkers.Lock()
		defer copyWorkers.Unlock()
		cancel()
		defer delete(copyWorkers.active, id)
		j, err := getCopy(owner, id)
		if err != nil {
			logger.Errorf("copy state %s: %v", id, err)
			return
		}
		next, reason, restart := "completed", "", false
		switch {
		case j.Completed == j.Count && j.Count > 0 && workErr == nil:
			next = "completed"
		case j.State == "cancelling":
			copyWorkers.Unlock()
			e := restoreUnpublishedReplacement(owner, j)
			if e == nil && j.Kind == "copy" {
				e = cleanCopyParts(owner, j, false)
			} else if e == nil {
				e = cleanCommandStage(j)
			}
			copyWorkers.Lock()
			if e != nil {
				next, reason = "failed", copyReason(e)
			} else {
				next = "cancelled"
			}
		case j.State == "pausing" || errors.Is(workErr, context.Canceled):
			next = "paused"
		case workErr != nil:
			if j.Kind == "copy" {
				next, reason, restart = "failed", copyReason(workErr), errors.Is(workErr, errCopyChanged) || errors.Is(workErr, errCopyPartial)
			} else if errors.Is(workErr, errJobInput) {
				next = "waiting"
			} else {
				code, msg := jobError(workErr)
				next, reason = "failed", msg
				if _, e := sqlDb.DB().Exec("UPDATE finder_commands SET code=? WHERE job=?", code, id); e != nil {
					logger.Errorf("job error receipt: %v", e)
				}
			}
		}
		if next == "failed" && !errors.Is(workErr, ErrFinderConflict) {
			if _, e := sqlDb.DB().Exec("DELETE FROM finder_transfer_conflicts WHERE job=? AND choice=''", id); e != nil {
				logger.Errorf("conflict receipt: %v", e)
			}
		}
		if j.Kind == "trash" {
			defer scheduleFinderUndosLocked(id)
		}
		if err := setCopyState(id, next, reason, restart); err != nil {
			logger.Errorf("copy state %s: %v", id, err)
		}
	}()
}

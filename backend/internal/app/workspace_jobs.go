package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"finder.local/backend/internal/policy"
)

const workspaceJobPageSize = 100

type workspaceJob struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"`
	State       string   `json:"state"`
	Destination string   `json:"destination"`
	Name        string   `json:"name"`
	Icon        string   `json:"icon"`
	Verb        string   `json:"verb"`
	Actions     []string `json:"actions"`
	Count       int64    `json:"count"`
	Completed   int64    `json:"completed"`
	Total       int64    `json:"total"`
	Copied      int64    `json:"copied"`
	Known       bool     `json:"known"`
	Current     string   `json:"current"`
	Reason      string   `json:"reason"`
	Restart     bool     `json:"restart"`
	Rate        float64  `json:"rate"`
	Created     int64    `json:"created"`
	Updated     int64    `json:"updated"`
	workspaceJobDetails
	Items []workspaceJobTarget `json:"items,omitempty"`

	source string
	path   string
}

type workspaceJobDetails struct {
	RetrySource string                `json:"retrySource,omitempty"`
	RetryPath   string                `json:"retryPath,omitempty"`
	Received    *int64                `json:"received,omitempty"`
	Expected    *int64                `json:"expected,omitempty"`
	Skipped     *int64                `json:"skipped,omitempty"`
	Code        *int64                `json:"code,omitempty"`
	Ordinal     *int64                `json:"ordinal,omitempty"`
	Undoable    *bool                 `json:"undoable,omitempty"`
	Conflict    *workspaceJobConflict `json:"conflict,omitempty"`
}

type workspaceJobConflict struct {
	Token      string   `json:"token"`
	Ordinal    int64    `json:"ordinal"`
	Path       string   `json:"path"`
	Source     string   `json:"source"`
	TargetKind string   `json:"targetKind"`
	Choices    []string `json:"choices"`
}

type workspaceJobTarget struct {
	FromSource string `json:"fromSource,omitempty"`
	FromPath   string `json:"fromPath,omitempty"`
	ToSource   string `json:"toSource,omitempty"`
	ToPath     string `json:"toPath,omitempty"`
	workspaceJobTargetOptions
}

type workspaceJobTargetOptions struct {
	ArchiveFormat     string   `json:"archiveFormat,omitempty"`
	ExistingDirectory bool     `json:"existingDirectory,omitempty"`
	ConflictPolicy    string   `json:"conflictPolicy,omitempty"`
	Alias             string   `json:"alias,omitempty"`
	TrashID           string   `json:"trashId,omitempty"`
	Tag               string   `json:"tag,omitempty"`
	Paths             []string `json:"paths,omitempty"`
	Enabled           *bool    `json:"enabled,omitempty"`
	Size              *int64   `json:"size,omitempty"`
	Directory         *bool    `json:"directory,omitempty"`
}

type workspaceJobItem struct {
	Ordinal  int64  `json:"ordinal"`
	Source   string `json:"source"`
	Path     string `json:"path"`
	State    string `json:"state"`
	ToSource string `json:"toSource,omitempty"`
	ToPath   string `json:"toPath,omitempty"`
}

type workspaceItemRow struct {
	ordinal int64
	state   string
	workspaceJobTarget
}

const workspaceJobColumns = `id,kind,state,source_name,path,destination,name,icon,verb,actions,count,
	completed,total,copied,known,current,reason,restart,rate,created,updated,details`

func scanWorkspaceJob(row rowScanner) (workspaceJob, error) {
	var j workspaceJob
	var actions, details string
	if err := row.Scan(&j.ID, &j.Kind, &j.State, &j.source, &j.path, &j.Destination, &j.Name, &j.Icon, &j.Verb, &actions,
		&j.Count, &j.Completed, &j.Total, &j.Copied, &j.Known, &j.Current, &j.Reason, &j.Restart, &j.Rate, &j.Created, &j.Updated, &details); err != nil {
		return j, err
	}
	if err := json.Unmarshal([]byte(actions), &j.Actions); err != nil {
		return j, fmt.Errorf("job %s actions: %w", j.ID, err)
	}
	if err := json.Unmarshal([]byte(details), &j.workspaceJobDetails); err != nil {
		return j, fmt.Errorf("job %s details: %w", j.ID, err)
	}
	return j, nil
}

func (j *workspaceJob) resolvePaths(acl *policy.Snapshot) error {
	if _, err := workspaceClientPath(acl, j.source, j.path); err != nil {
		return err
	}
	var err error
	if j.Destination != "" {
		j.Destination, err = workspaceClientPath(acl, j.source, j.Destination)
		if err != nil {
			return err
		}
	}
	if j.RetrySource != "" || j.RetryPath != "" {
		j.RetryPath, err = workspaceClientPath(acl, j.RetrySource, j.RetryPath)
		if err != nil {
			return err
		}
	}
	if j.Conflict != nil {
		j.Conflict.Path, err = workspaceClientPath(acl, j.Conflict.Source, j.Conflict.Path)
	}
	return err
}

func (t *workspaceJobTarget) resolvePaths(acl *policy.Snapshot) error {
	var err error
	if t.FromSource != "" {
		t.FromPath, err = workspaceClientPath(acl, t.FromSource, t.FromPath)
		if err != nil {
			return err
		}
	}
	if t.ToSource != "" {
		t.ToPath, err = workspaceClientPath(acl, t.ToSource, t.ToPath)
		if err != nil {
			return err
		}
	}
	for i, original := range t.Paths {
		t.Paths[i], err = workspaceClientPath(acl, t.FromSource, original)
		if err != nil {
			return err
		}
	}
	return nil
}

func loadWorkspaceJobItems(ctx context.Context, tx *sql.Tx, acl *policy.Snapshot, id string) ([]workspaceItemRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT ordinal,state,from_source,from_path,to_source,to_path,target
		FROM finder_job_items WHERE job_id = ? ORDER BY ordinal`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []workspaceItemRow
	for rows.Next() {
		var t workspaceItemRow
		var options string
		if err := rows.Scan(&t.ordinal, &t.state, &t.FromSource, &t.FromPath, &t.ToSource, &t.ToPath, &options); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(options), &t.workspaceJobTargetOptions); err != nil {
			return nil, err
		}
		if err := t.resolvePaths(acl); err != nil {
			return nil, err
		}
		items = append(items, t)
	}
	return items, rows.Err()
}

func (j *workspaceJob) setTargets(items []workspaceItemRow) {
	for _, t := range items {
		j.Items = append(j.Items, t.workspaceJobTarget)
	}
}

func (a *App) workspaceJobs(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	jobs, err := a.listWorkspaceJobs(r.Context(), s.User.Principal)
	if err != nil {
		a.failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, jobs)
}

func (a *App) listWorkspaceJobs(ctx context.Context, who policy.Principal) ([]workspaceJob, error) {
	acl, err := a.policy.Snapshot(ctx, who)
	if err != nil {
		return nil, err
	}
	tx, err := a.db.Reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT `+workspaceJobColumns+`
		FROM finder_jobs WHERE user_id = ? AND dismissed = 0 ORDER BY updated DESC, id DESC`, who.UserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs := make([]workspaceJob, 0)
	for rows.Next() {
		j, err := scanWorkspaceJob(rows)
		if err != nil {
			return nil, err
		}
		if err := j.resolvePaths(acl); err == nil {
			jobs = append(jobs, j)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	visible := jobs[:0]
	for _, job := range jobs {
		items, err := loadWorkspaceJobItems(ctx, tx, acl, job.ID)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		job.setTargets(items)
		visible = append(visible, job)
	}
	return visible, nil
}

// Authorize every path before returning a job or a page of child records.
// The job, its items and receipts are read in one SQLite snapshot.
func (a *App) readWorkspaceJob(w http.ResponseWriter, r *http.Request, who policy.Principal,
	read func(*sql.Tx, workspaceJob, []workspaceItemRow) (any, error)) {
	ctx := r.Context()
	acl, err := a.policy.Snapshot(ctx, who)
	if err != nil {
		a.failure(w, err)
		return
	}
	tx, err := a.db.Reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		a.failure(w, err)
		return
	}
	defer tx.Rollback()
	job, err := scanWorkspaceJob(tx.QueryRowContext(ctx, `SELECT `+workspaceJobColumns+`
		FROM finder_jobs WHERE id = ? AND user_id = ?`, r.PathValue("id"), who.UserID))
	if errors.Is(err, sql.ErrNoRows) {
		err = errNotFound
	}
	if err == nil {
		err = job.resolvePaths(acl)
	}
	if err != nil {
		a.failure(w, err)
		return
	}
	items, err := loadWorkspaceJobItems(ctx, tx, acl, job.ID)
	if err != nil {
		a.failure(w, err)
		return
	}
	data, err := read(tx, job, items)
	if err != nil {
		a.failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, data)
}

func (a *App) workspaceJobDetail(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	a.readWorkspaceJob(w, r, s.User.Principal, func(_ *sql.Tx, job workspaceJob, items []workspaceItemRow) (any, error) {
		job.setTargets(items)
		return job, nil
	})
}

func (a *App) workspaceJobItems(w http.ResponseWriter, r *http.Request) {
	s, ok := a.requireSession(w, r)
	if !ok {
		return
	}
	var first int64
	if value := r.URL.Query().Get("first"); value != "" {
		var err error
		first, err = strconv.ParseInt(value, 10, 64)
		if err != nil || first < 0 {
			fail(w, http.StatusBadRequest, "invalid first item ordinal")
			return
		}
	}
	a.readWorkspaceJob(w, r, s.User.Principal, func(_ *sql.Tx, _ workspaceJob, items []workspaceItemRow) (any, error) {
		page := struct {
			Items []workspaceJobItem `json:"items"`
			Next  *int64             `json:"next"`
		}{Items: make([]workspaceJobItem, 0)}
		for _, t := range items {
			if t.ordinal < first {
				continue
			}
			if len(page.Items) == workspaceJobPageSize {
				page.Next = &t.ordinal
				break
			}
			source, path := t.FromSource, t.FromPath
			if source == "" {
				source, path = t.ToSource, t.ToPath
			}
			page.Items = append(page.Items, workspaceJobItem{t.ordinal, source, path, t.state, t.ToSource, t.ToPath})
		}
		return page, nil
	})
}

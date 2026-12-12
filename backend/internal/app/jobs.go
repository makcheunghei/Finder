package app

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path"
	"strings"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
)

func (a *App) initJobs(_ context.Context) error {
	a.jobEngine = jobs.New(jobs.Config{
		DB: a.db, Database: a.cfg.Database, Now: a.clock, Log: a.log,
		Run: a.executeJob, Actor: a.jobActor, Authorize: a.authorizeJobPath,
		Cancel: a.cancelJobPrivate, Lock: a.lockJobTask,
	})
	return nil
}

func (a *App) startJobs(ctx context.Context) error {
	// An identity-only instance has no job targets or filesystem journals.
	if len(a.sources) == 0 {
		return nil
	}
	return a.jobEngine.Start(ctx)
}

func (a *App) closeJobs() error {
	if a.jobEngine != nil {
		return a.jobEngine.Close()
	}
	return nil
}

func (a *App) wakeJobs() { a.jobEngine.Wake() }

func (a *App) mountJobs(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/finder/jobs", a.submitJob)
	mux.HandleFunc("POST /api/finder/jobs/{id}/{action}", a.controlJob)
	a.mountUpload(mux)
}

func (a *App) jobActor(ctx context.Context, owner string) (policy.Principal, error) {
	u, err := scanUser(a.db.Reader.QueryRowContext(ctx, "SELECT "+userColumns+` FROM users u WHERE id=?`, owner))
	if errors.Is(err, sql.ErrNoRows) {
		err = errUnauthorized
	}
	return u.Principal, err
}

func (a *App) authorizeJobPath(ctx context.Context, owner, source, canonical string, action policy.Action) error {
	who, err := a.jobActor(ctx, owner)
	if err != nil {
		return err
	}
	acl, err := a.policy.Snapshot(ctx, who)
	if err != nil {
		return err
	}
	if !jobPathAllowed(acl, source, canonical, action) {
		return errForbidden
	}
	return nil
}

func jobPathAllowed(acl *policy.Snapshot, source, canonical string, action policy.Action) bool {
	if action == 0 || acl.Rights(source, canonical)&action != action {
		return false
	}
	// Retain the source scope root itself. All mutations operate below it.
	if action&policy.Delete != 0 {
		client, err := acl.ClientPath(source, canonical)
		return err == nil && client != "/"
	}
	return true
}

func (a *App) executeJob(ctx context.Context, task jobs.Task) (jobs.Result, error) {
	var err error
	task, err = a.wrapMCPJob(ctx, task)
	if err != nil {
		return jobs.Result{}, err
	}
	if !task.Recovering && task.Undo == nil && !task.Canceling {
		acl, err := a.policy.Snapshot(ctx, task.Actor)
		if err != nil {
			return jobs.Result{}, err
		}
		if err := validateCanonicalJobItem(acl, task.Kind, task.Item); err != nil {
			return jobs.Result{}, &jobs.Failure{Code: http.StatusForbidden, Reason: "job path access was revoked"}
		}
	}
	switch task.Kind {
	case "copy", "move", "rename":
		return a.executeTransfer(ctx, task)
	case "trash", "restore":
		return a.executeTrash(ctx, task)
	case "archive", "extract":
		return a.executeArchive(ctx, task)
	case "purge", "empty":
		return a.executePurge(ctx, task)
	case "reindex":
		return a.executeReindex(ctx, task)
	case "mkdir", "create", "upload", "tag", "pin", "unpin", "shortcut":
		return a.executeMutation(ctx, task)
	default:
		return jobs.Result{}, &jobs.Failure{Code: http.StatusUnprocessableEntity, Reason: "unsupported job kind"}
	}
}

func (a *App) cancelJobPrivate(ctx context.Context, id, kind string) error {
	switch kind {
	case "upload", "mkdir", "create":
		defer a.lockInputJob(id)()
		if err := a.guardMCPJobCancellation(ctx, id); err != nil {
			return err
		}
		return a.cancelUpload(ctx, id)
	default:
		return nil
	}
}

func jobRights(kind string, item jobs.Item) (from, to policy.Action) {
	switch kind {
	case "copy":
		return policy.View | policy.Download, policy.View | policy.Create
	case "move", "rename":
		from = policy.View | policy.Delete
		if item.ToSource != item.FromSource {
			from |= policy.Download
		}
		return from, policy.View | policy.Create
	case "trash", "purge", "empty":
		return policy.View | policy.Delete, 0
	case "restore":
		return policy.View, policy.View | policy.Create
	case "tag":
		return policy.View | policy.Modify, 0
	case "pin", "unpin", "shortcut", "reindex":
		return policy.View, 0
	case "mkdir", "create", "upload":
		return 0, policy.View | policy.Create
	default:
		return 0, 0
	}
}

func validateCanonicalJobItem(acl *policy.Snapshot, kind string, item jobs.Item) error {
	if kind == "archive" || kind == "extract" {
		return validateCanonicalArchiveJobItem(acl, kind, item)
	}
	from, to := jobRights(kind, item)
	if from != 0 && !jobPathAllowed(acl, item.FromSource, item.FromPath, from) {
		return errForbidden
	}
	if to != 0 && (!jobPathAllowed(acl, item.ToSource, item.ToPath, to) ||
		acl.Rights(item.ToSource, path.Dir(item.ToPath))&policy.View == 0) {
		return errForbidden
	}
	if to != 0 {
		if client, err := acl.ClientPath(item.ToSource, item.ToPath); err != nil || client == "/" {
			return errForbidden
		}
	}
	if kind == "rename" && (item.FromSource != item.ToSource || path.Dir(item.FromPath) != path.Dir(item.ToPath)) {
		return errJobInput
	}
	if item.FromSource != "" && item.FromSource == item.ToSource && (kind == "copy" || kind == "move" || kind == "rename") &&
		(strings.HasPrefix(item.ToPath, strings.TrimSuffix(item.FromPath, "/")+"/") && item.FromPath != item.ToPath ||
			kind != "copy" && item.FromPath == item.ToPath) {
		return errJobInput
	}
	return nil
}

var (
	errJobInput   = errors.New("invalid job request")
	errJobState   = errors.New("job state changed or action unavailable")
	errJobKind    = errors.New("unsupported job kind")
	errJobPayload = errors.New("requestId already belongs to a different payload")
)

func jobKindSupported(kind string) bool {
	_, found := labelsByJobKind[kind]
	return found
}

func (a *App) jobFailure(w http.ResponseWriter, err error) {
	var f *jobs.Failure
	switch {
	case errors.Is(err, errJobInput), errors.Is(err, policy.ErrInvalidPath):
		fail(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, errJobState), errors.Is(err, errJobPayload), errors.Is(err, jobs.ErrConflictToken):
		fail(w, http.StatusConflict, err.Error())
	case errors.Is(err, errJobKind):
		fail(w, http.StatusUnprocessableEntity, err.Error())
	case errors.As(err, &f) && f.Code >= 400 && f.Code < 600:
		fail(w, f.Code, f.Reason)
	default:
		a.failure(w, err)
	}
}

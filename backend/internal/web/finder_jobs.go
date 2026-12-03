package web

import (
	"context"
	"errors"
	"github.com/gtsteffaniak/filebrowser/backend/internal/adapters/fs/files"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing"
)

func jobReply(w http.ResponseWriter, r *http.Request, v any, e error, status int) (int, error) {
	w.Header().Set("Cache-Control", "private, no-store")
	if e != nil {
		if errors.Is(e, state.ErrCopyAction) {
			return 409, errors.New("工作狀態已改變，請重新讀取。")
		}
		code, msg := state.FinderJobError(e)
		return code, errors.New(msg)
	}
	return RenderJSON(w, r, v, status)
}
func finderJobList(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	jobs, e := state.FinderJobs(d.User.ID)
	return jobReply(w, r, jobs, e, 200)
}
func finderJobGet(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	j, e := state.FinderJobByID(d.User.ID, r.PathValue("id"))
	return jobReply(w, r, j, e, 200)
}
func finderJobCreate(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	// Another browser tab can switch the cookie account during a drag or file picker.
	if r.Header.Get("X-Finder-Username") != "" && !finderAccountMatches(r, d.User.Username) {
		return http.StatusConflict, errors.New("使用中的帳戶已更改，請重新選取檔案。")
	}
	var req state.FinderJobRequest
	if e := finderBody(w, r, &req); e != nil {
		return 400, e
	}
	j, e := state.CreateFinderJob(d.User, req)
	return jobReply(w, r, struct {
		state.CopyJob
		Items []state.CopyTarget `json:"items,omitempty"`
	}{j, state.JobTargets(j)}, e, 202)
}
func finderJobControl(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	id, action := r.PathValue("id"), r.PathValue("action")
	var j state.CopyJob
	var e error
	if action == "undo" {
		var req struct {
			RequestID string `json:"requestId"`
		}
		if e = finderBody(w, r, &req); e != nil {
			return 400, e
		}
		j, e = state.CreateFinderJob(d.User, state.FinderJobRequest{RequestID: req.RequestID, Kind: "restore", UndoJob: id})
	} else if action == "resolve" {
		var req state.TransferResolution
		if e = finderBody(w, r, &req); e != nil {
			return 400, e
		}
		j, e = state.ResolveFinderConflict(d.User, id, req)
	} else if action == "retarget" {
		var target struct {
			Ordinal     int    `json:"ordinal"`
			Destination string `json:"destination"`
		}
		if e = finderBody(w, r, &target); e != nil {
			return 400, e
		}
		j, e = state.RetargetFinderJob(d.User, id, target.Ordinal, target.Destination)
	} else {
		j, e = state.ControlFinderCopy(d.User.ID, id, action)
	}
	return jobReply(w, r, j, e, 200)
}
func finderJobInputs(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	items, e := state.JobInputManifest(d.User, r.PathValue("id"), r.URL.Query().Get("verify") == "true")
	return jobReply(w, r, items, e, 200)
}
func finderJobUpload(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	i, e := strconv.Atoi(r.PathValue("ordinal"))
	if e != nil {
		return 400, e
	}
	offset, e := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if e != nil {
		return 400, e
	}
	value, e := state.ReceiveJobInput(d.User, r.PathValue("id"), i, offset, r.ContentLength, r.Body)
	return jobReply(w, r, value, e, 200)
}

// The job runner supplies a fresh principal and private output. Existing move,
// access-rule, archive-encoding and extraction code serves both API versions.
func ExecuteFinderFileJob(ctx context.Context, u *users.User, kind string, t state.CopyTarget, stage, session string) error {
	d := &Context{User: u, Ctx: ctx}
	if kind == "recoverMove" {
		from, to := indexing.GetIndex(t.FromSource), indexing.GetIndex(t.ToSource)
		if from == nil || to == nil {
			return state.ErrFinderPermission
		}
		a, e := u.GetScopeForSourceName(t.FromSource)
		if e != nil {
			return state.ErrFinderPermission
		}
		b, e := u.GetScopeForSourceName(t.ToSource)
		if e != nil {
			return state.ErrFinderPermission
		}
		src, dst := utils.JoinScopedIndexPath(a, t.FromPath), utils.JoinScopedIndexPath(b, t.ToPath)
		original, e := from.GetRealPathForRemoval(a, src)
		if e != nil {
			return e
		}
		target, e := to.GetRealPathForRemoval(b, dst)
		if e != nil {
			return e
		}
		fi, e := os.Lstat(target)
		if e != nil {
			return e
		}
		reconcileSharesAfterMove(fi.IsDir(), t.FromSource, t.ToSource, original, target)
		if e = state.RelocateFinderMarks(from.Path, src, to.Path, dst); e != nil {
			return e
		}
		if e = commitCopyMoveQuota(session); e != nil {
			return e
		}
		indexing.ClearRealPathCaches()
		if !from.Config.ResolvedRules.IndexingDisabled {
			_ = files.RefreshIndex(t.FromSource, filepath.Dir(original), true, false)
		}
		if !to.Config.ResolvedRules.IndexingDisabled {
			_ = files.RefreshIndex(t.ToSource, filepath.Dir(target), true, fi.IsDir())
		}
		return nil
	}
	if kind == "move" || kind == "rename" {
		// The activity recorder uses request metadata. No HTTP call is made.
		r, _ := http.NewRequestWithContext(ctx, http.MethodPost, "/api/finder/jobs", nil)
		result, _ := performMoveCopy(r, d, MoveCopyRequest{Action: kind, Items: []MoveCopyItem{{FromSource: t.FromSource, FromPath: t.FromPath, ToSource: t.ToSource, ToPath: t.ToPath}}}, session)
		if len(result.Succeeded) == 1 {
			return nil
		}
		if len(result.Failed) > 0 {
			msg := strings.ToLower(result.Failed[0].Message)
			switch {
			case strings.Contains(msg, "exist"):
				return state.ErrFinderConflict
			case strings.Contains(msg, "quota"):
				return state.ErrFinderQuota
			case strings.Contains(msg, "permission") || strings.Contains(msg, "access denied"):
				return state.ErrFinderPermission
			}
		}
		return &state.JobFailure{Code: 422, Message: "未能搬移項目，請核對來源、目的地及可用空間。"}
	}
	if kind == "archive" || kind == "extract" {
		return executeFinderArchiveJob(ctx, u, kind, t, stage, session)
	}
	return state.ErrFinderPath
}

func finderJobItems(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	first := 0
	if v := r.URL.Query().Get("first"); v != "" {
		var e error
		first, e = strconv.Atoi(v)
		if e != nil {
			return 400, state.ErrFinderPath
		}
	}
	page, e := state.FinderJobItems(d.User.ID, r.PathValue("id"), first)
	return jobReply(w, r, page, e, 200)
}

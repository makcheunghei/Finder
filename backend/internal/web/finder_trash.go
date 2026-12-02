package web

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"syscall"

	"github.com/google/uuid"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

type finderTrashTarget struct {
	Source string `json:"source"`
	Path   string `json:"path"`
}

type finderFailure struct {
	finderTrashTarget
	Message string `json:"message"`
}

func finderStatus(err error) (int, string) {
	switch {
	case errors.Is(err, state.ErrFinderConflict), errors.Is(err, fs.ErrExist):
		return 409, "目的地已有同名項目，請改名或選擇另一個資料夾"
	case errors.Is(err, state.ErrFinderRequest):
		return 409, "要求識別碼已用於另一項操作"
	case errors.Is(err, state.ErrFinderQuota):
		return http.StatusInsufficientStorage, "目的資料夾的配額不足，請選擇另一個位置"
	case errors.Is(err, state.ErrFinderParent):
		return 422, "還原目的資料夾不存在，請另選位置"
	case errors.Is(err, state.ErrFinderPermission), errors.Is(err, fs.ErrPermission):
		return 403, "沒有操作此項目的權限"
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, fs.ErrNotExist):
		return 404, "找不到項目"
	case errors.Is(err, state.ErrFinderPath):
		return 400, "項目路徑或要求識別碼無效"
	case errors.Is(err, state.ErrFinderOffline), errors.Is(err, syscall.EXDEV):
		return 503, "回收區未就緒或位於另一個掛載，原件已保留"
	default:
		return 500, "檔案操作未完成，請重新整理後核對"
	}
}

func finderBody(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		return errors.New("無效要求內容")
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("只接受一個 JSON 物件")
	}
	return nil
}

func finderReply(w http.ResponseWriter, d *Context, id, operation string, input any, op func() (int, any)) (int, error) {
	status, body, err := state.FinderRequest(d.User.ID, id, operation, input, op)
	if err != nil {
		code, msg := finderStatus(err)
		return code, errors.New(msg)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, err = w.Write(body)
	return 0, err
}

func finderTrashCreate(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	var req struct {
		RequestID string              `json:"requestId"`
		Items     []finderTrashTarget `json:"items"`
	}
	if err := finderBody(w, r, &req); err != nil {
		return 400, err
	}
	if len(req.Items) == 0 || len(req.Items) > 1000 {
		return 400, errors.New("請選擇 1 至 1000 個項目")
	}
	return finderReply(w, d, req.RequestID, "trash", req, func() (int, any) {
		good := []state.FinderTrashItem{}
		bad := []finderFailure{}
		code := 200
		for i, item := range req.Items {
			id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("%d/%s/%d", d.User.ID, req.RequestID, i))).String()
			t, err := state.FinderTrashPut(d.User, id, item.Source, item.Path, "")
			if err != nil {
				var msg string
				code, msg = finderStatus(err)
				bad = append(bad, finderFailure{item, msg})
				continue
			}
			good = append(good, t)
		}
		if len(bad) > 0 && len(good) > 0 {
			code = 207
		}
		return code, map[string]any{"succeeded": good, "failed": bad}
	})
}

func finderTrashList(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	items, next, err := state.FinderTrashList(d.User, r.URL.Query().Get("source"), r.URL.Query().Get("cursor"))
	if err != nil {
		code, msg := finderStatus(err)
		return code, errors.New(msg)
	}
	w.Header().Set("Cache-Control", "no-store")
	return RenderJSON(w, r, map[string]any{"items": items, "nextCursor": next})
}

func finderTrashRestore(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	var req struct {
		RequestID   string `json:"requestId"`
		Destination string `json:"destination"`
	}
	if err := finderBody(w, r, &req); err != nil {
		return 400, err
	}
	id := r.PathValue("id")
	return finderReply(w, d, req.RequestID, "restore/"+id, req, func() (int, any) {
		source, p, err := state.FinderTrashRestore(d.User, id, req.Destination)
		if err != nil {
			code, msg := finderStatus(err)
			return code, map[string]string{"message": msg}
		}
		return 200, map[string]string{"source": source, "path": p}
	})
}

func finderTrashPurge(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	if err := state.FinderTrashPurge(d.User, r.PathValue("id")); err != nil {
		code, msg := finderStatus(err)
		return code, errors.New(msg)
	}
	return 204, nil
}

func finderCapabilities(w http.ResponseWriter, r *http.Request, d *Context) (int, error) {
	password := settings.Config.Auth.Methods.PasswordAuth.Enabled
	return RenderJSON(w, r, map[string]any{"authProviders": map[string]bool{
		"password": password, "nativeBiometric": password, "webAuthn": password,
	}, "trash": true})
}

func finderLegacyDrop(d *Context, source, bound, indexPath string) error {
	user := d.User
	if d.Share.Hash != "" {
		if !d.Share.AllowDelete {
			return state.ErrFinderPermission
		}
		user = d.ShareUser
	}
	return state.FinderLegacyDelete(user, source, bound, indexPath, strings.TrimSpace(d.Share.Hash))
}

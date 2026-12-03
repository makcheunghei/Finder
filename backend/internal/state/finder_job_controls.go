package state

import (
	"slices"
	"strings"

	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing"
)

var finderJobVerbs = map[string]string{"reindex": "重新索引", "copy": "複製", "trash": "移至回收筒", "restore": "還原", "empty": "清空回收筒", "purge": "永久清理", "move": "搬移", "rename": "重新命名", "create": "建立檔案", "mkdir": "建立資料夾", "archive": "壓縮", "extract": "解壓縮", "tag": "更新標籤", "upload": "上傳", "pin": "加入側邊欄", "unpin": "從側邊欄移除", "shortcut": "重新命名捷徑"}

func (j *CopyJob) setControls() {
	j.Verb = finderJobVerbs[j.Kind]
	j.Icon = "document"
	switch j.Kind {
	case "trash", "empty", "purge", "restore":
		j.Icon = "trash"
	case "mkdir", "pin", "unpin", "shortcut":
		j.Icon = "finder-folder"
	case "archive", "extract":
		j.Icon = "zip"
	case "copy":
		if j.Count > 1 {
			j.Icon = "zip"
		}
	}
	if j.Kind == "restore" && j.Ordinal >= 0 && j.Ordinal < len(j.targets) {
		j.RetrySource = j.targets[j.Ordinal].ToSource
	}
	j.Actions = []string{}
	switch j.State {
	case "queued", "running", "preparing":
		j.Actions = []string{"pause", "cancel"}
	case "waiting":
		j.Actions = []string{"input", "pause", "cancel"}
	case "pausing", "restarting", "waitingJob":
		j.Actions = []string{"cancel"}
	case "paused":
		j.Actions = []string{"resume", "cancel"}
	case "failed":
		retry := "resume"
		if j.Restart {
			retry = "restart"
		}
		j.Actions = []string{retry, "cancel"}
		if !j.canResumeFailure() {
			j.Actions = []string{"cancel"}
		}
		if j.Kind == "restore" && (j.Code == 409 || j.Code == 422) {
			j.Actions = append(j.Actions, "retarget")
		}
	case "completed", "cancelled":
		j.Actions = []string{"dismiss"}
	}
	if j.Conflict != nil {
		j.Actions = append(j.Actions, "resolve")
	}
	if j.Undoable {
		j.Actions = append(j.Actions, "undo")
	}
}

// Edit only the target shortcut under the same lock as normal profile updates.
// A concurrent client changing a different shortcut or preference is preserved.
func updateFinderShortcut(u *users.User, t CopyTarget, alias string) error {
	idx := indexing.GetIndex(t.FromSource)
	if idx == nil {
		return ErrFinderPermission
	}
	defaults, enforced := GetSourceAccessDefaults(), GetEnforcedSourcePermissions()
	usersMux.Lock()
	defer usersMux.Unlock()
	stored, e := loadExistingUserLocked(u)
	if e != nil {
		return e
	}
	next := cloneUserPtr(stored)
	links := slices.DeleteFunc(next.SidebarLinks, func(link users.SidebarLink) bool {
		return link.Category == "source-link" && (link.SourceName == idx.Path || link.SourceName == t.FromSource) && link.Target == t.FromPath
	})
	if alias != "" {
		links = append(links, users.SidebarLink{Name: strings.TrimSpace(alias), Category: "source-link", SourceName: idx.Path, Target: t.FromPath, Icon: "folder"})
	}
	if slices.Equal(links, stored.SidebarLinks) {
		return nil
	}
	next.SidebarLinks = links
	return commitUserUpdate(next, stored, defaults, enforced)
}

func (j CopyJob) canResumeFailure() bool {
	if j.Kind == "archive" || j.Kind == "extract" {
		return j.Code != 413 && j.Code != FinderJobArchiveUnsafeCode && j.Code != 507
	}
	return true
}

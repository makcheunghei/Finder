package state

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

var libraryWrites sync.Mutex

type FinderMark struct {
	Alias    string    `json:"alias,omitempty"`
	Source   string    `json:"source"`
	Path     string    `json:"path"`
	Name     string    `json:"name"`
	Type     string    `json:"type"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
	Favorite bool      `json:"favorite"`
	Tags     []string  `json:"tags"`
	Opened   int64     `json:"opened"`
}

type FinderMarkEdit struct {
	Source  string `json:"source"`
	Path    string `json:"path"`
	Field   string `json:"field"`
	Tag     string `json:"tag"`
	Enabled bool   `json:"enabled"`
}

func resolveFinderMark(u *users.User, source, relative string) (FinderMark, string, string, string, error) {
	var empty FinderMark
	idx := indexing.GetIndex(source)
	clean, err := utils.SanitizePath(relative)
	if err != nil || !strings.HasPrefix(relative, "/") {
		return empty, "", "", "", ErrFinderPath
	}
	perms, err := u.FilePermsForSourceName(source)
	if idx == nil || err != nil || !perms.View {
		return empty, "", "", "", ErrFinderPermission
	}
	scope, err := u.GetScopeForSourceName(source)
	if err != nil {
		return empty, "", "", "", ErrFinderPermission
	}
	full := path.Clean(utils.JoinScopedIndexPath(scope, clean))
	real, err := idx.GetRealPathForMutation(scope, full)
	if err != nil {
		return empty, "", "", "", ErrFinderPermission
	}
	info, err := os.Stat(real)
	if err != nil {
		return empty, "", "", "", err
	}
	if !AccessPermitted(idx.Path, utils.IndexPathFromNormalized(full, info.IsDir()), u.Username) || !AccessPermittedAtRealPath(idx, u.Username, real, info.IsDir()) {
		return empty, "", "", "", ErrFinderPermission
	}
	dev, ino, err := finderIdentity(info)
	if err != nil {
		return empty, "", "", "", err
	}
	typ := strings.Split(mime.TypeByExtension(filepath.Ext(clean)), ";")[0]
	if info.IsDir() {
		typ = "directory"
	} else if typ == "" {
		typ = "application/octet-stream"
	}
	name := path.Base(clean)
	if clean == "/" {
		name = source
	}
	return FinderMark{Source: source, Path: clean, Name: name, Type: typ, Size: info.Size(), Modified: info.ModTime(), Tags: []string{}}, full, dev, ino, nil
}

func FinderLibrary(u *users.User) ([]FinderMark, error) {
	rows, err := sqlDb.DB().Query("SELECT source,path,device,inode,favorite,tags,opened FROM finder_library WHERE owner=? ORDER BY opened DESC", fmt.Sprint(u.ID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []FinderMark{}
	for rows.Next() {
		var root, full, dev, ino, tags string
		var favorite bool
		var opened int64
		if err = rows.Scan(&root, &full, &dev, &ino, &favorite, &tags, &opened); err != nil {
			return nil, err
		}
		source := settings.Config.Server.SourceMap[root]
		if source == nil {
			continue
		}
		scope, scopeErr := u.GetScopeForSourceName(source.Name)
		if scopeErr != nil || !indexPathCovers(scope, full) {
			continue
		}
		relative, pathErr := filepath.Rel(path.Clean("/"+scope), full)
		if pathErr != nil {
			continue
		}
		item, _, device, inode, markErr := resolveFinderMark(u, source.Name, path.Join("/", relative))
		if markErr != nil || dev != device || ino != inode {
			continue
		}
		item.Favorite = favorite
		item.Opened = opened
		if decodeErr := json.Unmarshal([]byte(tags), &item.Tags); decodeErr != nil {
			return nil, decodeErr
		}
		result = append(result, item)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for _, link := range u.SidebarLinks {
		if link.Category != "source-link" || link.Target == "/" {
			continue
		}
		name := link.SourceName
		if src := settings.Config.Server.SourceMap[link.SourceName]; src != nil {
			name = src.Name
		}
		mark, _, _, _, e := resolveFinderMark(u, name, link.Target)
		if e != nil || mark.Type != "directory" {
			continue
		}
		at := slices.IndexFunc(result, func(m FinderMark) bool { return m.Source == name && m.Path == link.Target })
		if at < 0 {
			mark.Tags = []string{}
			result = append(result, mark)
			at = len(result) - 1
		}
		result[at].Favorite = true
		result[at].Alias = link.Name
	}
	return result, nil
}

func UpdateFinderMark(u *users.User, edit FinderMarkEdit) (FinderMark, error) {
	libraryWrites.Lock()
	defer libraryWrites.Unlock()
	item, full, dev, ino, err := resolveFinderMark(u, edit.Source, edit.Path)
	if err != nil {
		return item, err
	}
	idx := indexing.GetIndex(edit.Source)
	root := idx.Path
	owner := fmt.Sprint(u.ID)
	var saved string
	err = sqlDb.DB().QueryRow("SELECT favorite,tags,opened FROM finder_library WHERE owner=? AND source=? AND path=? AND device=? AND inode=?", owner, root, full, dev, ino).Scan(&item.Favorite, &saved, &item.Opened)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return item, err
	}
	if saved != "" {
		if err = json.Unmarshal([]byte(saved), &item.Tags); err != nil {
			return item, err
		}
	}
	switch edit.Field {
	case "favorite":
		item.Favorite = edit.Enabled
	case "opened":
		item.Opened = time.Now().UnixMilli()
	case "tag":
		rights, _ := u.FilePermsForSourceName(edit.Source)
		if !rights.Modify || idx.Config.ReadOnly {
			return item, ErrFinderPermission
		}
		tag := strings.TrimSpace(edit.Tag)
		if tag == "" || len([]rune(tag)) > 64 || strings.ContainsAny(tag, "\r\n\x00") {
			return item, ErrFinderPath
		}
		at := slices.Index(item.Tags, tag)
		if edit.Enabled && at < 0 {
			item.Tags = append(item.Tags, tag)
		}
		if !edit.Enabled && at >= 0 {
			item.Tags = slices.Delete(item.Tags, at, at+1)
		}
	default:
		return item, ErrFinderPath
	}
	tx, err := sqlDb.BeginTx()
	if err != nil {
		return item, err
	}
	defer rollbackFinderTx(tx)
	encoded, err := json.Marshal(item.Tags)
	if err != nil {
		return item, err
	}
	_, err = tx.Exec(`INSERT INTO finder_library(owner,source,path,device,inode,favorite,tags,opened) VALUES(?,?,?,?,?,?,?,?)
 ON CONFLICT(owner,source,path) DO UPDATE SET device=excluded.device,inode=excluded.inode,favorite=excluded.favorite,tags=excluded.tags,opened=excluded.opened`, owner, root, full, dev, ino, item.Favorite, string(encoded), item.Opened)
	if err != nil {
		return item, err
	}
	if edit.Field == "opened" {
		_, err = tx.Exec("UPDATE finder_library SET opened=0 WHERE owner=? AND rowid IN (SELECT rowid FROM finder_library WHERE owner=? AND opened>0 ORDER BY opened DESC LIMIT -1 OFFSET 100)", owner, owner)
		if err != nil {
			return item, err
		}
	}
	_, err = tx.Exec("DELETE FROM finder_library WHERE owner=? AND favorite=0 AND tags='[]' AND opened=0", owner)
	if err != nil {
		return item, err
	}
	return item, tx.Commit()
}

// Move the saved paths with a successful Finder move, including children of a folder.
// Every read rechecks the current scope, ACL and filesystem identity.
func RelocateFinderMarks(fromRoot, fromPath, toRoot, toPath string) error {
	if sqlDb == nil {
		return nil
	}
	fromPath = path.Clean("/" + fromPath)
	toPath = path.Clean("/" + toPath)
	if fromRoot == toRoot && fromPath == toPath {
		return nil
	}
	libraryWrites.Lock()
	defer libraryWrites.Unlock()
	tx, err := sqlDb.BeginTx()
	if err != nil {
		return err
	}
	defer rollbackFinderTx(tx)
	rows, err := tx.Query("SELECT owner,path,device,inode,favorite,tags,opened FROM finder_library WHERE source=? AND (path=? OR substr(path,1,length(?)+1)=?||'/')", fromRoot, fromPath, fromPath, fromPath)
	if err != nil {
		return err
	}
	type row struct {
		owner, old, dev, ino, tags string
		fav                        bool
		opened                     int64
	}
	var records []row
	for rows.Next() {
		var v row
		if err = rows.Scan(&v.owner, &v.old, &v.dev, &v.ino, &v.fav, &v.tags, &v.opened); err != nil {
			rows.Close()
			return err
		}
		records = append(records, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, v := range records {
		next := toPath + strings.TrimPrefix(v.old, fromPath)
		info, statErr := os.Stat(filepath.Join(toRoot, filepath.FromSlash(next)))
		if statErr != nil {
			continue
		}
		dev, ino, statErr := finderIdentity(info)
		if statErr != nil {
			continue
		}
		if dev == v.dev && ino != v.ino {
			continue
		}
		if _, err = tx.Exec("DELETE FROM finder_library WHERE owner=? AND source=? AND path=?", v.owner, fromRoot, v.old); err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT OR REPLACE INTO finder_library(owner,source,path,device,inode,favorite,tags,opened) VALUES(?,?,?,?,?,?,?,?)", v.owner, toRoot, next, dev, ino, v.fav, v.tags, v.opened); err != nil {
			return err
		}
	}
	return tx.Commit()
}

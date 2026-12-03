package state

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"syscall"
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/internal/adapters/fs/fileutils"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing"
)

var errCopyVault = errors.New("目的磁碟的暫存區未就緒，請核對掛載及可用空間。")
var errCopyMissing = errors.New("找不到來源項目，請檢查原檔或重新連接磁碟。")
var errCopyDelivery = errors.New("先前寫入的項目已移走，無法確認交付位置。請核對目的地後取消此工作。")
var errCopyType = errors.New("此項目不是可複製的檔案、資料夾或符號連結。")

func copyReason(e error) string {
	switch {
	case errors.Is(e, fileutils.ErrCopyAttributes):
		return e.Error()
	case errors.Is(e, errCopyChanged):
		return errCopyChanged.Error()
	case errors.Is(e, errCopyDelivery):
		return errCopyDelivery.Error()
	case errors.Is(e, errCopyPartial):
		return errCopyPartial.Error()
	case errors.Is(e, ErrFinderPermission), errors.Is(e, fs.ErrPermission):
		return "沒有讀取來源或寫入目的地的權限。"
	case errors.Is(e, fs.ErrExist), errors.Is(e, ErrFinderConflict):
		return "目的地已有同名項目，請選擇處理方式。"
	case errors.Is(e, io.ErrUnexpectedEOF):
		return "來源大小在複製期間改變，請重新核對原檔。"
	case errors.Is(e, syscall.EROFS):
		return "目的磁碟目前是唯讀。"
	case errors.Is(e, syscall.ENOSPC):
		return "目的磁碟空間不足，請騰出空間再續傳。"
	case errors.Is(e, syscall.EDQUOT), errors.Is(e, ErrFinderQuota):
		return "目的資料夾的配額不足，請騰出空間再續傳。"
	case errors.Is(e, ErrFinderParent):
		return "目的資料夾已移走或磁碟暫時離線。"
	case errors.Is(e, errCopyMissing):
		return errCopyMissing.Error()
	case errors.Is(e, fs.ErrNotExist):
		return "找不到檔案或資料夾，請核對來源及目的地。"
	case errors.Is(e, ErrFinderOffline), errors.Is(e, errCopyVault), errors.Is(e, syscall.EXDEV):
		return errCopyVault.Error()
	case errors.Is(e, ErrFinderPath):
		return "來源及目的地路徑無效，資料夾無法複製到自身。"
	case errors.Is(e, errCopyType):
		return errCopyType.Error()
	default:
		var errno syscall.Errno
		if errors.As(e, &errno) {
			return "檔案系統未能完成操作（" + errno.Error() + "）。"
		}
		return "未能保存複製工作。請檢查儲存服務，再試一次。"
	}
}

type copyNode struct {
	Rel, Identity, Link string
	Size, Time          int64
	Mode                fs.FileMode
	AttrHash            string `json:",omitempty"`
}
type copyPlan struct {
	from, to  finderEntry
	nodes     []copyNode
	bytes     int64
	sum       string
	legacySum string
	parentID  string
}

func identity(info fs.FileInfo) (string, error) {
	dev, ino, e := finderIdentity(info)
	return dev + "/" + ino, e
}
func scopeRoot(e finderEntry) (*os.Root, string, error) {
	bound, err := filepath.EvalSymlinks(filepath.Join(e.idx.Path, e.scope))
	if err != nil {
		return nil, "", err
	}
	rel, err := filepath.Rel(bound, e.real)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, "", ErrFinderPermission
	}
	root, err := os.OpenRoot(bound)
	return root, rel, err
}
func planCopy(ctx context.Context, u *users.User, kind string, t CopyTarget, originalDestination string) (copyPlan, error) {
	var p copyPlan
	if err := authorizeFinderJobTarget(ctx, kind, t); err != nil {
		return p, err
	}
	if err := checkCopyTarget(u, t); err != nil {
		return p, err
	}
	idx := indexing.GetIndex(t.FromSource)
	if idx == nil {
		return p, errCopyMissing
	}
	scope, err := u.GetScopeForSourceName(t.FromSource)
	if err != nil {
		return p, ErrFinderPermission
	}
	full := path.Clean(utils.JoinScopedIndexPath(scope, t.FromPath))
	real, _, err := idx.GetRealPathScoped(scope, full)
	if err != nil {
		return p, errCopyMissing
	}
	p.from = finderEntry{idx, scope, t.FromPath, full, real}
	p.to, err = resolveFinderEntry(u, t.ToSource, t.ToPath, true)
	if err != nil {
		return p, err
	}
	if within(real, p.to.real) {
		return p, ErrFinderPath
	}
	root, start, err := scopeRoot(p.from)
	if err != nil {
		return p, err
	}
	defer root.Close()
	parent, err := os.Stat(filepath.Dir(p.to.real))
	if err != nil {
		return p, ErrFinderParent
	}
	parentID, err := identity(parent)
	if err != nil {
		return p, err
	}
	p.parentID = parentID
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	legacy := sha256.New()
	legacyEncoder := json.NewEncoder(legacy)
	bound := []string{real, filepath.Join(filepath.Dir(p.to.real), path.Base(originalDestination)), parentID}
	if err = legacyEncoder.Encode(bound); err != nil {
		return p, err
	}
	if err = encoder.Encode(bound); err != nil {
		return p, err
	}
	err = fs.WalkDir(root.FS(), filepath.ToSlash(start), func(n string, d fs.DirEntry, walkErr error) error {
		if cancelErr := ctx.Err(); cancelErr != nil {
			return cancelErr
		}
		if walkErr != nil {
			return walkErr
		}
		info, entryErr := d.Info()
		if entryErr != nil {
			return entryErr
		}
		rel, entryErr := filepath.Rel(start, filepath.FromSlash(n))
		if entryErr != nil {
			return entryErr
		}
		if err := authorizeFinderJobTarget(ctx, kind, CopyTarget{
			FromSource: t.FromSource, FromPath: path.Join(t.FromPath, filepath.ToSlash(rel)),
			ToSource: t.ToSource, ToPath: path.Join(t.ToPath, filepath.ToSlash(rel)),
		}); err != nil {
			return err
		}
		for _, entry := range []finderEntry{p.from, p.to} {
			requested := path.Join(entry.indexPath, filepath.ToSlash(rel))
			physical := filepath.Join(entry.real, rel)
			if !AccessPermitted(entry.idx.Path, utils.IndexPathFromNormalized(requested, info.IsDir()), u.Username) || !AccessPermittedAtRealPath(entry.idx, u.Username, physical, info.IsDir()) {
				return ErrFinderPermission
			}
		}
		id, entryErr := identity(info)
		if entryErr != nil {
			return entryErr
		}
		node := copyNode{Rel: rel, Identity: id, Time: info.ModTime().UnixNano(), Mode: info.Mode()}
		switch {
		case info.Mode().IsRegular():
			node.Size = info.Size()
			p.bytes += node.Size
		case info.IsDir():
		case info.Mode()&fs.ModeSymlink != 0:
			node.Link, entryErr = root.Readlink(filepath.FromSlash(n))
			if entryErr != nil {
				return entryErr
			}
			if finderJobAuthorityFrom(ctx).ref != "" {
				fromLink, err := finderJobLinkTarget(path.Join(t.FromPath, filepath.ToSlash(rel)), node.Link)
				if err != nil {
					return err
				}
				toLink, err := finderJobLinkTarget(path.Join(t.ToPath, filepath.ToSlash(rel)), node.Link)
				if err != nil {
					return err
				}
				if err := AuthorizeFinderJobPath(ctx, "read", t.FromSource, fromLink); err != nil {
					return err
				}
				if err := AuthorizeFinderJobPath(ctx, "read", t.ToSource, toLink); err != nil {
					return err
				}
			}
		default:
			return errCopyType
		}
		if entryErr = legacyEncoder.Encode(node); entryErr != nil {
			return entryErr
		}
		attrs, entryErr := fileutils.ReadCopyAttributes(root, filepath.FromSlash(n))
		if entryErr != nil {
			return entryErr
		}
		node.AttrHash = attributeDigest(attrs)
		p.nodes = append(p.nodes, node)
		return encoder.Encode(node)
	})
	p.sum = "x2:" + hex.EncodeToString(hash.Sum(nil))
	p.legacySum = hex.EncodeToString(legacy.Sum(nil))
	return p, err
}

func attributeDigest(attrs map[string][]byte) string {
	if len(attrs) == 0 {
		return ""
	}
	data, _ := json.Marshal(attrs)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

type copyPart struct {
	sum, publish                                      string
	size                                              int64
	done                                              bool
	parent                                            int
	guard, sourceDir, targetDir, destination, outcome string
}

func readCopyPart(id string, i int) (copyPart, error) {
	var p copyPart
	err := sqlDb.DB().QueryRow("SELECT p.fingerprint,p.publish_id,p.size,p.finished,COALESCE(t.parent,-1),COALESCE(t.source_guard,''),COALESCE(t.source_dir,''),COALESCE(t.target_dir,''),COALESCE(t.destination,''),COALESCE(t.outcome,'') FROM finder_copy_parts p LEFT JOIN finder_transfer_parts t ON t.job=p.job AND t.ordinal=p.ordinal WHERE p.job=? AND p.ordinal=?", id, i).Scan(&p.sum, &p.publish, &p.size, &p.done, &p.parent, &p.guard, &p.sourceDir, &p.targetDir, &p.destination, &p.outcome)
	return p, err
}
func partSession(id string, i int) string { return fmt.Sprintf("copy-%s-%d", id, i) }
func partDir(t CopyTarget, id string, i int) (string, error) {
	vault, e := finderVault(t.ToSource)
	if e != nil {
		return "", errCopyVault
	}
	return filepath.Join(vault, "."+partSession(id, i)), nil
}
func finishCopyPart(j CopyJob, i int, to finderEntry, isDir bool) error {
	if e := CommitQuota(partSession(j.ID, i), 0); e != nil {
		return e
	}
	tx, e := sqlDb.DB().Begin()
	if e != nil {
		return e
	}
	defer rollbackFinderTx(tx)
	if _, e = tx.Exec("UPDATE finder_copy_parts SET finished=1 WHERE job=? AND ordinal=?", j.ID, i); e != nil {
		return e
	}
	if _, e = tx.Exec("UPDATE finder_copies SET completed=(SELECT COUNT(*) FROM finder_copy_parts WHERE job=? AND finished=1),updated=? WHERE id=?", j.ID, time.Now().UnixMilli(), j.ID); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	indexing.ClearRealPathCaches()
	if !to.idx.Config.ResolvedRules.IndexingDisabled {
		_ = to.idx.RefreshFileInfo(utils.FileOptions{Path: path.Dir(to.indexPath), IsDir: true})
		if isDir {
			_ = to.idx.RefreshDirectory(to.idx.MakeIndexPath(to.indexPath, true).String(), true)
		}
	}
	return nil
}

// Reconcile a crash between exclusive rename and the SQLite completion record.
// Only the staged inode can prove that this job published the destination.
func recoverCopyPart(u *users.User, j CopyJob, i int, p copyPart) (bool, error) {
	if p.done || p.publish == "" {
		return p.done, nil
	}
	t := transferTarget(j.targets[i], p)
	dir, e := partDir(t, j.ID, i)
	if e != nil {
		return false, e
	}
	return recoverCopyPartAt(u, j, i, p, filepath.Join(dir, "item"), true)
}

func recoverCopyPartAt(u *users.User, j CopyJob, i int, p copyPart, stagePath string, removeStageDir bool) (bool, error) {
	if p.done || p.publish == "" {
		return p.done, nil
	}
	t := transferTarget(j.targets[i], p)
	staged, e := os.Lstat(stagePath)
	if e == nil {
		stageID, err := identity(staged)
		if err != nil {
			return false, err
		}
		if stageID == p.publish {
			return false, nil
		}
		return false, errCopyPartial
	}
	if !errors.Is(e, fs.ErrNotExist) {
		return false, e
	}
	to, e := resolveFinderEntry(u, t.ToSource, t.ToPath, true)
	if e != nil {
		return false, e
	}
	fi, e := os.Lstat(to.real)
	if e == nil {
		id, err := identity(fi)
		if err != nil {
			return false, err
		}
		if id == p.publish {
			if err = finishCopyPart(j, i, to, fi.IsDir()); err != nil {
				return false, err
			}
			if removeStageDir {
				_ = os.Remove(filepath.Dir(stagePath))
			}
			return true, nil
		}
	} else if !errors.Is(e, fs.ErrNotExist) {
		return false, e
	}
	return false, errCopyDelivery
}
func cleanCopyParts(owner uint64, j CopyJob, restart bool) error {
	for i, t := range j.targets {
		p, e := readCopyPart(j.ID, i)
		if e != nil {
			return e
		}
		if p.done {
			continue
		}
		if p.publish != "" {
			u, err := GetUserByID(owner)
			if err != nil {
				return err
			}
			done, err := recoverCopyPart(&u, j, i, p)
			if err != nil && (restart || !errors.Is(err, errCopyDelivery)) {
				return err
			}
			if done {
				continue
			}
		}
		dir, e := partDir(t, j.ID, i)
		if e != nil {
			if p.sum == "" {
				continue
			}
			return e
		}
		if e = removeCopyStage(dir); e != nil {
			return e
		}
		ReleaseQuota(partSession(j.ID, i))
		if restart {
			if _, e = sqlDb.DB().Exec("UPDATE finder_copy_parts SET fingerprint='',publish_id='',size=0 WHERE job=? AND ordinal=?", j.ID, i); e != nil {
				return e
			}
		}
	}
	if restart {
		_, e := sqlDb.DB().Exec("UPDATE finder_copies SET copied=(SELECT COALESCE(sum(size),0) FROM finder_copy_parts WHERE job=? AND finished=1),known=0 WHERE id=?", j.ID, j.ID)
		return e
	}
	return nil
}

// Only private, generated staging directories are removed here. Copied
// directory modes may already have been restored when publication failed.
func removeCopyStage(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return errCopyVault
	}
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.IsDir() {
			return os.Chmod(p, 0700)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

type copyMeter struct {
	id, current string
	copied      int64
	sampleBytes int64
	sample      time.Time
	rate        float64
}

func (m *copyMeter) flush(force bool) error {
	if m.id == "" {
		return nil
	}
	delta := time.Since(m.sample)
	if !force && delta < 200*time.Millisecond {
		return nil
	}
	if delta > 100*time.Millisecond && m.copied > m.sampleBytes {
		r := float64(m.copied-m.sampleBytes) / delta.Seconds()
		if m.rate == 0 {
			m.rate = r
		} else {
			m.rate = .7*m.rate + .3*r
		}
	}
	_, e := sqlDb.DB().Exec("UPDATE finder_copies SET copied=?,current=?,rate=?,updated=? WHERE id=?", m.copied, m.current, m.rate, time.Now().UnixMilli(), m.id)
	m.sample = time.Now()
	m.sampleBytes = m.copied
	return e
}
func copyProgressState(id, state string) error {
	result, e := sqlDb.DB().Exec("UPDATE finder_copies SET state=?,updated=? WHERE id=? AND state IN ('queued','preparing','running','restarting')", state, time.Now().UnixMilli(), id)
	if e != nil {
		return e
	}
	n, e := result.RowsAffected()
	if e == nil && n == 0 {
		return context.Canceled
	}
	return e
}
func executeCopy(ctx context.Context, owner uint64, id string) error {
	j, e := getCopy(owner, id)
	if e != nil {
		return e
	}
	if j.State == "pausing" || j.State == "cancelling" {
		return context.Canceled
	}
	if j.State == "restarting" {
		if e = authorizeFinderJob(ctx, j, "control"); e != nil {
			return e
		}
		if e = cleanCopyParts(owner, j, true); e != nil {
			return e
		}
	}
	if e = copyProgressState(id, "preparing"); e != nil {
		return e
	}
	u, e := GetUserByID(owner)
	if e != nil {
		return ErrFinderPermission
	}
	var total, completedBytes int64
	parts := make([]copyPart, len(j.targets))
	for i, t := range j.targets {
		if e = ctx.Err(); e != nil {
			return e
		}
		p, partErr := readCopyPart(id, i)
		if partErr != nil {
			return partErr
		}
		t = transferTarget(t, p)
		if !p.done {
			if partErr = authorizeFinderJobTarget(ctx, j.Kind, t); partErr != nil {
				return partErr
			}
		}
		p.done, partErr = recoverCopyPart(&u, j, i, p)
		if partErr != nil {
			return partErr
		}
		if !p.done {
			if _, partErr = sqlDb.DB().Exec("UPDATE finder_copies SET current=? WHERE id=?", path.Base(t.FromPath), id); partErr != nil {
				return partErr
			}
			plan, planErr := planCopy(ctx, &u, j.Kind, t, j.targets[i].ToPath)
			if planErr != nil {
				return planErr
			}
			if p.sum != "" && p.sum != plan.sum && p.sum != plan.legacySum {
				return errCopyChanged
			}
			if p.sum != plan.sum {
				p.sum = plan.sum
				p.size = plan.bytes
				if _, e = sqlDb.DB().Exec("UPDATE finder_copy_parts SET fingerprint=?,size=? WHERE job=? AND ordinal=?", p.sum, p.size, id, i); e != nil {
					return e
				}
			}
		} else {
			completedBytes += p.size
		}
		parts[i] = p
		total += p.size
	}
	if _, e = sqlDb.DB().Exec("UPDATE finder_copies SET total=?,known=1 WHERE id=?", total, id); e != nil {
		return e
	}
	if e = copyProgressState(id, "running"); e != nil {
		return e
	}
	meter := copyMeter{id: id, copied: completedBytes, sampleBytes: completedBytes, sample: time.Now()}
	buf, verify := make([]byte, 1024*1024), make([]byte, 1024*1024)
	for i, t := range j.targets {
		if parts[i].done {
			continue
		}
		if e = ctx.Err(); e != nil {
			return e
		}
		u, e = GetUserByID(owner)
		if e != nil {
			return ErrFinderPermission
		}
		target, decision, e := prepareTransfer(ctx, &u, j, i, transferTarget(t, parts[i]), parts[i])
		if e != nil {
			return e
		}
		if decision.choice == "skip" {
			continue
		}
		plan, e := planCopy(ctx, &u, j.Kind, target, j.targets[i].ToPath)
		if e != nil {
			return e
		}
		if plan.sum != parts[i].sum {
			return errCopyChanged
		}
		meter.current = path.Base(target.FromPath)
		e = writeCopyPart(ctx, &u, j, i, target, parts[i], decision, plan, &meter, buf, verify)
		if e != nil {
			return e
		}
	}
	return meter.flush(true)
}
func writeCopyPart(ctx context.Context, u *users.User, j CopyJob, i int, t CopyTarget, part copyPart, decision transferDecision, p copyPlan, m *copyMeter, buf, verify []byte) (retErr error) {
	stage, e := partDir(t, j.ID, i)
	if e != nil {
		return e
	}
	if e = os.Mkdir(stage, 0700); e != nil && !errors.Is(e, fs.ErrExist) {
		return e
	}
	stagingInfo, e := os.Lstat(stage)
	if e != nil {
		return e
	}
	if !stagingInfo.IsDir() || stagingInfo.Mode().Perm() != 0700 {
		return errCopyVault
	}
	root, base, e := scopeRoot(p.from)
	if e != nil {
		return e
	}
	defer root.Close()
	target, e := os.OpenRoot(stage)
	if e != nil {
		return e
	}
	defer target.Close()
	checks := BuildCopyMoveReserveChecks(u, t.ToSource, p.to.idx.Path, p.from.indexPath, p.to.indexPath, "copy", p.bytes, 0, "", 0)
	if e = ReserveQuota(partSession(j.ID, i), checks); e != nil {
		return errors.Join(ErrFinderQuota, e)
	}
	// The file lengths are recovered from private staging, including bytes written
	// after the last status update. Verify these prefixes before appending to them.
	for _, n := range p.nodes {
		if e = ctx.Err(); e != nil {
			return e
		}
		if !n.Mode.IsRegular() {
			continue
		}
		f, statErr := target.Lstat(filepath.Join("item", n.Rel))
		if errors.Is(statErr, fs.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return statErr
		}
		if !f.Mode().IsRegular() || f.Size() > n.Size {
			return errCopyPartial
		}
		m.copied += f.Size()
	}
	m.sample = time.Now()
	m.sampleBytes = m.copied
	m.rate = 0
	if e = m.flush(true); e != nil {
		return e
	}
	defer func() {
		if er := m.flush(true); retErr == nil {
			retErr = er
		}
	}()
	for _, n := range p.nodes {
		if e = ctx.Err(); e != nil {
			return e
		}
		src, dst := filepath.Join(base, n.Rel), filepath.Join("item", n.Rel)
		if n.Rel == "." {
			m.current = path.Base(t.FromPath)
		} else {
			m.current = path.Base(n.Rel)
		}
		switch {
		case n.Mode.IsDir():
			if e = target.Mkdir(dst, 0700); errors.Is(e, fs.ErrExist) {
				var f fs.FileInfo
				f, e = target.Lstat(dst)
				if e == nil && !f.IsDir() {
					return errCopyPartial
				}
				if e == nil {
					e = target.Chmod(dst, 0700)
				}
			}
		case n.Mode.IsRegular():
			e = copyRegular(ctx, root, src, target, dst, n, m, buf, verify)
		case n.Mode&fs.ModeSymlink != 0:
			if e = target.Symlink(n.Link, dst); errors.Is(e, fs.ErrExist) {
				var link string
				link, e = target.Readlink(dst)
				if e == nil && link != n.Link {
					return errCopyPartial
				}
			}
		}
		if e != nil {
			return e
		}
	}
	for nodeIndex := len(p.nodes) - 1; nodeIndex >= 0; nodeIndex-- {
		if e = ctx.Err(); e != nil {
			return e
		}
		n := p.nodes[nodeIndex]
		dst := filepath.Join("item", n.Rel)
		attrs, err := fileutils.ReadCopyAttributes(root, filepath.Join(base, n.Rel))
		if err != nil {
			return err
		}
		if attributeDigest(attrs) != n.AttrHash {
			return errCopyChanged
		}
		if err = fileutils.WriteCopyAttributes(target, dst, attrs); err != nil {
			return err
		}
		if n.Mode&fs.ModeSymlink != 0 {
			continue
		}
		if e = target.Chmod(dst, n.Mode.Perm()); e != nil {
			return e
		}
		stamp := time.Unix(0, n.Time)
		if e = target.Chtimes(dst, stamp, stamp); e != nil {
			return e
		}
	}
	ctx, e = RefreshFinderJobAuthorization(ctx)
	if e != nil {
		return e
	}
	current, e := GetUserByID(u.ID)
	if e != nil {
		return ErrFinderPermission
	}
	final, e := planCopy(ctx, &current, j.Kind, t, j.targets[i].ToPath)
	if e != nil {
		return e
	}
	if final.sum != p.sum {
		return errCopyChanged
	}
	// Pin the checked destination directory and publish atomically without replacing
	// a concurrent writer. The source and private stage can live on different pools.
	destination, rel, e := scopeRoot(p.to)
	if e != nil {
		return e
	}
	defer destination.Close()
	parent, e := destination.Open(filepath.Dir(rel))
	if e != nil {
		return e
	}
	defer parent.Close()
	parentInfo, e := parent.Stat()
	if e != nil {
		return e
	}
	parentID, e := identity(parentInfo)
	if e != nil {
		return e
	}
	if parentID != p.parentID {
		return errCopyChanged
	}
	stageFD, e := target.Open(".")
	if e != nil {
		return e
	}
	defer stageFD.Close()
	if e = stageFD.Sync(); e != nil {
		return e
	}
	entry, e := target.Lstat("item")
	if e != nil {
		return e
	}
	entryID, e := identity(entry)
	if e != nil {
		return e
	}
	if _, e = sqlDb.DB().Exec("UPDATE finder_copy_parts SET publish_id=? WHERE job=? AND ordinal=?", entryID, j.ID, i); e != nil {
		return e
	}
	if e = ctx.Err(); e != nil {
		return e
	}
	if e = checkMergeParents(t, part, &current); e != nil {
		return e
	}
	if e = publishTransfer(ctx, &current, j.Kind, t, decision, func() error {
		return finderCommitMutation(func() error {
			return fileutils.RenameExclusiveAt(int(stageFD.Fd()), "item", int(parent.Fd()), filepath.Base(rel))
		})
	}); errors.Is(e, fs.ErrExist) || errors.Is(e, ErrFinderConflict) {
		return errTransferExpanded
	} else if e != nil {
		return e
	}
	if e = parent.Sync(); e != nil {
		return e
	}
	if j.Kind == "move" {
		part.publish = entryID
		if e = finishScopedCrossMove(ctx, &current, j, i, t, part); e != nil {
			return e
		}
	}
	if e = finishCopyPart(j, i, p.to, p.nodes[0].Mode.IsDir()); e != nil {
		return e
	}
	return os.Remove(stage)
}
func copyRegular(ctx context.Context, source *os.Root, src string, target *os.Root, dst string, n copyNode, m *copyMeter, buf, verify []byte) (retErr error) {
	in, e := source.Open(src)
	if e != nil {
		return e
	}
	defer in.Close()
	fi, e := in.Stat()
	if e != nil {
		return e
	}
	id, e := identity(fi)
	if e != nil {
		return e
	}
	if !fi.Mode().IsRegular() || id != n.Identity || fi.ModTime().UnixNano() != n.Time || fi.Size() != n.Size {
		return errCopyChanged
	}
	if f, statErr := target.Lstat(dst); statErr == nil {
		if !f.Mode().IsRegular() {
			return errCopyPartial
		}
		if e = target.Chmod(dst, 0600); e != nil {
			return e
		}
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return statErr
	}
	out, e := target.OpenFile(dst, os.O_RDWR|os.O_CREATE, 0600)
	if e != nil {
		return e
	}
	defer func() {
		if er := out.Sync(); retErr == nil {
			retErr = er
		}
		if er := out.Close(); retErr == nil {
			retErr = er
		}
	}()
	info, e := out.Stat()
	if e != nil {
		return e
	}
	offset := info.Size()
	if offset > n.Size {
		return errCopyPartial
	}
	for remaining := offset; remaining > 0; {
		if e = ctx.Err(); e != nil {
			return e
		}
		size := min(int64(len(buf)), remaining)
		if _, e = io.ReadFull(in, buf[:size]); e != nil {
			return e
		}
		if _, e = io.ReadFull(out, verify[:size]); e != nil {
			return e
		}
		if !bytes.Equal(buf[:size], verify[:size]) {
			return errCopyPartial
		}
		remaining -= size
	}
	for remaining := n.Size - offset; remaining > 0; {
		if e = ctx.Err(); e != nil {
			return e
		}
		size := min(int64(len(buf)), remaining)
		if _, e = io.ReadFull(in, buf[:size]); e != nil {
			return e
		}
		wrote, e := out.Write(buf[:size])
		m.copied += int64(wrote)
		remaining -= int64(wrote)
		if e != nil {
			return e
		}
		if wrote != int(size) {
			return io.ErrShortWrite
		}
		if e = m.flush(false); e != nil {
			return e
		}
	}
	return nil
}

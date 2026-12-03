package state

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
)

type TransferConflict struct {
	Token      string   `json:"token"`
	Ordinal    int      `json:"ordinal"`
	Path       string   `json:"path"`
	Source     string   `json:"source"`
	TargetKind string   `json:"targetKind"`
	Choices    []string `json:"choices"`
}
type TransferResolution struct {
	Token    string `json:"token"`
	Choice   string `json:"choice"`
	ApplyAll bool   `json:"applyAll"`
}

var errTransferExpanded = errors.New("重新載入已拆分的合併工作")

type transferDecision struct{ token, binding, choice string }

// Decisions are owner-scoped and bound to this particular source and incumbent.
// A delayed click on a different device cannot answer the next conflict.
func ResolveFinderConflict(u *users.User, id string, req TransferResolution) (CopyJob, error) {
	return ResolveFinderMCPConflict(context.Background(), u, "", id, req)
}

func ResolveFinderMCPConflict(ctx context.Context, u *users.User, ref, id string, req TransferResolution) (CopyJob, error) {
	ctx, prior, next, err := finderJobControlAuthority(ctx, u.ID, id, ref)
	if err != nil {
		return CopyJob{}, err
	}
	copyWorkers.Lock()
	defer copyWorkers.Unlock()
	j, e := getCopy(u.ID, id)
	if e != nil {
		return j, e
	}
	if e := validateFinderJobControlAuthority(ctx, u.ID, j, prior, next); e != nil {
		return j, e
	}
	if req.Choice == "replace" && j.Conflict != nil {
		for _, op := range []string{"modify-tree", "delete-tree"} {
			if err := AuthorizeFinderJobPath(ctx, op, j.Conflict.Source, j.Conflict.Path); err != nil {
				return j, err
			}
		}
	}
	tx, e := sqlDb.DB().Begin()
	if e != nil {
		return j, e
	}
	defer rollbackFinderTx(tx)
	var family, previous string
	e = tx.QueryRow("SELECT family,choice FROM finder_transfer_conflicts WHERE job=? AND token=?", id, req.Token).Scan(&family, &previous)
	if errors.Is(e, sql.ErrNoRows) {
		return j, ErrCopyAction
	}
	if e != nil {
		return j, e
	}
	if previous == req.Choice && previous != "" {
		return j, nil
	}
	if j.State != "failed" || j.Conflict == nil || j.Conflict.Token != req.Token || !slices.Contains(j.Conflict.Choices, req.Choice) {
		return j, ErrCopyAction
	}
	if req.Choice == "replace" {
		for _, access := range []string{"modify", "delete"} {
			if e = writeRights(u, j.Conflict.Source, access); e != nil {
				return j, e
			}
		}
	}
	if _, e = tx.Exec("UPDATE finder_transfer_conflicts SET choice=? WHERE job=? AND token=?", req.Choice, id, req.Token); e != nil {
		return j, e
	}
	if req.ApplyAll {
		if _, e = tx.Exec("INSERT OR REPLACE INTO finder_transfer_rules(job,family,choice) VALUES(?,?,?)", id, family, req.Choice); e != nil {
			return j, e
		}
	}
	if e = next.save(tx, id); e != nil {
		return j, e
	}
	if _, e = tx.Exec("UPDATE finder_copies SET state='queued',reason='',restart=0,updated=? WHERE id=?", time.Now().UnixMilli(), id); e != nil {
		return j, e
	}
	if e = tx.Commit(); e != nil {
		return j, e
	}
	launchCopyLocked(u.ID, id)
	return getCopy(u.ID, id)
}

func entryKind(info fs.FileInfo) string {
	switch {
	case info.IsDir():
		return "directory"
	case info.Mode().IsRegular():
		return "file"
	case info.Mode()&fs.ModeSymlink != 0:
		return "link"
	default:
		return "other"
	}
}

func conflictBinding(from, to finderEntry) (string, string, error) {
	src, e := os.Lstat(from.real)
	if e != nil {
		return "", "", e
	}
	dst, e := os.Lstat(to.real)
	if e != nil {
		return "", "", e
	}
	parent, e := os.Stat(filepath.Dir(to.real))
	if e != nil {
		return "", "", e
	}
	a, e := identity(src)
	if e != nil {
		return "", "", e
	}
	b, e := identity(dst)
	if e != nil {
		return "", "", e
	}
	p, e := identity(parent)
	if e != nil {
		return "", "", e
	}
	digest := fmt.Sprintf("%q/%q/%s/%s/%d/%d/%d/%s/%d/%d/%d", from.real, to.real, p, a, src.Mode(), src.Size(), src.ModTime().UnixNano(), b, dst.Mode(), dst.Size(), dst.ModTime().UnixNano())
	return fmt.Sprintf("%x", sha256.Sum256([]byte(digest))), entryKind(src) + "/" + entryKind(dst), nil
}
func checkMergeParents(t CopyTarget, p copyPart, u *users.User) error {
	if p.parent < 0 {
		return nil
	}
	for _, a := range []struct{ source, child, id string }{{t.FromSource, t.FromPath, p.sourceDir}, {t.ToSource, t.ToPath, p.targetDir}} {
		entry, e := jobEntry(u, a.source, path.Dir(a.child))
		if e != nil {
			return e
		}
		st, e := os.Lstat(entry.real)
		if e != nil {
			return e
		}
		id, e := identity(st)
		if e != nil {
			return e
		}
		if !st.IsDir() || id != a.id {
			return errJobChanged
		}
	}
	return nil
}
func transferTarget(t CopyTarget, p copyPart) CopyTarget {
	if p.destination != "" {
		t.ToPath = p.destination
	}
	return t
}

// All paths below are re-resolved with current access rights by the worker; the
// client only supplies an opaque token and a choice. Apply-all is local to the
// job and a source/destination type pair.
func prepareTransfer(ctx context.Context, u *users.User, j CopyJob, i int, t CopyTarget, part copyPart) (CopyTarget, transferDecision, error) {
	var decision transferDecision
	if e := authorizeFinderJobTarget(ctx, j.Kind, t); e != nil {
		return t, decision, e
	}
	if e := checkMergeParents(t, part, u); e != nil {
		return t, decision, e
	}
	from, e := jobEntry(u, t.FromSource, t.FromPath)
	if e != nil {
		return t, decision, e
	}
	to, e := jobEntry(u, t.ToSource, t.ToPath)
	if e != nil {
		return t, decision, e
	}
	if within(from.real, to.real) || within(to.real, from.real) {
		return t, decision, ErrFinderPath
	}
	if part.guard != "" {
		g, identityErr := jobIdentity(from)
		if identityErr != nil && !(j.Kind == "move" && errors.Is(identityErr, fs.ErrNotExist)) {
			return t, decision, identityErr
		}
		if identityErr == nil && g != part.guard {
			return t, decision, errJobChanged
		}
	}
	if _, e = os.Lstat(to.real); errors.Is(e, fs.ErrNotExist) {
		// An explicit skip remains a skip if another client removes the incumbent.
		e = sqlDb.DB().QueryRow("SELECT choice FROM finder_transfer_conflicts WHERE job=? AND ordinal=?", j.ID, i).Scan(&decision.choice)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return t, decision, e
		}
		if decision.choice == "skip" {
			return t, decision, expandOrSkip(ctx, u, j, i, t, part, from, to, "skip", "")
		}
		return t, transferDecision{}, nil
	} else if e != nil {
		return t, decision, e
	}
	binding, family, e := conflictBinding(from, to)
	if j.Kind == "move" && errors.Is(e, fs.ErrNotExist) {
		return t, decision, nil
	} // existing move recovery checks the destination inode
	if e != nil {
		return t, decision, e
	}
	t, decision, err := chooseFinderTransfer(ctx, u, j, i, t, part, binding, family)
	if err != nil {
		return t, decision, err
	}
	switch decision.choice {
	case "skip", "merge":
		err = expandOrSkip(ctx, u, j, i, t, part, from, to, decision.choice, binding)
	}
	return t, decision, err
}

func chooseFinderTransfer(ctx context.Context, u *users.User, j CopyJob, i int, t CopyTarget, part copyPart, binding, family string) (CopyTarget, transferDecision, error) {
	var decision transferDecision
	var e error
	choices := []string{"keepBoth", "skip"}
	if family == "directory/directory" && j.Kind != "archive" {
		choices = append([]string{"merge"}, choices...)
	}
	if writeRights(u, t.ToSource, "delete") == nil && writeRights(u, t.ToSource, "modify") == nil &&
		AuthorizeFinderJobPath(ctx, "delete-tree", t.ToSource, t.ToPath) == nil &&
		AuthorizeFinderJobPath(ctx, "modify-tree", t.ToSource, t.ToPath) == nil {
		choices = append(choices, "replace")
	}
	var oldBinding string
	e = sqlDb.DB().QueryRow("SELECT token,binding,choice FROM finder_transfer_conflicts WHERE job=? AND ordinal=?", j.ID, i).Scan(&decision.token, &oldBinding, &decision.choice)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return t, decision, e
	}
	if oldBinding != binding || decision.token == "" {
		decision.token = uuid.NewString()
		decision.choice = ""
		if oldBinding == "" {
			if family == "directory/directory" && part.parent >= 0 && finderJobAuthorityFrom(ctx).ref == "" && t.ConflictPolicy == "" {
				decision.choice = "merge"
			} else {
				e = sqlDb.DB().QueryRow("SELECT choice FROM finder_transfer_rules WHERE job=? AND family=?", j.ID, family).Scan(&decision.choice)
				if e != nil && !errors.Is(e, sql.ErrNoRows) {
					return t, decision, e
				}
				if errors.Is(e, sql.ErrNoRows) {
					policy := finderJobAuthorityFrom(ctx).policy
					if policy == "" {
						policy = t.ConflictPolicy
					}
					decision.choice = finderJobPolicyChoice(policy, family)
				}
			}
		}
		if !slices.Contains(choices, decision.choice) {
			decision.choice = ""
		}
		_, targetKind, _ := strings.Cut(family, "/")
		detail, _ := json.Marshal(TransferConflict{Token: decision.token, Ordinal: i, Path: t.ToPath, Source: t.ToSource, TargetKind: targetKind, Choices: choices})
		if _, e = sqlDb.DB().Exec("INSERT OR REPLACE INTO finder_transfer_conflicts(job,ordinal,token,binding,family,detail,choice) VALUES(?,?,?,?,?,?,?)", j.ID, i, decision.token, binding, family, string(detail), decision.choice); e != nil {
			return t, decision, e
		}
	}
	decision.binding = binding
	if !slices.Contains(choices, decision.choice) {
		return t, decision, ErrFinderConflict
	}
	if decision.choice == "keepBoth" {
		alternate := j.targets[i]
		alternate.Directory = strings.HasPrefix(family, "directory/")
		name, err := createName(u, alternate)
		if err != nil {
			return t, decision, err
		}
		t.ToPath = name
		if err = authorizeFinderJobTarget(ctx, j.Kind, t); err != nil {
			return t, decision, err
		}
		_, err = sqlDb.DB().Exec("INSERT INTO finder_transfer_parts(job,ordinal,destination) VALUES(?,?,?) ON CONFLICT(job,ordinal) DO UPDATE SET destination=excluded.destination", j.ID, i, name)
		return t, decision, err
	}
	return t, decision, nil
}

func expandOrSkip(ctx context.Context, u *users.User, j CopyJob, i int, t CopyTarget, p copyPart, from, to finderEntry, choice, binding string) error {
	var children []CopyTarget
	var guards []string
	var fromID, toID string
	if choice == "merge" {
		a, e := os.Lstat(from.real)
		if e != nil {
			return e
		}
		b, e := os.Lstat(to.real)
		if e != nil {
			return e
		}
		if !a.IsDir() || !b.IsDir() {
			return ErrFinderConflict
		}
		fromID, e = identity(a)
		if e != nil {
			return e
		}
		toID, e = identity(b)
		if e != nil {
			return e
		}
		entries, e := os.ReadDir(from.real)
		if e != nil {
			return e
		}
		for _, entry := range entries {
			if e = ctx.Err(); e != nil {
				return e
			}
			c := CopyTarget{FromSource: t.FromSource, ToSource: t.ToSource, FromPath: path.Join(t.FromPath, entry.Name()), ToPath: path.Join(t.ToPath, entry.Name())}
			if e := authorizeFinderJobTarget(ctx, j.Kind, c); e != nil {
				return e
			}
			src, e := jobEntry(u, c.FromSource, c.FromPath)
			if e != nil {
				return e
			}
			if _, e = jobEntry(u, c.ToSource, c.ToPath); e != nil {
				return e
			}
			guard, e := jobIdentity(src)
			if e != nil {
				return e
			}
			children = append(children, c)
			guards = append(guards, guard)
		}
	}
	if binding != "" {
		fresh, _, e := conflictBinding(from, to)
		if e != nil {
			return e
		}
		if fresh != binding {
			return errTransferExpanded
		}
	}
	if j.Kind == "copy" {
		if p.publish != "" {
			if _, e := sqlDb.DB().Exec("UPDATE finder_copy_parts SET publish_id='' WHERE job=? AND ordinal=? AND finished=0", j.ID, i); e != nil {
				return e
			}
		}
		dir, e := partDir(t, j.ID, i)
		if e != nil {
			return e
		}
		if e = removeCopyStage(dir); e != nil {
			return e
		}
		ReleaseQuota(partSession(j.ID, i))
	}
	tx, e := sqlDb.DB().Begin()
	if e != nil {
		return e
	}
	defer rollbackFinderTx(tx)
	outcome := "skipped"
	if choice == "merge" {
		outcome = "merged"
		original, _ := json.Marshal(j.targets)
		if j.Kind == "copy" {
			if _, e = tx.Exec("INSERT OR IGNORE INTO finder_copy_intents(job,input) VALUES(?,?)", j.ID, string(original)); e != nil {
				return e
			}
		}
		for n := range children {
			ord := len(j.targets) + n
			if _, e = tx.Exec("INSERT INTO finder_copy_parts(job,ordinal) VALUES(?,?)", j.ID, ord); e != nil {
				return e
			}
			if _, e = tx.Exec("INSERT INTO finder_transfer_parts(job,ordinal,parent,source_guard,source_dir,target_dir) VALUES(?,?,?,?,?,?)", j.ID, ord, i, guards[n], fromID, toID); e != nil {
				return e
			}
			if j.Kind == "move" {
				if _, e = tx.Exec("INSERT INTO finder_command_parts(job,ordinal,guard,ready) VALUES(?,?,?,1)", j.ID, ord, guards[n]); e != nil {
					return e
				}
			}
		}
		spec, _ := json.Marshal(append(j.targets, children...))
		if _, e = tx.Exec("UPDATE finder_copies SET spec=? WHERE id=?", string(spec), j.ID); e != nil {
			return e
		}
	}
	if _, e = tx.Exec("INSERT INTO finder_transfer_parts(job,ordinal,outcome,source_guard) VALUES(?,?,?,?) ON CONFLICT(job,ordinal) DO UPDATE SET outcome=excluded.outcome,source_guard=excluded.source_guard", j.ID, i, outcome, fromID); e != nil {
		return e
	}
	if _, e = tx.Exec("UPDATE finder_copy_parts SET finished=1,size=0,publish_id='' WHERE job=? AND ordinal=?", j.ID, i); e != nil {
		return e
	}
	if j.Kind == "copy" {
		_, e = tx.Exec("UPDATE finder_copies SET completed=completed+1,total=max(0,total-?),known=?,updated=? WHERE id=?", p.size, choice != "merge", time.Now().UnixMilli(), j.ID)
	} else {
		_, e = tx.Exec("UPDATE finder_copies SET completed=completed+1,copied=copied+1,total=total+?,updated=? WHERE id=?", len(children), time.Now().UnixMilli(), j.ID)
	}
	if e != nil {
		return e
	}
	if _, e = tx.Exec("DELETE FROM finder_transfer_conflicts WHERE job=? AND ordinal=?", j.ID, i); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	if choice == "merge" {
		return errTransferExpanded
	}
	return nil
}

func publishTransfer(ctx context.Context, u *users.User, kind string, t CopyTarget, decision transferDecision, run func() error) error {
	if err := authorizeFinderJobTarget(ctx, kind, t); err != nil {
		return err
	}
	if decision.choice != "replace" {
		return run()
	}
	from, e := jobEntry(u, t.FromSource, t.FromPath)
	if e != nil {
		return e
	}
	return publishFinderReplacement(ctx, u, kind, t, from, decision, run)
}

func publishFinderReplacement(ctx context.Context, u *users.User, kind string, t CopyTarget, from finderEntry, decision transferDecision, run func() error) error {
	finderOps.Lock()
	defer finderOps.Unlock()
	to, e := jobEntry(u, t.ToSource, t.ToPath)
	if e != nil {
		return e
	}
	if e = writeRights(u, t.ToSource, "modify"); e != nil {
		return e
	}
	if e = writeRights(u, t.ToSource, "delete"); e != nil {
		return e
	}
	guard, e := jobIdentity(to)
	if e != nil {
		return e
	}
	binding, _, e := conflictBinding(from, to)
	if e != nil {
		return e
	}
	if binding != decision.binding {
		return errTransferExpanded
	}
	tid := uuid.NewSHA1(uuid.NameSpaceOID, []byte("finder-replacement/"+decision.token)).String()
	// Never reuse a previous approval to displace a new occupant.
	if _, e = getTrash(tid); e == nil {
		if _, e = sqlDb.DB().Exec("UPDATE finder_transfer_conflicts SET binding='stale',choice='' WHERE token=?", decision.token); e != nil {
			return e
		}
		return errTransferExpanded
	} else if !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	if e = AuthorizeFinderJobPath(ctx, "modify-tree", t.ToSource, t.ToPath); e != nil {
		return e
	}
	if _, e = finderTrashPutForJob(ctx, u, tid, t.ToSource, t.ToPath, "", guard); e != nil {
		return e
	}
	if e = authorizeFinderJobTarget(ctx, kind, t); e == nil {
		e = run()
	}
	if e != nil {
		// A concurrent creator wins an exclusive rename. In that case the old
		// occupant remains available in the owner's bin.
		if _, statErr := os.Lstat(to.real); errors.Is(statErr, fs.ErrNotExist) {
			_, _, restoreErr := FinderTrashRestore(u, tid, t.ToPath)
			if restoreErr != nil {
				return errors.Join(e, restoreErr)
			}
		}
	}
	return e
}

// Reconcile cancellation in the crash window between parking the incumbent and
// exclusive publication. Leave an already published or externally replaced item alone.
func restoreUnpublishedReplacement(owner uint64, j CopyJob) error {
	if j.Kind != "copy" && j.Kind != "move" && j.Kind != "archive" && j.Kind != "extract" {
		return nil
	}
	var ordinal int
	var token string
	e := sqlDb.DB().QueryRow("SELECT f.ordinal,f.token FROM finder_transfer_conflicts f JOIN finder_copy_parts p ON p.job=f.job AND p.ordinal=f.ordinal WHERE f.job=? AND f.choice='replace' AND p.finished=0", j.ID).Scan(&ordinal, &token)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	part, e := readCopyPart(j.ID, ordinal)
	if e != nil || part.done {
		return e
	}
	u, e := GetUserByID(owner)
	if e != nil {
		return e
	}
	t := transferTarget(j.targets[ordinal], part)
	finderOps.Lock()
	defer finderOps.Unlock()
	tid := uuid.NewSHA1(uuid.NameSpaceOID, []byte("finder-replacement/"+token)).String()
	old, e := getTrash(tid)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	if old.State == "moving" {
		if e = reconcileTrash(old); e != nil {
			return e
		}
		old, e = getTrash(tid)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
	}
	if old.State != "trashed" {
		return nil
	}
	to, e := jobEntry(&u, t.ToSource, t.ToPath)
	if e != nil {
		return e
	}
	if _, e = os.Lstat(to.real); !errors.Is(e, fs.ErrNotExist) {
		return e
	}
	if j.Kind != "move" {
		dir, dirErr := partDir(t, j.ID, ordinal)
		if dirErr != nil {
			return dirErr
		}
		staged := filepath.Join(dir, "item")
		if j.Kind == "extract" {
			mapped, useMapped, err := generatedArchiveStage(j, ordinal, t)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if useMapped {
				staged = mapped
			}
		}
		if _, e = os.Lstat(staged); errors.Is(e, fs.ErrNotExist) {
			return nil
		} else if e != nil {
			return e
		}
	} else {
		from, sourceErr := jobEntry(&u, t.FromSource, t.FromPath)
		if sourceErr != nil {
			return sourceErr
		}
		if _, e = os.Lstat(from.real); errors.Is(e, fs.ErrNotExist) {
			return nil
		} else if e != nil {
			return e
		}
	}
	_, _, e = FinderTrashRestore(&u, tid, t.ToPath)
	return e
}

// Never redirect a share for the source directory onto a merged tree containing unrelated data.
func removeMergedDirectory(src finderEntry, want string) error {
	finderOps.Lock()
	defer finderOps.Unlock()
	f, e := os.Open(src.real)
	if e != nil {
		return e
	}
	st, e := f.Stat()
	if e != nil {
		f.Close()
		return e
	}
	got, e := identity(st)
	if e != nil || got != want {
		f.Close()
		return errJobChanged
	}
	children, e := f.ReadDir(1)
	f.Close()
	if len(children) > 0 {
		return syscall.ENOTEMPTY
	}
	if e != nil && !errors.Is(e, io.EOF) {
		return e
	}
	tx, e := sqlDb.BeginTx()
	if e != nil {
		return e
	}
	defer rollbackFinderTx(tx)
	if e = disableTreeShares(tx, src.idx.Path, strings.TrimRight(src.indexPath, "/")); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	return syscall.Rmdir(src.real)
}

// A merged move removes an empty source directory after its children finish.
// Skipped and newly added source entries stay put. Never recursively remove it.
func finishMovedDirectories(ctx context.Context, u *users.User, j CopyJob) error {
	rows, e := sqlDb.DB().Query("SELECT ordinal,source_guard FROM finder_transfer_parts WHERE job=? AND outcome='merged' ORDER BY ordinal DESC", j.ID)
	if e != nil {
		return e
	}
	type merged struct {
		i  int
		id string
	}
	var list []merged
	for rows.Next() {
		var m merged
		if e = rows.Scan(&m.i, &m.id); e != nil {
			rows.Close()
			return e
		}
		list = append(list, m)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	for _, m := range list {
		if e = ctx.Err(); e != nil {
			return e
		}
		ctx, e = RefreshFinderJobAuthorization(ctx)
		if e != nil {
			return e
		}
		t := j.targets[m.i]
		if e = authorizeFinderJobTarget(ctx, "move", t); e != nil {
			return e
		}
		if e = writeRights(u, t.FromSource, "modify"); e != nil {
			return e
		}
		src, e := jobEntry(u, t.FromSource, t.FromPath)
		if e != nil {
			return e
		}
		st, e := os.Lstat(src.real)
		if errors.Is(e, fs.ErrNotExist) {
			continue
		}
		if e != nil {
			return e
		}
		got, e := identity(st)
		if e != nil {
			return e
		}
		if !st.IsDir() || got != m.id {
			return errJobChanged
		}
		if e = finderCommitMutation(func() error { return removeMergedDirectory(src, m.id) }); errors.Is(e, syscall.ENOTEMPTY) || errors.Is(e, syscall.EEXIST) {
			continue
		} else if e != nil {
			return e
		}
		refreshFinderIndex(FinderTrashItem{Source: t.FromSource, Scope: src.scope, Path: t.FromPath}, t.FromPath, true)
	}
	return nil
}

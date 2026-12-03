package state

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
)

// This code is persisted in job failure receipts and exposed as ARCHIVE_UNSAFE by MCP.
const FinderJobArchiveUnsafeCode = 461

// An extracted child keeps the original archive as its input. The parent
// chain and original destination basenames locate its data in the private
// stage even after a keep-both decision changes its final destination name.
func generatedArchiveStage(j CopyJob, i int, t CopyTarget) (string, bool, error) {
	if i < 0 || i >= len(j.targets) {
		return "", false, ErrFinderPath
	}
	part, err := readCopyPart(j.ID, i)
	if err != nil || part.parent < 0 {
		return "", false, err
	}
	segments := []string{path.Base(j.targets[i].ToPath)}
	root := i
	for parent := part.parent; parent >= 0; {
		if parent >= root || j.targets[parent].ToSource != t.ToSource {
			return "", true, ErrFinderPath
		}
		root = parent
		ancestor, err := readCopyPart(j.ID, root)
		if err != nil {
			return "", true, err
		}
		parent = ancestor.parent
		if parent >= 0 {
			segments = append(segments, path.Base(j.targets[root].ToPath))
		}
	}
	dir, err := partDir(j.targets[root], j.ID, root)
	if err != nil {
		return "", true, err
	}
	staged := filepath.Join(dir, "item")
	for n := len(segments) - 1; n >= 0; n-- {
		leaf := segments[n]
		if !filepath.IsLocal(leaf) || leaf == "." || filepath.Base(leaf) != leaf {
			return "", true, ErrFinderPath
		}
		staged = filepath.Join(staged, leaf)
	}
	if err := archiveStageDirectoryGuard(filepath.Dir(staged), part.sourceDir); err != nil {
		return "", true, err
	}
	guard, err := jobIdentity(finderEntry{real: staged})
	if errors.Is(err, fs.ErrNotExist) && part.publish != "" {
		// Publication recovery checks its existing destination inode receipt.
		return staged, true, nil
	}
	if err != nil {
		return "", true, err
	}
	if guard != part.guard {
		return "", true, errJobChanged
	}
	return staged, true, nil
}

func archiveStageDirectoryGuard(location, expected string) error {
	info, err := os.Lstat(location)
	if err != nil {
		return err
	}
	id, err := identity(info)
	if err != nil {
		return err
	}
	if !info.IsDir() || id != expected {
		return errJobChanged
	}
	return nil
}

func generatedArchiveCheckParents(u *users.User, j CopyJob, i int) error {
	if i < 0 || i >= len(j.targets) {
		return ErrFinderPath
	}
	part, err := readCopyPart(j.ID, i)
	if err != nil || part.parent < 0 {
		return err
	}
	child := transferTarget(j.targets[i], part)
	parent, err := jobEntry(u, child.ToSource, path.Dir(child.ToPath))
	if err != nil {
		return err
	}
	return archiveStageDirectoryGuard(parent.real, part.targetDir)
}

// Merging preserves the destination directory inode. Children become ordinary
// queued parts in the same transaction that records the directory decision.
func expandGeneratedArchiveMerge(ctx context.Context, u *users.User, j CopyJob, i int, t CopyTarget, staged string, to finderEntry, decision transferDecision) error {
	if j.Kind != "extract" || decision.choice != "merge" || decision.binding == "" {
		return ErrCopyAction
	}
	from := finderEntry{real: staged}
	stagedInfo, err := os.Lstat(staged)
	if err != nil {
		return err
	}
	toInfo, err := os.Lstat(to.real)
	if err != nil {
		return err
	}
	if !stagedInfo.IsDir() || !toInfo.IsDir() {
		return ErrFinderConflict
	}
	stageID, err := identity(stagedInfo)
	if err != nil {
		return err
	}
	targetID, err := identity(toInfo)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(staged)
	if err != nil {
		return err
	}
	children := make([]CopyTarget, 0, len(entries))
	stageGuards := make([]string, 0, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		child := t
		child.ToPath, child.Directory = path.Join(t.ToPath, entry.Name()), entry.IsDir()
		if err := AuthorizeFinderJobPath(ctx, "create-staged", child.ToSource, child.ToPath); err != nil {
			return err
		}
		if _, err := jobEntry(u, child.ToSource, child.ToPath); err != nil {
			return err
		}
		guard, err := jobIdentity(finderEntry{real: filepath.Join(staged, entry.Name())})
		if err != nil {
			return err
		}
		children = append(children, child)
		stageGuards = append(stageGuards, guard)
	}
	current, err := resolveFinderEntry(u, t.ToSource, t.ToPath, true)
	if err != nil {
		return err
	}
	binding, _, err := conflictBinding(from, current)
	if err != nil {
		return err
	}
	if binding != decision.binding {
		return errTransferExpanded
	}
	if err := AuthorizeFinderJobPath(ctx, "create", t.ToSource, t.ToPath); err != nil {
		return err
	}
	var inputGuard string
	if err := sqlDb.DB().QueryRowContext(ctx, "SELECT guard FROM finder_command_parts WHERE job=? AND ordinal=?", j.ID, i).Scan(&inputGuard); err != nil {
		return err
	}
	spec, err := json.Marshal(append(append([]CopyTarget(nil), j.targets...), children...))
	if err != nil {
		return err
	}
	tx, err := sqlDb.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollbackFinderTx(tx)
	for n := range children {
		ordinal := len(j.targets) + n
		if _, err := tx.Exec(`INSERT INTO finder_copy_parts(job,ordinal) VALUES(?,?)`, j.ID, ordinal); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO finder_transfer_parts(job,ordinal,parent,source_guard,source_dir,target_dir)
			VALUES(?,?,?,?,?,?)`, j.ID, ordinal, i, stageGuards[n], stageID, targetID); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO finder_command_parts(job,ordinal,guard,ready) VALUES(?,?,?,1)`, j.ID, ordinal, inputGuard); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO finder_transfer_parts(job,ordinal,outcome) VALUES(?,?,'merged')
		ON CONFLICT(job,ordinal) DO UPDATE SET outcome='merged'`, j.ID, i); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE finder_copy_parts SET finished=1,size=0,publish_id='' WHERE job=? AND ordinal=?`, j.ID, i); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE finder_copies SET spec=?,completed=completed+1,copied=copied+1,total=total+?,updated=? WHERE id=?`,
		string(spec), len(children), time.Now().UnixMilli(), j.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM finder_transfer_conflicts WHERE job=? AND ordinal=? AND token=?`, j.ID, i, decision.token); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return errTransferExpanded
}

func cleanupGeneratedArchiveStages(j CopyJob) error {
	if j.Kind != "extract" {
		return nil
	}
	rows, err := sqlDb.DB().Query(`SELECT ordinal FROM finder_transfer_parts WHERE job=? AND outcome='merged' AND parent<0`, j.ID)
	if err != nil {
		return err
	}
	var roots []int
	for rows.Next() {
		var i int
		if err := rows.Scan(&i); err != nil {
			_ = rows.Close()
			return err
		}
		roots = append(roots, i)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, i := range roots {
		if i < 0 || i >= len(j.targets) {
			return ErrFinderPath
		}
		dir, err := partDir(j.targets[i], j.ID, i)
		if err != nil {
			return err
		}
		if err := removeCopyStage(dir); err != nil {
			return err
		}
		ReleaseQuota(partSession(j.ID, i))
	}
	return nil
}

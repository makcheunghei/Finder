package trash

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
	"golang.org/x/sys/unix"
)

func inodeString(inode uint64) string { return strconv.FormatUint(inode, 10) }

func (s Service) disk(name string) (*source.Source, error) {
	src := s.Sources[name]
	if src == nil {
		return nil, ErrNotFound
	}
	if src.ReadOnly {
		return nil, ErrForbidden
	}
	return src, nil
}

func openParent(src *source.Source, name string) (*source.WriteDir, error) {
	parent := strings.TrimPrefix(path.Dir(name), "/")
	if parent == "" {
		parent = "."
	}
	return src.OpenWriteDir(source.FilesArea, parent)
}

type Pin struct {
	Object source.WriteInfo
	Parent source.WriteInfo
}

// Capture pins the leaf revision and its parent for a queued trash command.
func Capture(src *source.Source, name string) (Pin, error) {
	if src == nil || src.ReadOnly || !canonicalItem(name) {
		return Pin{}, ErrForbidden
	}
	parent, err := openParent(src, name)
	if err != nil {
		return Pin{}, normalizePathErr(err)
	}
	defer parent.Close()
	directory, err := parent.Self()
	if err != nil {
		return Pin{}, err
	}
	object, err := parent.Stat(path.Base(name))
	if err != nil {
		return Pin{}, normalizePathErr(err)
	}
	if !validObject(object) {
		return Pin{}, ErrForbidden
	}
	return Pin{Object: object, Parent: directory}, nil
}

func checkParent(src *source.Source, name string, opened *source.WriteDir) error {
	current, err := openParent(src, name)
	if err != nil {
		return err
	}
	defer current.Close()
	first, err := opened.Self()
	if err != nil {
		return err
	}
	latest, err := current.Self()
	if err != nil {
		return err
	}
	if !first.SameObject(latest) || !opened.SameMount(current) {
		return ErrConflict
	}
	return nil
}

func statEntry(dir *source.WriteDir, name string) (source.WriteInfo, bool, error) {
	info, err := dir.Stat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return source.WriteInfo{}, false, nil
	}
	return info, err == nil, err
}

func authorizeTree(ctx context.Context, dir *source.WriteDir, itemName, targetPath string, info source.WriteInfo,
	authorize func(string, policy.Action) error, action policy.Action,
) error {
	if authorize == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := authorize(targetPath, action); err != nil {
		return err
	}
	if !info.Mode.IsDir() {
		return nil
	}
	child, err := dir.OpenDir(itemName)
	if err != nil {
		return err
	}
	defer child.Close()
	opened, err := child.Self()
	if err != nil {
		return err
	}
	if !opened.SameRevision(info) {
		return ErrConflict
	}
	names, err := child.ReadNames()
	if err != nil {
		return err
	}
	for _, name := range names {
		item, err := child.Stat(name)
		if err != nil {
			return err
		}
		if err := authorizeTree(ctx, child, name, path.Join(targetPath, name), item, authorize, action); err != nil {
			return err
		}
	}
	checked, err := child.Self()
	if err != nil {
		return err
	}
	if !opened.SameRevision(checked) {
		return ErrConflict
	}
	return nil
}

func variant(name, label string, n int, dir bool) string {
	ext := ""
	if !dir {
		ext = path.Ext(name)
		if len(ext) == len(name) || len(ext) > 64 {
			ext = ""
		}
	}
	stem := strings.TrimSuffix(name, ext)
	suffix := fmt.Sprintf(" (%s %d)", label, n) + ext
	maximum := 255 - len(suffix)
	if len(stem) > maximum {
		stem = stem[:maximum]
		for !utf8.ValidString(stem) {
			stem = stem[:len(stem)-1]
		}
	}
	return stem + suffix
}

func makeConflict(sourceName, target string, info, parent source.WriteInfo) *Conflict {
	kind := "file"
	if info.Mode.IsDir() {
		kind = "directory"
	}
	// A decision is tied to the full collision, including which directory
	// contained it. A hard link moved under a rebound parent is a new collision.
	return &Conflict{Source: sourceName, Path: target, TargetKind: kind,
		Fingerprint: Fingerprint(info) + directoryFingerprint(parent), Choices: []string{"keepBoth", "skip", "replace"}}
}

func directoryFingerprint(parent source.WriteInfo) string {
	return Fingerprint(source.WriteInfo{Identity: parent.Identity, Mode: parent.Mode.Type()})
}

// Put moves an authorized canonical path to the vault. A repeated key
// returns the first receipt even when another file now occupies that path.
func (s Service) Put(ctx context.Context, request PutRequest) (Entry, error) {
	key, err := request.Key.value()
	if err != nil || request.OwnerID == "" || !canonicalItem(request.Path) {
		return Entry{}, ErrForbidden
	}
	plan := operation{key: key, job: request.JobID, owner: request.OwnerID, kind: "put",
		source: request.Source, original: request.Path, requested: request.Path, visible: request.Path}
	existing, err := readOperation(ctx, s.DB.Reader, key)
	if err == nil {
		if !existing.matches(plan) {
			return Entry{}, ErrConflict
		}
		return s.apply(ctx, existing, false, false, request.Authorize)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Entry{}, err
	}

	disk, err := s.disk(plan.source)
	if err != nil {
		return Entry{}, err
	}
	parent, err := openParent(disk, plan.visible)
	if err != nil {
		return Entry{}, normalizePathErr(err)
	}
	defer parent.Close()
	name := path.Base(plan.visible)
	info, err := parent.Stat(name)
	if err != nil {
		return Entry{}, normalizePathErr(err)
	}
	if !validObject(info) {
		return Entry{}, ErrForbidden
	}
	// The expected revision can come from a persisted job receipt after the
	// source is mounted with a different device number.
	if request.Expected != nil && !sameRevision(*request.Expected, info, false) {
		return Entry{}, ErrConflict
	}
	plan.parent, err = parent.Self()
	if err != nil {
		return Entry{}, err
	}
	if request.ExpectedParent != nil && !sameDirectory(*request.ExpectedParent, plan.parent, false) {
		return Entry{}, ErrConflict
	}
	vault, err := disk.OpenWriteDir(source.TrashArea, ".")
	if err != nil {
		return Entry{}, normalizePathErr(err)
	}
	defer vault.Close()
	plan.vault, err = vault.Self()
	if err != nil {
		return Entry{}, err
	}
	if request.Authorize != nil {
		if err := request.Authorize(plan.visible, policy.View|policy.Delete); err != nil {
			return Entry{}, err
		}
	}
	plan.id, plan.object = rand.Text(), info
	return s.runPlan(ctx, plan, request.Authorize)
}

func (s Service) runPlan(ctx context.Context, plan operation, authorize func(string, policy.Action) error) (Entry, error) {
	ready, fresh, err := s.prepare(ctx, plan)
	if err != nil {
		return Entry{}, err
	}
	if fresh {
		if err := s.at(AfterPlan); err != nil {
			return Entry{}, errors.Join(ErrPending, err)
		}
	}
	return s.apply(ctx, ready, fresh, false, authorize)
}

func (s Service) apply(ctx context.Context, op operation, fresh, reconcileOnly bool, authorize func(string, policy.Action) error) (Entry, error) {
	if err := ctx.Err(); err != nil {
		return Entry{}, err
	}
	// Once a rename starts the worker must finish its receipt even if the
	// request is canceled or the jobs engine asks it to pause.
	durable := context.WithoutCancel(ctx)
	var result Entry
	var outcome error
	for {
		var again bool
		err := store.Write(durable, s.DB.Writer, func(tx *sql.Tx) error {
			current, err := readOperation(durable, tx, op.key)
			if errors.Is(err, sql.ErrNoRows) {
				outcome = ErrNotFound
				return nil
			}
			if err != nil {
				return err
			}
			if !current.matches(op) || current.id != op.id || current.visible != op.visible {
				outcome = ErrConflict
				return nil
			}
			switch current.state {
			case "done":
				result = current.result()
				return nil
			case "returned", "recovered":
				outcome = current.recoveryConflict()
				return nil
			case "returning":
				again, outcome, err = s.finishReturn(durable, tx, current)
				return err
			}
			if fresh {
				fresh = sameRevision(current.object, op.object, true)
			}
			if current.kind == "put" {
				result, outcome, err = s.applyPut(durable, tx, current, fresh, reconcileOnly, authorize)
				if errors.Is(outcome, errReturnPlanned) {
					again, outcome = true, nil
				}
			} else {
				result, outcome, err = s.applyRestore(durable, tx, current, fresh, reconcileOnly, authorize)
			}
			return err
		})
		if err != nil {
			return result, errors.Join(ErrPending, err)
		}
		if !again {
			return result, outcome
		}
		fresh = false
	}
}

func (s Service) complete(ctx context.Context, tx *sql.Tx, op operation, object source.WriteInfo, dirs ...*source.WriteDir) (Entry, error) {
	for _, dir := range dirs {
		if dir != nil {
			if err := dir.Sync(); err != nil {
				return Entry{}, errors.Join(ErrUncertain, err)
			}
		}
	}
	if err := s.at(AfterSync); err != nil {
		return Entry{}, err
	}
	if err := s.finalize(ctx, tx, op, object); err != nil {
		return Entry{}, errors.Join(ErrUncertain, err)
	}
	op.moved = object
	return op.result(), nil
}

func abortMove(ctx context.Context, tx *sql.Tx, op operation, err error) (Entry, error, error) {
	return Entry{}, err, clearPending(ctx, tx, op, false)
}

func uncertain(err error) (Entry, error, error) {
	return Entry{}, errors.Join(ErrUncertain, err), nil
}

func normalizePathErr(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, unix.ENOTDIR):
		return ErrNotFound
	case errors.Is(err, fs.ErrPermission), errors.Is(err, fs.ErrInvalid),
		errors.Is(err, unix.ELOOP), errors.Is(err, unix.EXDEV):
		return ErrForbidden
	default:
		return err
	}
}

func matchesObject(saved, current source.WriteInfo, fresh bool) bool {
	if fresh {
		return liveObject(saved, current)
	}
	return stableObject(saved, current)
}

func (s Service) applyPut(ctx context.Context, tx *sql.Tx, op operation, fresh, reconcileOnly bool, authorize func(string, policy.Action) error) (Entry, error, error) {
	disk, err := s.disk(op.source)
	if err != nil {
		return uncertain(err)
	}
	vault, err := disk.OpenWriteDir(source.TrashArea, ".")
	if err != nil {
		return uncertain(err)
	}
	defer vault.Close()
	vaultInfo, err := vault.Self()
	if err != nil || !sameDirectory(op.vault, vaultInfo, fresh) {
		return uncertain(err)
	}
	got, vaulted, err := statEntry(vault, op.id)
	if err != nil {
		return uncertain(err)
	}

	parent, parentErr := openParent(disk, op.visible)
	var current source.WriteInfo
	var present, parentPinned bool
	if parentErr == nil {
		defer parent.Close()
		directory, err := parent.Self()
		if err != nil {
			return uncertain(err)
		}
		parentPinned = sameDirectory(op.parent, directory, fresh)
		current, present, err = statEntry(parent, path.Base(op.visible))
		if err != nil && parentPinned {
			return uncertain(err)
		}
	}
	if vaulted {
		if !parentPinned || !sameRenamedObject(op.object, got, fresh) {
			return s.planReturn(ctx, tx, op, got, vault, parent)
		}
		result, err := s.complete(ctx, tx, op, got, vault, parent)
		return result, nil, err
	}
	if !parentPinned || !present || !sameRevision(op.object, current, fresh) {
		err := ErrConflict
		if reconcileOnly {
			err = ErrNotFound
		}
		return Entry{}, err, clearPending(ctx, tx, op, true)
	}
	if reconcileOnly {
		return abortMove(ctx, tx, op, ErrNotFound)
	}
	if err := checkParent(disk, op.visible, parent); err != nil {
		return Entry{}, ErrConflict, clearPending(ctx, tx, op, true)
	}
	name := path.Base(op.visible)
	if err := authorizeTree(ctx, parent, name, op.visible, current, authorize, policy.View|policy.Delete); err != nil {
		return abortMove(ctx, tx, op, normalizePathErr(err))
	}
	latest, err := parent.Stat(name)
	if err != nil || !latest.SameRevision(current) {
		return Entry{}, ErrConflict, clearPending(ctx, tx, op, true)
	}
	if err := checkParent(disk, op.visible, parent); err != nil {
		return Entry{}, ErrConflict, clearPending(ctx, tx, op, true)
	}
	if err := s.at(BeforeRename); err != nil {
		return Entry{}, nil, err
	}
	if err := parent.RenameNoReplace(name, vault, op.id); err != nil {
		return Entry{}, normalizePathErr(err), clearPending(ctx, tx, op, errors.Is(err, fs.ErrNotExist))
	}
	if err := s.at(AfterRename); err != nil {
		return Entry{}, nil, err
	}
	got, err = vault.Stat(op.id)
	if err != nil {
		return uncertain(err)
	}
	if !sameRenamedObject(current, got, true) {
		return s.planReturn(ctx, tx, op, got, vault, parent)
	}
	if got.Mode.IsDir() {
		if err := authorizeTree(ctx, vault, op.id, op.visible, got, authorize, policy.View|policy.Delete); err != nil {
			return s.planReturn(ctx, tx, op, got, vault, parent)
		}
	}
	if err := checkParent(disk, op.visible, parent); err != nil {
		return s.planReturn(ctx, tx, op, got, vault, parent)
	}
	result, err := s.complete(ctx, tx, op, got, parent, vault)
	return result, nil, err
}

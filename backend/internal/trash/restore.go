package trash

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"path"
	"strings"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"golang.org/x/sys/unix"
)

// Restore returns one vault entry to its source. An empty ToPath refers to
// the original path. A replacement requires a matching collision revision.
func (s Service) Restore(ctx context.Context, request RestoreRequest) (Entry, error) {
	key, err := request.Key.value()
	if err != nil || request.OwnerID == "" || request.TrashID == "" ||
		request.ToPath != "" && !canonicalItem(request.ToPath) {
		return Entry{}, ErrForbidden
	}
	switch request.Choice {
	case "", "keepBoth", "replace", "skip":
	default:
		return Entry{}, ErrForbidden
	}
	existing, err := readOperation(ctx, s.DB.Reader, key)
	if err == nil {
		requested := request.ToPath
		if requested == "" {
			requested = existing.original
		}
		if existing.kind != "restore" || existing.owner != request.OwnerID ||
			existing.id != request.TrashID || existing.requested != requested {
			return Entry{}, ErrConflict
		}
		return s.apply(ctx, existing, false, false, request.Authorize)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Entry{}, err
	}

	entry, err := s.Lookup(ctx, request.OwnerID, request.TrashID)
	if err != nil {
		return Entry{}, err
	}
	if !entry.recorded || entry.vault != entry.ID || !canonicalItem(entry.OriginalPath) {
		return Entry{}, ErrUncertain
	}
	requested := request.ToPath
	if requested == "" {
		requested = entry.OriginalPath
	}
	if request.Choice == "skip" {
		entry.Skipped = true
		return entry, nil
	}
	if request.Authorize != nil {
		if err := request.Authorize(entry.OriginalPath, policy.View); err != nil {
			return Entry{}, err
		}
	}
	var replaced string
	if request.Choice == "replace" && request.Fingerprint != "" {
		replacement := RestoreReplacementKey(request.Key, request.Fingerprint)
		prior, err := s.Receipt(ctx, replacement, request.OwnerID)
		if errors.Is(err, ErrPending) {
			prior, err = s.Reconcile(ctx, replacement, request.OwnerID)
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			return Entry{}, err
		}
		replaced = prior.ID
	}
	disk, err := s.disk(entry.Source)
	if err != nil {
		return Entry{}, err
	}
	vault, err := disk.OpenWriteDir(source.TrashArea, ".")
	if err != nil {
		return Entry{}, err
	}
	defer vault.Close()
	info, err := vault.Stat(entry.vault)
	if err != nil {
		return Entry{}, errors.Join(ErrUncertain, err)
	}
	if !sameRevision(entry.Metadata, info, false) {
		return Entry{}, ErrUncertain
	}
	vaultInfo, err := vault.Self()
	if err != nil {
		return Entry{}, err
	}
	parent, err := openParent(disk, requested)
	if err != nil {
		return Entry{}, restoreParentError(entry.Source, requested, err)
	}
	defer parent.Close()
	parentInfo, err := parent.Self()
	if err != nil {
		return Entry{}, err
	}
	if request.ExpectedParent != nil && !sameDirectory(*request.ExpectedParent, parentInfo, false) {
		return Entry{}, ErrConflict
	}

	if request.Choice == "replace" {
		if err := authorizeTree(ctx, vault, entry.vault, requested, info, request.Authorize, policy.View|policy.Create); err != nil {
			return Entry{}, normalizePathErr(err)
		}
	}
	visible, displaced, err := s.restorePath(ctx, request, entry, parent, parentInfo, requested, info.Mode.IsDir())
	if err != nil {
		return Entry{}, err
	}
	if displaced != "" {
		replaced = displaced
	}
	plan := operation{key: key, job: request.JobID, owner: request.OwnerID, kind: "restore",
		source: entry.Source, original: entry.OriginalPath, requested: requested,
		visible: visible, id: entry.ID, replaced: replaced, object: info, parent: parentInfo, vault: vaultInfo}
	return s.runPlan(ctx, plan, request.Authorize)
}

// RestoreReplacementKey identifies the displaced object for one confirmed
// collision, independently from the publication receipt of the restored item.
func RestoreReplacementKey(key Key, fingerprint string) Key {
	key.Purpose += ":replace:" + fingerprint
	return key
}

func (s Service) restorePath(ctx context.Context, req RestoreRequest, entry Entry, parent *source.WriteDir,
	parentInfo source.WriteInfo, requested string, directory bool,
) (visible, replaced string, err error) {
	name := path.Base(requested)
	existing, occupied, err := statEntry(parent, name)
	if err != nil {
		return "", "", normalizePathErr(err)
	}
	if !occupied {
		if req.Fingerprint != "" && !strings.HasSuffix(req.Fingerprint, directoryFingerprint(parentInfo)) {
			return "", "", &MissingParent{Source: entry.Source, Path: requested}
		}
		return requested, "", nil
	}
	conflict := makeConflict(entry.Source, requested, existing, parentInfo)
	if req.Fingerprint != "" && req.Fingerprint != conflict.Fingerprint {
		return "", "", conflict
	}
	switch req.Choice {
	case "keepBoth":
		for n := 1; n <= 100; n++ {
			next := variant(name, "restored", n, directory)
			if _, occupied, err := statEntry(parent, next); err != nil {
				return "", "", normalizePathErr(err)
			} else if !occupied {
				return path.Join(path.Dir(requested), next), "", nil
			}
		}
	case "replace":
		if req.Expected != nil && !sameRevision(*req.Expected, existing, false) ||
			req.Expected == nil && req.Fingerprint == "" {
			return "", "", conflict
		}
		authorize := func(target string, action policy.Action) error {
			if req.Authorize == nil {
				return nil
			}
			if target == requested {
				action |= policy.Create | policy.Modify
			}
			return req.Authorize(target, action)
		}
		displaced, err := s.Put(ctx, PutRequest{
			Key: RestoreReplacementKey(req.Key, conflict.Fingerprint), OwnerID: req.OwnerID, Source: entry.Source, Path: requested,
			Expected: &existing, ExpectedParent: &parentInfo, Authorize: authorize,
		})
		if err != nil {
			if err == ErrConflict {
				if current, occupied, statErr := statEntry(parent, name); statErr == nil && occupied {
					return "", "", makeConflict(entry.Source, requested, current, parentInfo)
				}
			}
			return "", "", err
		}
		// A retry of Put returns the previous receipt without touching any
		// file that took its name in the meantime.
		if current, occupied, err := statEntry(parent, name); err != nil {
			return "", "", normalizePathErr(err)
		} else if occupied {
			return "", "", makeConflict(entry.Source, requested, current, parentInfo)
		}
		return requested, displaced.ID, nil
	}
	return "", "", conflict
}

func restoreParentError(sourceName, target string, err error) error {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
		return &MissingParent{Source: sourceName, Path: target}
	}
	return normalizePathErr(err)
}

func (s Service) applyRestore(ctx context.Context, tx *sql.Tx, op operation, fresh, reconcileOnly bool,
	authorize func(string, policy.Action) error,
) (Entry, error, error) {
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
	vaulted, present, err := statEntry(vault, op.id)
	if err != nil {
		return uncertain(err)
	}
	parent, err := openParent(disk, op.visible)
	if err != nil {
		if present && sameRenamedObject(op.object, vaulted, fresh) {
			return abortMove(ctx, tx, op, restoreParentError(op.source, op.requested, err))
		}
		return uncertain(err)
	}
	defer parent.Close()
	directory, err := parent.Self()
	if err != nil {
		return uncertain(err)
	}
	if !sameDirectory(op.parent, directory, fresh) {
		if present && sameRenamedObject(op.object, vaulted, fresh) {
			return abortMove(ctx, tx, op, &MissingParent{Source: op.source, Path: op.requested})
		}
		return uncertain(ErrConflict)
	}
	name := path.Base(op.visible)
	dest, occupied, err := statEntry(parent, name)
	if err != nil {
		return uncertain(err)
	}
	if !present {
		if !occupied || !matchesObject(op.object, dest, fresh) {
			return uncertain(ErrConflict)
		}
		result, err := s.complete(ctx, tx, op, dest, parent, vault)
		return result, nil, err
	}
	if !sameRevision(op.object, vaulted, fresh) {
		return abortMove(ctx, tx, op, ErrConflict)
	}
	if reconcileOnly {
		return abortMove(ctx, tx, op, ErrNotFound)
	}
	if occupied {
		if op.visible != op.requested {
			return abortMove(ctx, tx, op, &RetryRestore{Source: op.source, Path: op.requested})
		}
		return abortMove(ctx, tx, op, makeConflict(op.source, op.visible, dest, directory))
	}
	if authorize != nil {
		if err := authorize(op.original, policy.View); err != nil {
			return abortMove(ctx, tx, op, err)
		}
	}
	if err := authorizeTree(ctx, vault, op.id, op.visible, vaulted, authorize, policy.View|policy.Create); err != nil {
		return abortMove(ctx, tx, op, normalizePathErr(err))
	}
	if err := checkParent(disk, op.visible, parent); err != nil {
		return abortMove(ctx, tx, op, &MissingParent{Source: op.source, Path: op.requested})
	}
	latest, err := vault.Stat(op.id)
	if err != nil || !latest.SameRevision(vaulted) {
		return abortMove(ctx, tx, op, ErrConflict)
	}
	if err := s.at(BeforeRename); err != nil {
		return Entry{}, nil, err
	}
	if err := checkParent(disk, op.visible, parent); err != nil {
		return abortMove(ctx, tx, op, &MissingParent{Source: op.source, Path: op.requested})
	}
	if err := vault.RenameNoReplace(op.id, parent, name); err != nil {
		if errors.Is(err, fs.ErrExist) {
			if op.visible != op.requested {
				return abortMove(ctx, tx, op, &RetryRestore{Source: op.source, Path: op.requested})
			}
			if dest, statErr := parent.Stat(name); statErr == nil {
				return abortMove(ctx, tx, op, makeConflict(op.source, op.visible, dest, directory))
			}
		}
		return abortMove(ctx, tx, op, normalizePathErr(err))
	}
	if err := s.at(AfterRename); err != nil {
		return Entry{}, nil, err
	}
	moved, err := parent.Stat(name)
	if err != nil || !liveObject(vaulted, moved) {
		return uncertain(err)
	}
	if err := checkParent(disk, op.visible, parent); err != nil {
		// Keep the pending receipt. The outside writer may have moved the
		// directory or replaced the basename since the published rename.
		return uncertain(err)
	}
	result, err := s.complete(ctx, tx, op, moved, parent, vault)
	return result, nil, err
}

package app

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"

	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/source"
	"golang.org/x/sys/unix"
)

var errBrowsePath = policy.ErrInvalidPath

// readTarget binds the authorization for a canonical path to an opened file.
// The caller owns File and must use it, rather than reopening Path.
type readTarget struct {
	File       *os.File
	Source     *source.Source
	Path       string
	ClientPath string
	Metadata   source.Metadata
	ACL        *policy.Snapshot
}

func (a *App) resolveRead(ctx context.Context, who policy.Principal, sourceName, clientPath string, action policy.Action) (*readTarget, error) {
	acl, err := a.policy.Snapshot(ctx, who)
	if err != nil {
		return nil, err
	}
	canonical, err := acl.Resolve(sourceName, clientPath, action)
	if err != nil {
		if errors.Is(err, policy.ErrDenied) {
			return nil, errForbidden
		}
		return nil, err
	}
	return a.resolveCanonicalRead(acl, sourceName, canonical, action)
}

func (a *App) resolveCanonicalRead(acl *policy.Snapshot, sourceName, canonical string, action policy.Action) (*readTarget, error) {
	disk := a.sources[sourceName]
	if disk == nil || action == 0 || acl.Rights(sourceName, canonical)&action != action {
		return nil, errForbidden
	}
	clientPath, err := acl.ClientPath(sourceName, canonical)
	if err != nil {
		return nil, errForbidden
	}
	relative := strings.TrimPrefix(canonical, "/")
	if relative == "" {
		relative = "."
	}
	file, err := disk.OpenRead(relative)
	if err != nil {
		return nil, browseFileError(err)
	}
	meta, err := source.ReadMetadata(file)
	if err != nil {
		_ = file.Close()
		return nil, browseFileError(err)
	}
	return &readTarget{File: file, Source: disk, Path: canonical, ClientPath: clientPath, Metadata: meta, ACL: acl}, nil
}

func browseFileError(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, unix.ENOTDIR):
		return errNotFound
	case errors.Is(err, fs.ErrInvalid), errors.Is(err, fs.ErrPermission), errors.Is(err, unix.EXDEV),
		errors.Is(err, unix.ELOOP), errors.Is(err, unix.ESTALE), errors.Is(err, unix.EAGAIN):
		return errForbidden
	default:
		return err
	}
}

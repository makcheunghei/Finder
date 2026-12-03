package web

import (
	"io"
	"os"
	"path/filepath"

	"github.com/gtsteffaniak/filebrowser/backend/internal/adapters/fs/fileutils"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
)

func beginFinderOrdinaryMutation() (func(), error) {
	if !settings.Config.MCP.ConditionalWritesEnabled() {
		return func() {}, nil
	}
	if !state.FinderMutationBarrier.TryRLock() {
		return nil, state.ErrFinderMutationBusy
	}
	return state.FinderMutationBarrier.RUnlock, nil
}

// legacyFinderStreamWrite stages an unbounded request or remote document before
// acquiring the interlock. The writer receives a local reader while it holds
// the lock.
func legacyFinderStreamWrite(input io.Reader, write func(io.Reader) error) error {
	if !settings.Config.MCP.ConditionalWritesEnabled() {
		return write(input)
	}
	tmp, err := os.CreateTemp("", "finder-stream-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if _, err := io.Copy(tmp, input); err != nil {
		return err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	unlock, err := beginFinderOrdinaryMutation()
	if err != nil {
		return err
	}
	defer unlock()
	return write(tmp)
}

func makeFinderUploadParent(destination string) error {
	unlock, err := beginFinderOrdinaryMutation()
	if err != nil {
		return err
	}
	defer unlock()
	return os.MkdirAll(filepath.Dir(destination), fileutils.EffectiveDirPerm())
}

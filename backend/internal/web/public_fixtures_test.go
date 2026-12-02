package web

import (
	"github.com/gtsteffaniak/filebrowser/backend/internal/app"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
	"path/filepath"
	"testing"
)

func setupTestEnv(t *testing.T) {
	t.Helper()
	lockWebGlobals(t)
	old := settings.Config
	t.Cleanup(func() { settings.Config = old })
	settings.Config = settings.SetDefaults(true)
	root := t.TempDir()
	source := &settings.Source{Path: root, Name: "sample"}
	settings.Config.Server.SourceMap = map[string]*settings.Source{root: source}
	settings.Config.Server.NameToSource = map[string]*settings.Source{"sample": source}
	settings.InitializeUserResolvers()
	if _, err := state.Initialize(filepath.Join(t.TempDir(), "test.sqlite")); err != nil {
		t.Fatal(err)
	}
	app.MustWireServices(state.Default())
	t.Cleanup(func() { _ = state.Close() })
}

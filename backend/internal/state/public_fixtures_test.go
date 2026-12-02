package state

import (
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/sqldb"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
	"path/filepath"
	"testing"
)

func setupCreateUserDefaultsTest(t *testing.T) {
	t.Helper()
	original := settings.Config
	t.Cleanup(func() { settings.Config = original })
	settings.Config = settings.SetDefaults(true)
	settings.Config.UserDefaults.Account.Permissions.Share = true
	settings.Config.UserDefaults.Account.Permissions.Api = true
	settings.Config.UserDefaults.Account.Permissions.Realtime = true
	d := EffectiveUserDefaults()
	d.Account.Permissions.Share = true
	d.Account.Permissions.Api = true
	d.Account.Permissions.Realtime = true
	SetEffectiveUserDefaultsForTest(t, d)
	source := &settings.Source{Path: "/data/a", Name: "a", Config: settings.SourceConfig{
		DefaultEnabled:     true,
		DefaultPermissions: users.SourceFilePermissions{View: true, Download: true},
	}}
	settings.Config.Server.Sources = []*settings.Source{source}
	settings.Config.Server.SourceMap = map[string]*settings.Source{source.Path: source}
	settings.Config.Server.NameToSource = map[string]*settings.Source{source.Name: source}
	settings.InitializeUserResolvers()

	dbPath := filepath.Join(t.TempDir(), "filebrowser.sqlite")
	if _, err := Initialize(dbPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Close() })
}

func newAuthSigningKeyTestStore(t *testing.T) *sqldb.SQLStore {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.sqlite")
	store, _, err := sqldb.NewSQLStoreWithOptions(dbPath, sqldb.NewSQLStoreOpts{SkipQuickSetup: true})
	if err != nil {
		t.Fatal(err)
	}
	sqlDb = store
	t.Cleanup(func() {
		_ = store.Close()
		sqlDb = nil
	})
	return store
}

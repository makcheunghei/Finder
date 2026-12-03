// Modified by Web Finder contributors in 2026 from FileBrowser Quantum v2.1.0-stable.

package cmd

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "net/http/pprof"

	"github.com/gtsteffaniak/filebrowser/backend/internal/adapters/fs/fileutils"
	"github.com/gtsteffaniak/filebrowser/backend/internal/analytics"
	"github.com/gtsteffaniak/filebrowser/backend/internal/app"
	"github.com/gtsteffaniak/filebrowser/backend/internal/icons"
	"github.com/gtsteffaniak/filebrowser/backend/internal/preview"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/internal/utils"
	"github.com/gtsteffaniak/filebrowser/backend/internal/version"
	"github.com/gtsteffaniak/filebrowser/backend/internal/web"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/indexing"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
	"github.com/gtsteffaniak/filebrowser/backend/swagger/docs"
	"github.com/gtsteffaniak/filebrowser/backend/internal/logger"
	"github.com/swaggo/swag"
)

var runtimeApp *app.App

const finderShutdownLimit = 35 * time.Second

func initializeDatabase(configFile string, cliMode bool) bool {
	if cliMode {
		settings.InitializeCLI(configFile)
	} else {
		settings.Initialize(configFile)
	}

	if err := validateDatabasePaths(); err != nil {
		logger.Fatalf("%v", err)
	}

	if checkMigrationNeeded() {
		logger.Info("Old database detected, starting migration...")
		err := migrateFromBoltToSQLite()
		if err != nil {
			logger.Fatalf("Migration failed: %v", err)
		}
	}

	store, existingDb, err := state.Open(settings.Config.Server.DatabaseV2.Path)
	if err != nil {
		logger.Fatalf("could not initialize state: %v", err)
	}
	runtimeApp, err = app.WireServices(store)
	if err != nil {
		logger.Fatalf("could not wire services: %v", err)
	}
	return existingDb
}

func StartFilebrowser() {
	keepGoing, dbExists := runCLI()
	if !keepGoing {
		return
	}
	database := fmt.Sprintf("Using existing database  : %v", settings.Config.Server.DatabaseV2.Path)
	if !dbExists {
		database = fmt.Sprintf("Creating new database    : %v", settings.Config.Server.DatabaseV2.Path)
	}
	if !settings.Config.Server.DisableUpdateCheck {
		info, _ := utils.CheckForUpdates()
		if info.LatestVersion != "" {
			logger.Infof("A new version is available: %s (current: %s)", info.LatestVersion, info.CurrentVersion)
			logger.Infof("Release notes: %s", info.ReleaseNotes)
		}
		go utils.StartCheckForUpdates()
	}

	// Create context and channels for graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	signalChan := make(chan os.Signal, 1)
	signal.Notify(signalChan, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signalChan)

	done := make(chan error, 1)

	// Dev mode enables development features like template hot-reloading
	_, err := os.Stat("internal/web/dist")
	// In dev mode, always use filesystem assets. Otherwise, check if internal/web/dist exists
	if !settings.Env.IsDevMode {
		settings.Env.EmbeddedFs = os.IsNotExist(err)
	}

	err = utils.SetInvalidPasswordHash()
	if err != nil {
		logger.Fatalf("Failed to set security hash: %v", err)
	}

	sourceList := []string{}
	for path, source := range settings.Config.Server.SourceMap {
		sourceList = append(sourceList, fmt.Sprintf("%v: %v", source.Name, path))
	}
	logger.Infof("Initializing FileBrowser Quantum (%v)", version.Version)
	logger.Infof("Using Config file        : %v", configPath)
	logger.Infof("Auth Methods             : %v", settings.Config.Auth.AuthMethods)
	logger.Info(database)
	logger.Infof("Sources                  : %v", sourceList)
	logger.Debugf("Using Embedded FS        : %v", settings.Env.EmbeddedFs)
	walModeStr := "OFF"
	if settings.Config.Server.IndexSqlConfig.WalMode {
		walModeStr = "WAL"
	}
	logger.Infof("SQL Journal Mode         : %v", walModeStr)
	if settings.Config.Server.CacheDirCleanup {
		logger.Debugf("clearing cache dir: %s", settings.Config.Server.CacheDir)
		fileutils.ClearCacheDir(settings.Config.Server.CacheDir)
	}
	serverConfig := settings.Config.Server
	swagInfo := docs.SwaggerInfo
	swagInfo.BasePath = settings.Config.Http.BaseURL
	swag.Register(docs.SwaggerInfo.InstanceName(), swagInfo)
	// initialize indexing and schedule indexing ever n minutes (default 5)
	if len(settings.Config.Server.SourceMap) == 0 {
		logger.Fatal("No sources configured, exiting...")
	}

	// Initialize shared index database before starting HTTP service
	isNewDb, err := indexing.InitializeIndexDB()
	if err != nil {
		logger.Fatalf("Failed to initialize index database: %v", err)
	}

	// Index metadata persistence is wired from app.WireServices during initializeDatabase.
	if isNewDb {
		if err := state.ResetAllIndexComplexities(); err != nil {
			logger.Errorf("Failed to reset index complexities: %v", err)
		}
	}

	for _, source := range settings.Config.Server.SourceMap {
		go indexing.Initialize(source, false, isNewDb)
	}
	analytics.StartReporter()
	validateUserInfo(!dbExists)
	validateOfficeIntegration()
	validateAccessRules()
	validateShareInfo()
	// Start the rootCMD in a goroutine
	go func() {
		done <- rootCMD(ctx, &serverConfig, runtimeApp)
	}()
	// Wait for a shutdown signal or the server to stop
	var serverErr error
	select {
	case <-signalChan:
		logger.Info("Received shutdown signal. Shutting down gracefully...")
		// Bound final storage and spool cleanup as well as the HTTP drain.
		watchdog := time.AfterFunc(finderShutdownLimit, func() {
			logger.Fatalf("FileBrowser shutdown exceeded %s", finderShutdownLimit)
		})
		defer watchdog.Stop()
		cancel()
		indexing.StopAllScanners()
		serverErr = <-done
	case serverErr = <-done:
		cancel()
		indexing.StopAllScanners()
	}
	if serverErr != nil {
		// On an incomplete drain, process exit releases the database handles.
		// Workers can recover their persisted state the next time Finder starts.
		logger.Fatalf("FileBrowser stopped: %v", serverErr)
	}

	// Give scanners a moment to finish their current scan operations
	time.Sleep(100 * time.Millisecond)

	// cleanup temp databases
	indexDB := indexing.GetIndexDB()
	if indexDB != nil {
		indexDB.Close()
	}
	if err := state.Close(); err != nil {
		logger.Errorf("Failed to close state management: %v", err)
	}
	if settings.Config.Server.CacheDirCleanup {
		logger.Debugf("clearing cache dir: %s", settings.Config.Server.CacheDir)
		fileutils.ClearCacheDir(settings.Config.Server.CacheDir)
	}
	if err := fileutils.ClearDirectoryContents(settings.DownloadCacheDir()); err != nil {
		logger.Warningf("failed to clear download spool on shutdown: %v", err)
	}
	logger.Info("Shutdown complete.")
}

func rootCMD(ctx context.Context, serverConfig *settings.Server, a *app.App) error {
	if serverConfig.NumImageProcessors < 1 {
		logger.Fatal("Image resize workers count could not be < 1")
	}
	cacheDir := settings.Config.Server.CacheDir
	numWorkers := settings.Config.Server.NumImageProcessors

	// Initialize asset filesystem before starting services
	if settings.Env.EmbeddedFs {
		embeddedAssets := web.GetEmbeddedAssets()
		subAssets, err := fs.Sub(embeddedAssets, "embed")
		if err != nil {
			logger.Fatalf("Failed to create sub filesystem: %v", err)
		}
		fileutils.InitAssetFS(subAssets, true, false)
	} else {
		fileutils.InitAssetFS(nil, false, settings.Env.IsDevMode)
	}

	// Start preview service
	err := preview.StartPreviewGenerator(numWorkers, cacheDir)
	if err != nil {
		logger.Fatalf("Error starting preview service: %v", err)
	}
	logger.Debugf("MuPDF Enabled            : %v", settings.Env.MuPdfAvailable)

	// Generate PWA icons after preview service is initialized
	if err := icons.GeneratePWAIcons(); err != nil {
		logger.Warningf("Failed to generate PWA icons: %v", err)
	}

	if err := state.RecoverFinderTrash(); err != nil {
		return fmt.Errorf("recover Finder trash: %w", err)
	}

	if err := state.StartFinderJobs(ctx, web.ExecuteFinderFileJob); err != nil {
		return fmt.Errorf("recover Finder jobs: %w", err)
	}

	// Initialize PWA manifest after icons are generated
	icons.InitializePWAManifest()

	return web.StartHttp(ctx, web.Deps{
		Store: a.Store,
		Files: a.Files,
		Auth:  a.Auth,
	})
}

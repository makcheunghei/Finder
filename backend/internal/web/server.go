// Modified by Web Finder contributors in 2026 from FileBrowser Quantum v2.1.0-stable.

package web

import (
	"context"
	"crypto/tls"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"net"
	"net/http"
	"os"
	"time"

	_ "net/http/pprof"

	"github.com/coreos/go-systemd/v22/activation"
	"github.com/gtsteffaniak/filebrowser/backend/internal/adapters/fs/files"
	"github.com/gtsteffaniak/filebrowser/backend/internal/adapters/fs/fileutils"
	"github.com/gtsteffaniak/filebrowser/backend/internal/auth"
	"github.com/gtsteffaniak/filebrowser/backend/internal/events"
	"github.com/gtsteffaniak/filebrowser/backend/internal/state"
	"github.com/gtsteffaniak/filebrowser/backend/pkg/settings"
	"github.com/gtsteffaniak/filebrowser/backend/internal/logger"
)

// Deps holds injected dependencies for HTTP handlers and middleware.
type Deps struct {
	Store *state.Store
	Files *files.Service
	Auth  *auth.Service
}

var (
	runtimeDeps Deps
	assetFs     fs.FS
)

func initRuntime(deps Deps, assets fs.FS) {
	runtimeDeps = deps
	assetFs = assets
	// Make the generated YAML's `secret:` markers available to the settings redactor.
	initSettingsSecretMarkers()
}

// Embed the files in the frontend/dist directory
//
//go:embed embed/*
var assets embed.FS

// GetEmbeddedAssets returns the embedded assets filesystem
func GetEmbeddedAssets() embed.FS {
	return assets
}

// StartHttp serves requests until ctx is cancelled, then drains users of storage.
func StartHttp(ctx context.Context, deps Deps) error {
	if settings.Env.IsDevMode {
		go func() {
			if err := http.ListenAndServe("localhost:6060", nil); err != nil {
				logger.Fatalf("pprof server error: %v", err)
			}
		}()
	}

	fs := fileutils.GetAssetFS()
	if fs == nil {
		logger.Fatal("Asset filesystem not initialized. Call fileutils.InitAssetFS first.")
	}

	templates := template.New("").Funcs(template.FuncMap{
		"marshal": func(v interface{}) (string, error) {
			a, err := json.Marshal(v)
			return string(a), err
		},
	})
	if !settings.Env.IsDevMode {
		templates = template.Must(templates.ParseFS(fs, indexTemplatePath()))
	}
	templateRenderer = &TemplateRenderer{
		templates: templates,
		devMode:   settings.Env.IsDevMode,
	}

	initRuntime(deps, fs)

	router := http.NewServeMux()
	api := http.NewServeMux()
	publicRoutes := http.NewServeMux()
	publicApi := http.NewServeMux()

	configureHTTPRouter(router, api, publicRoutes, publicApi)

	requests, stopRequests := context.WithCancelCause(context.WithoutCancel(ctx))
	defer stopRequests(http.ErrServerClosed)
	handler := muxWithMiddleware(router)
	srv := &http.Server{
		Addr:        settings.HTTPListenAddr(settings.Config.Http.ListenAddress, settings.Config.Http.Port),
		Handler:     rejectDuringShutdown(ctx, handler),
		BaseContext: func(net.Listener) context.Context { return requests },
		ConnContext: settings.AttachConnContext,
	}
	listenAddress := settings.Config.Http.ListenAddress
	go func() {
		var listener net.Listener
		var err error

		if settings.Config.Http.Socket != "" {
			if err = os.Remove(settings.Config.Http.Socket); err != nil && !os.IsNotExist(err) {
				logger.Fatalf("Could not remove existing socket: %v", err)
			}
			listener, err = settings.ListenUnixFilesystem(settings.Config.Http.Socket)
			if err != nil {
				logger.Fatalf("Could not listen on unix socket: %v", err)
			}
			logger.Infof("Running at               : unix://%s%s", settings.Config.Http.Socket, settings.Config.Http.BaseURL)
		} else if settings.Config.Http.TLSCert != "" && settings.Config.Http.TLSKey != "" {
			cer, err := tls.LoadX509KeyPair(settings.Config.Http.TLSCert, settings.Config.Http.TLSKey)
			if err != nil {
				logger.Fatalf("Could not load certificate: %v", err)
			}
			tlsConfig := &tls.Config{
				MinVersion:   tls.VersionTLS12,
				Certificates: []tls.Certificate{cer},
			}
			scheme := "https"
			port := ""
			if settings.Config.Http.Port != 443 {
				port = fmt.Sprintf(":%d", settings.Config.Http.Port)
			}
			fullURL := fmt.Sprintf("%s://%s%s%s", scheme, listenAddress, port, settings.Config.Http.BaseURL)
			logger.Infof("Running at               : %s", fullURL)

			socketActivationListeners, err := activation.TLSListeners(tlsConfig)
			if err == nil && len(socketActivationListeners) > 0 {
				listener = socketActivationListeners[0]
				logger.Debug("Socket activation detected. Listening address is being controlled by systemd.")
			} else if err != nil {
				logger.Debugf("Socket activation failed: %v", err)
			}
			if listener == nil {
				listener, err = tls.Listen("tcp", srv.Addr, tlsConfig)
				if err != nil {
					logger.Fatalf("Could not start TLS server: %v", err)
				}
			}
		} else {
			scheme := "http"
			port := ""
			if settings.Config.Http.Port != 80 {
				port = fmt.Sprintf(":%d", settings.Config.Http.Port)
			}
			fullURL := fmt.Sprintf("%s://%s%s%s", scheme, listenAddress, port, settings.Config.Http.BaseURL)
			logger.Infof("Running at               : %s", fullURL)

			socketActivationListeners, err := activation.Listeners()
			if err == nil && len(socketActivationListeners) > 0 {
				listener = socketActivationListeners[0]
				logger.Debug("Socket activation detected. Listening address is being controlled by systemd.")
			} else if err != nil {
				logger.Debugf("Socket activation failed: %v", err)
			}
			if listener == nil {
				addr := srv.Addr
				if addr == "" {
					addr = ":http"
				}
				listener, err = net.Listen("tcp", addr)
				if err != nil {
					logger.Fatalf("Server error: %v", err)
				}
			}
		}

		if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
			logger.Fatalf("Server error: %v", err)
		}
	}()

	retentionDone := make(chan struct{})
	go func() {
		defer close(retentionDone)
		state.RunFinderRetention(ctx)
	}()
	<-ctx.Done()
	logger.Info("Shutting down HTTP server...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := drainHTTPServer(shutdownCtx, srv, stopRequests); err != nil {
		return fmt.Errorf("drain HTTP requests: %w", err)
	}
	events.Shutdown()
	select {
	case <-retentionDone:
	case <-shutdownCtx.Done():
		return fmt.Errorf("drain Finder retention: %w", shutdownCtx.Err())
	}
	if err := state.DrainFinderJobs(shutdownCtx); err != nil {
		return fmt.Errorf("drain Finder jobs: %w", err)
	}
	logger.Info("HTTP server shut down gracefully.")

	if settings.Config.Http.Socket != "" {
		if err := os.Remove(settings.Config.Http.Socket); err != nil && !os.IsNotExist(err) {
			logger.Debugf("Could not remove unix socket: %v", err)
		}
	}

	return nil
}

func rejectDuringShutdown(service context.Context, handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if service.Err() != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

func drainHTTPServer(ctx context.Context, srv *http.Server, cancel context.CancelCauseFunc) error {
	cancel(http.ErrServerClosed)
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
		return err
	}
	return nil
}

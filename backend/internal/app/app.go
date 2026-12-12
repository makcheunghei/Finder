package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"finder.local/backend/internal/httpdeadline"
	"finder.local/backend/internal/identityproof"
	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/policy"
	"finder.local/backend/internal/search"
	"finder.local/backend/internal/source"
	"finder.local/backend/internal/store"
)

type App struct {
	cfg           Config
	public        *url.URL
	clock         func() time.Time
	log           *log.Logger
	db            *store.DB
	key           []byte
	proof         *identityproof.Service
	sources       map[string]*source.Source
	sourceNames   []string
	policy        policy.Policy
	searchIndex   *search.Index
	jobEngine     *jobs.Engine
	stopRetention func()
	web           *web
	handler       http.Handler
	mcpRoot       *http.ServeMux
	mcp           *mcpRuntime
	limiter       *limiter
	passwordSlots chan struct{}
	archiveSlots  chan struct{}
	grayScratch   string
	grayIndexDir  string
}

func Open(ctx context.Context, cfg Config, deps Dependencies) (*App, error) {
	return open(ctx, cfg, deps, "")
}

// OpenGray serves existing sessions against a sealed read-only snapshot.
func OpenGray(ctx context.Context, cfg Config, deps Dependencies, scratch string) (*App, error) {
	if !filepath.IsAbs(scratch) {
		return nil, errors.New("gray scratch must be an absolute directory")
	}
	cfg.MCP = MCPConfig{}
	return open(ctx, cfg, deps, scratch)
}

func open(ctx context.Context, cfg Config, deps Dependencies, grayScratch string) (*App, error) {
	cfg.Sources = append([]SourceConfig(nil), cfg.Sources...)
	cfg.MCP.ExclusiveWriteSources = append([]string(nil), cfg.MCP.ExclusiveWriteSources...)
	public, err := cfg.validate()
	if err != nil {
		return nil, err
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Logger == nil {
		deps.Logger = log.New(io.Discard, "", 0)
	}
	if deps.LookupEnv == nil {
		deps.LookupEnv = os.LookupEnv
	}
	a := &App{
		cfg: cfg, public: public, clock: deps.Now, log: deps.Logger,
		sources: make(map[string]*source.Source), limiter: newLimiter(),
		passwordSlots: make(chan struct{}, 4), archiveSlots: make(chan struct{}, 2), grayScratch: grayScratch,
	}
	if err := a.open(ctx, deps.LookupEnv); err != nil {
		_ = a.Close()
		return nil, err
	}
	return a, nil
}

func (a *App) open(ctx context.Context, lookup func(string) (string, bool)) error {
	var err error
	if a.cfg.WebDist != "" {
		a.web, err = openWeb(a.cfg.WebDist)
		if err != nil {
			return fmt.Errorf("web dist: %w", err)
		}
	}
	if a.gray() {
		a.db, err = store.OpenSnapshot(ctx, a.cfg.Database)
	} else {
		if err := os.MkdirAll(filepath.Dir(a.cfg.Database), 0700); err != nil {
			return err
		}
		a.db, err = store.Open(ctx, a.cfg.Database)
	}
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	if a.gray() {
		err = a.loadSigningKey(ctx, a.db.Reader)
	} else {
		err = a.initialize(ctx, lookup)
	}
	if err != nil {
		return err
	}
	eligible := make(map[string]policy.Source, len(a.cfg.Sources))
	for _, info := range a.cfg.Sources {
		handle, err := source.Open(info.Name, info.Files, info.Trash, info.ReadOnly || a.gray())
		if err != nil {
			return fmt.Errorf("open source %q: %w", info.Name, err)
		}
		a.sources[info.Name] = handle
		if a.gray() {
			if err := handle.RequireReadOnlyMount(); err != nil {
				return fmt.Errorf("read-only source %q: %w", info.Name, err)
			}
		}
		a.sourceNames = append(a.sourceNames, info.Name)
		eligible[info.Name] = policy.Source{ReadOnly: handle.ReadOnly, Check: handle.Check}
	}
	a.policy = policy.Policy{DB: a.db.Reader, Sources: eligible}
	if a.gray() {
		if err := a.prepareGraySearch(); err != nil {
			return fmt.Errorf("gray scratch: %w", err)
		}
	} else if err := a.initProof(lookup); err != nil {
		return err
	}
	if err := a.startSearch(ctx); err != nil {
		return fmt.Errorf("search index: %w", err)
	}
	if !a.gray() {
		if err := a.initJobs(ctx); err != nil {
			return fmt.Errorf("initialize jobs: %w", err)
		}
		if err := a.startJobs(ctx); err != nil {
			return fmt.Errorf("start jobs: %w", err)
		}
		a.startRetentionWorker()
		if a.cfg.MCP.Enabled {
			a.mcp = newMCPRuntime(ctx)
			a.mcpRoot = http.NewServeMux()
		}
	}
	a.handler = a.routes()
	return nil
}

func (a *App) gray() bool { return a.grayScratch != "" }

func (a *App) initProof(lookup func(string) (string, bool)) error {
	derived := hmac.New(sha256.New, a.key)
	derived.Write([]byte("finder/identityproof/totp"))
	legacyConfig, _ := lookup("FINDER_LEGACY_TOTP_KEY")
	legacyKey, err := identityproof.LegacyTOTPKey(legacyConfig)
	if err != nil {
		return fmt.Errorf("legacy TOTP key: %w", err)
	}
	a.proof, err = identityproof.New(a.db.Writer, identityproof.Config{
		Origin: a.origin, Now: a.clock, TOTPKey: derived.Sum(nil), LegacyTOTPKey: legacyKey,
		CurrentUser: a.proofCurrentUser, IssueSession: a.proofIssueSession,
		CheckPassword: a.proofCheckPassword,
	})
	if err != nil {
		return fmt.Errorf("identity proof: %w", err)
	}
	return nil
}

func (a *App) Close() error {
	if a.mcp != nil {
		a.mcp.close()
	}
	if a.stopRetention != nil {
		a.stopRetention()
	}
	err := a.closeJobs()
	if a.searchIndex != nil {
		err = errors.Join(err, a.searchIndex.Close())
	}
	if a.grayIndexDir != "" {
		err = errors.Join(err, os.RemoveAll(a.grayIndexDir))
	}
	for _, handle := range a.sources {
		err = errors.Join(err, handle.Close())
	}
	if a.db != nil {
		err = errors.Join(err, a.db.Close())
	}
	if a.web != nil {
		err = errors.Join(err, a.web.root.Close())
	}
	return err
}

func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	httpdeadline.Short(w, r)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if a.gray() {
		w.Header().Set("X-Finder-Mode", "gray-read-only")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			w.Header().Set("Cache-Control", "private, no-store")
			fail(w, http.StatusMethodNotAllowed, "read-only trial")
			return
		}
	}
	if r.URL.Path == "/health" {
		a.health(w, r)
		return
	}
	if mcpOriginPath(r.URL.Path) {
		if a.mcpRoot == nil {
			fail(w, http.StatusNotFound, "not found")
			return
		}
		w.Header().Set("Cache-Control", "private, no-store")
		a.mcpRoot.ServeHTTP(w, r)
		return
	}
	prefix := strings.TrimSuffix(a.cfg.BaseURL, "/")
	if prefix != "" {
		if r.URL.Path == prefix && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			u := *r.URL
			u.Path, u.RawPath = a.cfg.BaseURL, ""
			http.Redirect(w, r, u.RequestURI(), http.StatusPermanentRedirect)
			return
		}
		if !strings.HasPrefix(r.URL.Path, a.cfg.BaseURL) {
			fail(w, http.StatusNotFound, "not found")
			return
		}
		http.StripPrefix(prefix, a.handler).ServeHTTP(w, r)
		return
	}
	a.handler.ServeHTTP(w, r)
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", a.health)
	mux.HandleFunc("GET /api/auth/accounts", a.accounts)
	mux.HandleFunc("GET /api/users", a.self)
	mux.HandleFunc("GET /api/finder/capabilities", a.capabilities)
	mux.HandleFunc("GET /api/settings/sources", a.sourceInfo)
	mux.HandleFunc("GET /api/finder/admin/status", a.adminStatus)
	mux.HandleFunc("GET /api/finder/admin/users", a.adminUsers)
	mux.HandleFunc("GET /api/finder/admin/retention", a.adminRetention)
	mux.HandleFunc("GET /api/finder/avatar", a.avatar)
	a.mountBrowse(mux)
	a.mountWorkspace(mux)
	a.mountPrivatePreview(mux)
	a.mountSearch(mux)
	if a.gray() {
		mux.HandleFunc("GET /public/api/share/info", a.previewShareInfo)
		mux.HandleFunc("GET /public/api/resources", a.previewShareListing)
	} else {
		a.mountMutableRoutes(mux)
	}
	if a.mcpRoot != nil {
		a.mcpRoot.HandleFunc("/mcp", a.serveMCP)
		a.mountMCPAuth(a.mcpRoot, mux)
		a.mountMCPDownload(a.mcpRoot)
		a.mountMCPPurge(mux)
	}
	mux.HandleFunc("GET /public/static/site.webmanifest", a.manifest)
	mux.HandleFunc("GET /public/static/{asset...}", a.static)
	mux.HandleFunc("/", a.shell)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/public/api/") {
			w.Header().Set("Cache-Control", "private, no-store")
		}
		if strings.HasPrefix(r.URL.Path, "/api/auth/") {
			if r.Method != http.MethodGet && r.Method != http.MethodHead && !a.acceptOrigin(r, false) {
				fail(w, http.StatusForbidden, "origin rejected")
				return
			}
			if !a.limiter.allow("auth:"+a.clientIP(r), 100, time.Minute, a.clock()) {
				fail(w, http.StatusTooManyRequests, "too many authentication requests")
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func (a *App) mountMutableRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/auth/login", a.passwordLogin)
	mux.HandleFunc("POST /api/auth/password/change-required", a.passwordLogin)
	mux.HandleFunc("POST /api/auth/logout", a.logout)
	mux.HandleFunc("POST /api/auth/accounts/switch", a.switchAccount)
	a.proof.Mount(mux)
	mux.HandleFunc("PATCH /api/users", a.self)
	mux.HandleFunc("POST /api/finder/admin/users", a.adminCreate)
	mux.HandleFunc("PUT /api/finder/admin/users/{id}/scopes", a.adminSetScopes)
	mux.HandleFunc("DELETE /api/finder/admin/users/{id}", a.adminRemove)
	mux.HandleFunc("PUT /api/finder/admin/retention", a.adminSetRetention)
	mux.HandleFunc("PUT /api/finder/avatar", a.avatar)
	mux.HandleFunc("DELETE /api/finder/avatar", a.avatar)
	mux.HandleFunc("PATCH /api/finder/library", a.workspaceOpened)
	mux.HandleFunc("POST /api/resources/view-token", a.previewIssueView)
	a.mountJobs(mux)
	a.mountPublicPreview(mux)
	a.mountShareWrites(mux)
}

func (a *App) health(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		fail(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if err := a.db.Reader.PingContext(r.Context()); err != nil {
		a.log.Printf("health: %v", err)
		fail(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "ok"})
}

func (a *App) origin(r *http.Request) (string, error) {
	if a.public != nil {
		return canonicalOrigin(a.public), nil
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	u, err := url.Parse(scheme + "://" + r.Host)
	if err != nil || !validOrigin(u) || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid request host")
	}
	return canonicalOrigin(u), nil
}

func canonicalOrigin(u *url.URL) string {
	host := strings.ToLower(u.Host)
	if (u.Scheme == "https" && u.Port() == "443") || (u.Scheme == "http" && u.Port() == "80") {
		host = strings.TrimSuffix(host, ":"+u.Port())
	}
	return u.Scheme + "://" + host
}

func (a *App) acceptOrigin(r *http.Request, required bool) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	values := r.Header.Values("Origin")
	if len(values) == 0 {
		return !required
	}
	expected, err := a.origin(r)
	return err == nil && len(values) == 1 && values[0] == expected
}

package app

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"finder.local/backend/internal/httpdeadline"
)

const (
	webStaticPrefix = "/public/static/"
	webSharePrefix  = "/public/share/"
	webManifestName = "site.webmanifest"
	webIcon512      = "icons/pwa-icon-512.png"
)

type web struct {
	root  *os.Root
	shell *template.Template
}

func openWeb(dist string) (_ *web, err error) {
	root, err := os.OpenRoot(dist)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = root.Close()
		}
	}()
	file, info, err := openDistFile(root, "public/index.html")
	if err != nil {
		return nil, fmt.Errorf("open Finder shell template: %w", err)
	}
	defer file.Close()
	const maxTemplateSize = 1 << 20
	if info.Size() > maxTemplateSize {
		return nil, fmt.Errorf("Finder shell template exceeds %d bytes", maxTemplateSize)
	}
	source, err := io.ReadAll(io.LimitReader(file, maxTemplateSize+1))
	if err != nil {
		return nil, fmt.Errorf("read Finder shell template: %w", err)
	}
	if len(source) > maxTemplateSize {
		return nil, fmt.Errorf("Finder shell template exceeds %d bytes", maxTemplateSize)
	}
	shell, err := template.New("finder-shell").Parse(string(source))
	if err != nil {
		return nil, fmt.Errorf("parse Finder shell template: %w", err)
	}
	return &web{root: root, shell: shell}, nil
}

type webBootstrap struct {
	BaseURL           string   `json:"baseURL"`
	FinderUser        *profile `json:"finderUser"`
	PasswordAvailable bool     `json:"passwordAvailable"`
	ShareHash         string   `json:"shareHash"`
}

// webPage identifies document routes owned by the unmodified Finder client.
func webPage(requestPath string) (shareHash string, ok bool) {
	if requestPath == "/" {
		return "", true
	}
	if !strings.HasPrefix(requestPath, "/") || strings.ContainsAny(requestPath, "\\\x00") ||
		path.Clean(requestPath) != strings.TrimSuffix(requestPath, "/") {
		return "", false
	}
	if hash, found := strings.CutPrefix(requestPath, webSharePrefix); found {
		hash = strings.TrimSuffix(hash, "/")
		return hash, hash != "" && !strings.ContainsRune(hash, '/')
	}
	if strings.HasPrefix(requestPath, "/files/") {
		return "", true
	}
	switch strings.TrimSuffix(requestPath, "/") {
	case "/login", "/files", "/locations", "/recent", "/trash", "/tag":
		return "", true
	default:
		return "", false
	}
}

func (a *App) shell(w http.ResponseWriter, r *http.Request) {
	hash, ok := webPage(r.URL.Path)
	if !ok || a.web == nil {
		fail(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		fail(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	if a.gray() && hash != "" {
		if !strings.HasSuffix(r.URL.Path, "/") {
			a.failure(w, errNotFound)
			return
		}
		share, err := a.loadPreviewShare(r.Context(), hash)
		if err == nil {
			err = a.checkGrayShareRoot(r.Context(), share)
		}
		if err != nil {
			a.failure(w, err)
			return
		}
	}
	origin, err := a.origin(r)
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid request host")
		return
	}
	user, err := a.currentWebUser(r)
	if err != nil {
		a.failure(w, err)
		return
	}
	bootstrap, err := json.Marshal(webBootstrap{a.cfg.BaseURL, user, !a.gray(), hash})
	if err != nil {
		a.failure(w, err)
		return
	}
	static := strings.TrimSuffix(a.cfg.BaseURL, "/") + webStaticPrefix
	entry := a.cfg.BaseURL
	manifestURL := static + webManifestName
	if hash != "" {
		entry += strings.TrimPrefix(webSharePrefix, "/") + url.PathEscape(hash) + "/"
		manifestURL += "?" + url.Values{"start": {entry}}.Encode()
	}
	nonce := rand.Text()
	model := map[string]any{
		"htmlVars": map[string]string{
			"title":       a.cfg.Title,
			"description": a.cfg.Description,
			"image":       static + webIcon512,
			"url":         origin + entry,
			"favicon":     static + "favicon.svg",
			"manifestURL": manifestURL,
			"staticURL":   strings.TrimSuffix(static, "/"),
		},
		"cspNonce": nonce,
		// json.Marshal escapes <, > and &, preserving JSON in a script element.
		"globalVars": template.JS(bootstrap),
	}
	var html bytes.Buffer
	if err := a.web.shell.Execute(&html, model); err != nil {
		a.failure(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(html.Len()))
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'nonce-"+nonce+"' 'wasm-unsafe-eval'; "+
		"worker-src blob: 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; "+
		"media-src 'self' blob:; object-src 'none'; base-uri 'self'; frame-ancestors 'none'; form-action 'self'")
	if r.Method == http.MethodGet {
		_, _ = html.WriteTo(w)
	}
}

func (a *App) manifest(w http.ResponseWriter, r *http.Request) {
	if a.web == nil {
		fail(w, http.StatusNotFound, "not found")
		return
	}
	q := r.URL.Query()
	name := strings.TrimSpace(q.Get("name"))
	if name == "" {
		name = a.cfg.Title
	}
	description := strings.TrimSpace(q.Get("description"))
	if description == "" {
		description = a.cfg.Description
	}
	manifest := struct {
		Name        string              `json:"name"`
		ShortName   string              `json:"short_name"`
		Description string              `json:"description"`
		StartURL    string              `json:"start_url"`
		Scope       string              `json:"scope"`
		Display     string              `json:"display"`
		Icons       []map[string]string `json:"icons"`
	}{
		Name: name, ShortName: name, Description: description,
		StartURL: webManifestStart(a.cfg.BaseURL, q.Get("start")), Scope: a.cfg.BaseURL, Display: "standalone",
		Icons: []map[string]string{{
			"src":   a.cfg.BaseURL + strings.TrimPrefix(webStaticPrefix, "/") + webIcon512,
			"sizes": "512x512", "type": "image/png",
		}},
	}
	w.Header().Set("Content-Type", "application/manifest+json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	if r.Method == http.MethodGet {
		_ = json.NewEncoder(w).Encode(manifest)
	}
}

func webManifestStart(base, start string) string {
	u, err := url.Parse(start)
	if err != nil || !strings.HasPrefix(start, "/") || strings.HasPrefix(start, "//") ||
		u.Host != "" || u.Scheme != "" || u.Fragment != "" || u.RawPath != "" || !strings.HasPrefix(u.Path, base) {
		return base
	}
	if _, ok := webPage("/" + strings.TrimPrefix(u.Path, base)); !ok {
		return base
	}
	return u.RequestURI()
}

// Restrict the URL namespace independently of the files shipped inside dist.
// Both metadata for the build and the HTML template are internal inputs.
func webAsset(relative string) (file, contentType, cache string) {
	const revalidate = "public, max-age=3600"
	const immutable = "public, max-age=31536000, immutable"
	switch relative {
	case "favicon.svg", "img/icons/favicon.svg":
		return "img/icons/favicon.svg", "image/svg+xml", revalidate
	case "favicon.png", "img/icons/favicon.png", webIcon512:
		return "img/icons/favicon.png", "image/png", revalidate
	}
	parts := strings.Split(relative, "/")
	for _, part := range parts {
		if !webAssetName.MatchString(part) {
			return "", "", ""
		}
	}
	switch {
	case len(parts) == 2 && parts[0] == "assets":
		if contentType := webBundleType(parts[1]); contentType != "" {
			cache = revalidate
			if webHashedAsset.MatchString(parts[1]) {
				cache = immutable
			}
			return relative, contentType, cache
		}
	case len(parts) == 2 && parts[0] == "apple-icons":
		if path.Ext(parts[1]) == ".png" {
			return relative, "image/png", revalidate
		}
		if parts[1] == "icon-manifest.json" {
			return relative, "application/json", revalidate
		}
	case len(parts) == 4 && parts[0] == "pdfjs":
		if contentType := webPDFAssetType(parts[2], parts[3]); contentType != "" {
			return relative, contentType, immutable
		}
	}
	return "", "", ""
}

var (
	webAssetName   = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.-]*$`)
	webHashedAsset = regexp.MustCompile(`-[A-Za-z0-9_-]{8,}\.[A-Za-z0-9]+$`)
)

func webBundleType(name string) string {
	switch ext := path.Ext(name); ext {
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".css", ".png", ".svg", ".jpg", ".jpeg", ".webp", ".gif", ".avif", ".ico", ".wasm", ".woff", ".woff2", ".ttf", ".otf":
		return mime.TypeByExtension(ext)
	default:
		return ""
	}
}

func webPDFAssetType(bundle, name string) string {
	ext := path.Ext(name)
	switch bundle {
	case "cmaps":
		if ext == ".bcmap" {
			return "application/octet-stream"
		}
	case "standard_fonts":
		if ext == ".pfb" || ext == ".ttf" || ext == ".otf" {
			return "application/octet-stream"
		}
	case "wasm":
		if ext == ".wasm" || ext == ".js" || ext == ".mjs" {
			return webBundleType(name)
		}
	case "iccs":
		if ext == ".icc" {
			return "application/octet-stream"
		}
	default:
		return ""
	}
	if name == "LICENSE" || strings.HasPrefix(name, "LICENSE_") && ext == "" {
		return "text/plain; charset=utf-8"
	}
	return ""
}

func (a *App) static(w http.ResponseWriter, r *http.Request) {
	relative, underStatic := strings.CutPrefix(r.URL.Path, webStaticPrefix)
	if a.web == nil || !underStatic || r.URL.RawPath != "" {
		fail(w, http.StatusNotFound, "not found")
		return
	}
	name, contentType, cache := webAsset(relative)
	if name == "" {
		fail(w, http.StatusNotFound, "not found")
		return
	}
	file, info, err := openDistFile(a.web.root, name)
	if err != nil {
		fail(w, http.StatusNotFound, "not found")
		return
	}
	defer file.Close()
	w = httpdeadline.Download(w)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cache)
	if contentType == "image/svg+xml" {
		w.Header().Set("Content-Security-Policy", "sandbox")
	}
	if strings.HasPrefix(name, "assets/") && (strings.HasPrefix(contentType, "application/javascript") || strings.HasPrefix(contentType, "text/css")) {
		w.Header().Set("Vary", "Accept-Encoding")
		if r.Header.Get("Range") == "" && webAcceptsGzip(r.Header.Values("Accept-Encoding")) {
			if gz, gzInfo, err := openDistFile(a.web.root, name+".gz"); err == nil {
				defer gz.Close()
				w.Header().Set("Content-Encoding", "gzip")
				http.ServeContent(w, r, name, gzInfo.ModTime(), gz)
				return
			}
		}
	}
	http.ServeContent(w, r, name, info.ModTime(), file)
}

func webAcceptsGzip(headers []string) bool {
	wildcard := false
	for _, line := range headers {
		for _, coding := range strings.Split(line, ",") {
			name, parameter, _ := strings.Cut(coding, ";")
			name = strings.ToLower(strings.TrimSpace(name))
			if name != "gzip" && name != "*" {
				continue
			}
			allowed := true
			if parameter != "" {
				key, value, ok := strings.Cut(strings.TrimSpace(parameter), "=")
				q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				allowed = ok && strings.EqualFold(strings.TrimSpace(key), "q") && err == nil && q > 0 && q <= 1
			}
			if name == "gzip" {
				return allowed
			}
			wildcard = allowed
		}
	}
	return wildcard
}

// The external tree contains private build inputs alongside public files. Open
// every component through a pinned descriptor and refuse symbolic links.
func openDistFile(root *os.Root, name string) (*os.File, fs.FileInfo, error) {
	if !fs.ValidPath(name) || name == "." {
		return nil, nil, fs.ErrInvalid
	}
	dir, err := root.Open(".")
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = dir.Close() }()
	parts := strings.Split(name, "/")
	for _, part := range parts[:len(parts)-1] {
		fd, err := unix.Openat(int(dir.Fd()), part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, nil, err
		}
		_ = dir.Close()
		dir = os.NewFile(uintptr(fd), part)
	}
	fd, err := unix.Openat(int(dir.Fd()), parts[len(parts)-1], unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, nil, fs.ErrInvalid
	}
	return file, info, nil
}

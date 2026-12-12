package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const testWebTemplate = `<!doctype html><title>{{ .htmlVars.title }}</title>
<meta name="description" content="{{ .htmlVars.description }}">
<meta property="og:image" content="{{ .htmlVars.image }}">
<meta property="og:url" content="{{ .htmlVars.url }}">
<link rel="icon" href="{{ .htmlVars.favicon }}">
<link rel="manifest" href="{{ .htmlVars.manifestURL }}">
<script id="app-config" type="application/json">{{ .globalVars }}</script>
<script nonce="{{ .cspNonce }}">window.shellFixture = true;</script>
<main id="root"></main>
<script type="module" nonce="{{ .cspNonce }}" src="{{ .htmlVars.staticURL }}/assets/main-1234ABCD.js"></script>`

const testEntryAsset = "assets/main-1234ABCD.js"
const testEntryBytes = `export const app = "Finder";`

func TestWebShellMountsAndDeepLinks(t *testing.T) {
	for _, base := range []string{"/", "/finder/"} {
		t.Run(base, func(t *testing.T) {
			a, _ := newTestWebApp(t, base, "", time.Now)
			priorNonce := ""
			for _, relative := range []string{"", "login", "login/", "files/?source=Demo&path=%2FReport", "files/archive/", "trash/", "recent", "tag?tag=blue", "locations", "public/share/fixture-share/"} {
				res := webTestRequest(a, http.MethodGet, base+relative, nil)
				if res.Code != http.StatusOK {
					t.Fatalf("GET %s = %d: %s", base+relative, res.Code, res.Body)
				}
				if res.Header().Get("Cache-Control") != "private, no-store" || !strings.HasPrefix(res.Header().Get("Content-Type"), "text/html") {
					t.Fatalf("shell headers: %v", res.Header())
				}
				nonce := assertWebNonce(t, res)
				if nonce == priorNonce {
					t.Fatal("CSP nonce reused across responses")
				}
				priorNonce = nonce
				config := webTestConfig(t, res.Body.String())
				wantHash := ""
				if strings.HasPrefix(relative, "public/share/") {
					wantHash = "fixture-share"
					if !strings.Contains(res.Body.String(), "?start="+url.QueryEscape(base+relative)) {
						t.Fatalf("missing share manifest start URL: %s", res.Body)
					}
				}
				if config.BaseURL != base || config.FinderUser != nil || !config.PasswordAvailable || config.ShareHash != wantHash {
					t.Fatalf("unexpected app-config for %q: %+v", relative, config)
				}
				for _, want := range []string{
					"<title>Finder &lt;fixture&gt;</title>",
					`src="` + base + "public/static/" + testEntryAsset + `"`,
					`content="` + base + "public/static/" + webIcon512 + `"`,
					`content="http://example.com` + base,
				} {
					if !strings.Contains(res.Body.String(), want) {
						t.Errorf("missing %q in shell", want)
					}
				}
			}
			if base != "/" {
				res := webTestRequest(a, http.MethodGet, "/finder?source=Demo", nil)
				if res.Code != http.StatusPermanentRedirect || res.Header().Get("Location") != "/finder/?source=Demo" {
					t.Fatalf("base redirect: %d, location %q", res.Code, res.Header().Get("Location"))
				}
			}
			head := webTestRequest(a, http.MethodHead, base, nil)
			if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") == "" {
				t.Fatalf("HEAD shell: %d %v %q", head.Code, head.Header(), head.Body)
			}
			for _, relative := range []string{"api/no-such-route", "api/finder/no-such-route", "public/api/no-such-route", "mcp/no-such-route"} {
				for _, method := range []string{http.MethodGet, http.MethodPost} {
					res := webTestRequest(a, method, base+relative, nil)
					if res.Code != http.StatusNotFound || !strings.HasPrefix(res.Header().Get("Content-Type"), "application/json") {
						t.Errorf("%s %s = %d %s: %s", method, base+relative, res.Code, res.Header().Get("Content-Type"), res.Body)
					}
				}
			}
		})
	}
}

func TestWebShellCookieAndScriptJSON(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	a, _ := newTestWebApp(t, "/finder/", "", func() time.Time { return now })
	cookie := webTestLogin(t, a, "/finder/")
	res := webTestRequest(a, http.MethodGet, "/finder/", map[string]string{"Cookie": cookie.String()})
	if config := webTestConfig(t, res.Body.String()); config.FinderUser == nil || config.FinderUser.Username != "admin" {
		t.Fatalf("authenticated shell profile: %+v", config.FinderUser)
	}
	res = webTestRequest(a, http.MethodGet, "/finder/", map[string]string{"Authorization": "Bearer " + cookie.Value})
	if config := webTestConfig(t, res.Body.String()); config.FinderUser != nil {
		t.Fatalf("shell accepted Bearer as a Web Cookie: %+v", config.FinderUser)
	}
	now = now.Add(15 * 24 * time.Hour)
	res = webTestRequest(a, http.MethodGet, "/finder/", map[string]string{"Cookie": cookie.String()})
	if config := webTestConfig(t, res.Body.String()); config.FinderUser != nil {
		t.Fatalf("expired cookie profile: %+v", config.FinderUser)
	}
	const hash = `<img src=x onerror="fixture">&`
	res = webTestRequest(a, http.MethodGet, "/finder/public/share/"+url.PathEscape(hash)+"/", nil)
	if config := webTestConfig(t, res.Body.String()); config.ShareHash != hash || strings.Contains(res.Body.String(), hash) {
		t.Fatalf("share bootstrap escaping failed: %+v", config)
	}
}

func TestWebLogoutURLLoadsLoginShell(t *testing.T) {
	for _, base := range []string{"/", "/finder/"} {
		t.Run(base, func(t *testing.T) {
			a, _ := newTestWebApp(t, base, "", time.Now)
			cookie := webTestLogin(t, a, base)
			headers := map[string]string{"Cookie": cookie.Name + "=" + cookie.Value}
			res := webTestRequest(a, http.MethodPost, base+"api/auth/logout", headers)
			var reply struct {
				URL string `json:"logoutUrl"`
			}
			if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &reply) != nil || reply.URL != base+"login" {
				t.Fatalf("logout = %d: %s", res.Code, res.Body)
			}
			// Even a client that still presents the revoked cookie gets the login shell.
			res = webTestRequest(a, http.MethodGet, reply.URL, headers)
			if res.Code != http.StatusOK || res.Header().Get("Cache-Control") != "private, no-store" {
				t.Fatalf("GET %s = %d: %s", reply.URL, res.Code, res.Body)
			}
			if config := webTestConfig(t, res.Body.String()); config.BaseURL != base || config.FinderUser != nil {
				t.Fatalf("unexpected login bootstrap after logout: %+v", config)
			}
		})
	}
}

func TestWebManifestAndStatic(t *testing.T) {
	a, dist := newTestWebApp(t, "/finder/", "", time.Now)
	base := "/finder/public/static/"
	start := "/finder/public/share/synthetic-share-id/"
	query := url.Values{"start": {start}, "name": {"Fixture share"}, "description": {"Synthetic share"}}
	res := webTestRequest(a, http.MethodGet, base+webManifestName+"?"+query.Encode(), nil)
	var manifest struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Start       string `json:"start_url"`
		Scope       string `json:"scope"`
		Icons       []struct {
			Src string `json:"src"`
		} `json:"icons"`
	}
	if res.Code != http.StatusOK || res.Header().Get("Content-Type") != "application/manifest+json" ||
		json.Unmarshal(res.Body.Bytes(), &manifest) != nil || manifest.Name != "Fixture share" || manifest.Description != "Synthetic share" ||
		manifest.Start != start || manifest.Scope != "/finder/" || len(manifest.Icons) != 1 || manifest.Icons[0].Src != base+webIcon512 {
		t.Fatalf("manifest = %d %v: %s", res.Code, res.Header(), res.Body)
	}
	for _, start := range []string{"//example.org/finder/", "https://example.org/finder/", "/finder2/", "/finder/../", "/finder%2fpublic/share/hash/", "/finder/api/resources"} {
		res := webTestRequest(a, http.MethodGet, base+webManifestName+"?start="+url.QueryEscape(start), nil)
		if err := json.Unmarshal(res.Body.Bytes(), &manifest); err != nil || manifest.Start != "/finder/" {
			t.Fatalf("unsafe manifest start %q retained: %s (%v)", start, res.Body, err)
		}
	}
	for asset, contentType := range map[string]string{
		"favicon.svg": "image/svg+xml", webIcon512: "image/png", "apple-icons/finder-256.png": "image/png",
		"pdfjs/6.5.438/cmaps/example.bcmap":        "application/octet-stream",
		"pdfjs/6.5.438/standard_fonts/example.ttf": "application/octet-stream",
		"pdfjs/6.5.438/wasm/example.wasm":          "application/wasm",
		"pdfjs/6.5.438/iccs/example.icc":           "application/octet-stream",
	} {
		res := webTestRequest(a, http.MethodGet, base+asset, nil)
		if res.Code != http.StatusOK || res.Header().Get("Content-Type") != contentType || res.Body.Len() == 0 {
			t.Errorf("static GET %s: %d %v", asset, res.Code, res.Header())
		}
	}
	for value, expected := range map[string]string{"gzip": "gzip", "br, gzip;q=0.5": "gzip", "*;q=0.5": "gzip", "gzip;q=0, *;q=1": "", "br": ""} {
		res := webTestRequest(a, http.MethodGet, base+testEntryAsset, map[string]string{"Accept-Encoding": value})
		if res.Code != http.StatusOK || res.Header().Get("Content-Encoding") != expected || res.Header().Get("Vary") != "Accept-Encoding" ||
			!strings.Contains(res.Header().Get("Cache-Control"), "immutable") {
			t.Fatalf("static encoding %q: %d %v", value, res.Code, res.Header())
		}
		var content io.Reader = res.Body
		if expected == "gzip" {
			reader, err := gzip.NewReader(content)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			content = reader
		}
		if data, err := io.ReadAll(content); err != nil || string(data) != testEntryBytes {
			t.Fatalf("static bytes = %q (%v)", data, err)
		}
	}
	res = webTestRequest(a, http.MethodGet, base+testEntryAsset, map[string]string{"Range": "bytes=0-5", "Accept-Encoding": "gzip"})
	if res.Code != http.StatusPartialContent || res.Body.String() != "export" || res.Header().Get("Content-Encoding") != "" {
		t.Fatalf("static range: %d %v %q", res.Code, res.Header(), res.Body)
	}
	for filename, target := range map[string]string{
		"assets/alias.js": "../config.generated.yaml", "assets/external.js": filepath.Join(t.TempDir(), "unavailable.js"),
		"pdfjs/link": "6.5.438",
	} {
		if err := os.Symlink(target, filepath.Join(dist, filename)); err != nil {
			t.Fatal(err)
		}
	}
	for _, asset := range []string{"config.generated.yaml", ".vite/manifest.json", "public/index.html", "assets/", "assets/hidden.html", "assets/.hidden.js", "assets/missing.js", "assets/alias.js", "assets/external.js", "assets/main-1234ABCD.js.gz", "assets/%2e%2e/config.generated.yaml", "assets%2fmain-1234ABCD.js", "pdfjs/link/wasm/example.wasm", "pdfjs/6.5.438/private/secret.js"} {
		res := webTestRequest(a, http.MethodGet, base+asset, nil)
		if res.Code != http.StatusNotFound || !strings.HasPrefix(res.Header().Get("Content-Type"), "application/json") {
			t.Errorf("blocked static path %q = %d %s", asset, res.Code, res.Body)
		}
	}
}

func TestWebExternalDistribution(t *testing.T) {
	dist := os.Getenv("FINDER_TEST_WEB_DIST")
	if dist == "" {
		t.Skip("set FINDER_TEST_WEB_DIST to smoke-test an original Finder distribution")
	}
	for _, base := range []string{"/", "/finder/"} {
		t.Run(base, func(t *testing.T) {
			a, _ := newTestWebApp(t, base, dist, time.Now)
			res := webTestRequest(a, http.MethodGet, base+"files/?source=Demo&path=%2F", nil)
			if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "finderFirstDirectory") {
				t.Fatalf("original shell did not render the bootstrap: %d %s", res.Code, res.Body)
			}
			assertWebNonce(t, res)
			if config := webTestConfig(t, res.Body.String()); config.BaseURL != base || config.FinderUser != nil {
				t.Fatalf("unexpected original shell bootstrap: %+v", config)
			}
			entryPattern := regexp.MustCompile(`(?:src|href)="(` + regexp.QuoteMeta(base) + `public/static/[^"?]+)"`)
			paths := entryPattern.FindAllStringSubmatch(res.Body.String(), -1)
			if len(paths) < 4 {
				t.Fatalf("expected favicon, manifest, CSS and JS links, got %v", paths)
			}
			for _, match := range paths {
				res := webTestRequest(a, http.MethodGet, match[1], nil)
				if res.Code != http.StatusOK || res.Body.Len() == 0 {
					t.Errorf("original asset %q = %d", match[1], res.Code)
				}
			}
			for _, pattern := range []string{"cmaps/*.bcmap", "standard_fonts/*.ttf", "wasm/*.wasm", "iccs/*.icc"} {
				assets, err := filepath.Glob(filepath.Join(dist, "pdfjs", "*", pattern))
				if err != nil || len(assets) == 0 {
					t.Fatalf("no original PDF.js resource for %q: %v", pattern, err)
				}
				relative, err := filepath.Rel(dist, assets[0])
				if err != nil {
					t.Fatal(err)
				}
				res := webTestRequest(a, http.MethodGet, base+"public/static/"+filepath.ToSlash(relative), nil)
				if res.Code != http.StatusOK || res.Body.Len() == 0 {
					t.Errorf("original PDF.js resource %q = %d", relative, res.Code)
				}
			}
		})
	}
}

func newTestWebApp(t *testing.T, base, dist string, clock func() time.Time) (*App, string) {
	t.Helper()
	if dist == "" {
		dist = t.TempDir()
		for path, data := range map[string]string{
			"public/index.html": testWebTemplate, ".vite/manifest.json": "{}", "config.generated.yaml": "private",
			"img/icons/favicon.svg": "<svg></svg>", "img/icons/favicon.png": "png", "apple-icons/finder-256.png": "png",
			testEntryAsset: testEntryBytes, "assets/hidden.html": "private", "assets/.hidden.js": "private",
			"pdfjs/6.5.438/cmaps/example.bcmap": "map", "pdfjs/6.5.438/standard_fonts/example.ttf": "font",
			"pdfjs/6.5.438/wasm/example.wasm": "wasm", "pdfjs/6.5.438/iccs/example.icc": "icc", "pdfjs/6.5.438/private/secret.js": "private",
		} {
			writeWebFixture(t, filepath.Join(dist, path), []byte(data))
		}
		var compressed bytes.Buffer
		writer := gzip.NewWriter(&compressed)
		if _, err := io.WriteString(writer, testEntryBytes); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		writeWebFixture(t, filepath.Join(dist, testEntryAsset+".gz"), compressed.Bytes())
	}
	a, err := Open(context.Background(), Config{
		BaseURL: base, Database: filepath.Join(t.TempDir(), "finder.sqlite"), WebDist: dist,
		Title: "Finder <fixture>", Description: `Fixture "description"`,
		BootstrapAdmin: BootstrapAdmin{Username: "admin", PasswordEnv: "TEST_WEB_PASSWORD"},
		Sources:        []SourceConfig{{Name: "Demo", Files: t.TempDir(), ReadOnly: true}},
	}, Dependencies{Now: clock, LookupEnv: func(name string) (string, bool) { return "shell-fixture-password!", name == "TEST_WEB_PASSWORD" }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a, dist
}

func writeWebFixture(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func webTestRequest(a http.Handler, method, target string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, nil)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	return w
}

func webTestLogin(t *testing.T, a http.Handler, base string) *http.Cookie {
	t.Helper()
	res := webTestRequest(a, http.MethodPost, base+"api/auth/login?username=admin&session=finder-web", map[string]string{
		"X-Password": url.PathEscape("shell-fixture-password!"),
	})
	if res.Code != http.StatusNoContent {
		t.Fatalf("web login = %d: %s", res.Code, res.Body)
	}
	for _, cookie := range res.Result().Cookies() {
		if cookie.Name == mainCookie {
			return cookie
		}
	}
	t.Fatal("login did not issue a main cookie")
	return nil
}

func webTestConfig(t *testing.T, html string) webBootstrap {
	t.Helper()
	_, after, found := strings.Cut(html, `<script id="app-config" type="application/json">`)
	payload, _, closed := strings.Cut(after, "</script>")
	var keys map[string]json.RawMessage
	if !found || !closed || json.Unmarshal([]byte(payload), &keys) != nil || len(keys) != 4 {
		t.Fatalf("app-config should have four JSON keys: %q (%s)", payload, html)
	}
	for _, key := range []string{"baseURL", "finderUser", "passwordAvailable", "shareHash"} {
		if _, ok := keys[key]; !ok {
			t.Fatalf("missing app-config key %s in %q", key, payload)
		}
	}
	var result webBootstrap
	if err := json.Unmarshal([]byte(payload), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func assertWebNonce(t *testing.T, res *httptest.ResponseRecorder) string {
	t.Helper()
	nonces := regexp.MustCompile(`nonce="([A-Z2-7]+)"`).FindAllStringSubmatch(res.Body.String(), -1)
	csp := res.Header().Get("Content-Security-Policy")
	if len(nonces) != 2 || nonces[0][1] != nonces[1][1] || !strings.Contains(csp, "'nonce-"+nonces[0][1]+"'") || !strings.Contains(csp, "worker-src blob:") {
		t.Fatalf("unexpected CSP or script nonces: %q %v", csp, nonces)
	}
	return nonces[0][1]
}

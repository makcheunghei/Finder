package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTrustedProxiesConfig(t *testing.T) {
	var cfg Config
	err := json.Unmarshal([]byte(`{"database":"fixture.sqlite","trustedProxies":["192.0.2.11","2001:db8::/32","::ffff:198.51.100.0/120","::ffff:203.0.113.1"]}`), &cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"192.0.2.11/32", "2001:db8::/32", "198.51.100.0/24", "203.0.113.1/32"} {
		if got := cfg.trustedProxyPrefixes[i].String(); got != want {
			t.Errorf("trusted proxy %d = %s, want %s", i, got, want)
		}
	}

	for _, invalid := range []string{
		"", "proxy.invalid", " 192.0.2.11", "192.0.2.11:443", "192.0.2.11/33",
		"192.0.2.11/24", "2001:db8::1/32", "2001:db8::/129",
		"fe80::1%en0", "[2001:db8::1]", "fe80::1%en0/128",
	} {
		t.Run(invalid, func(t *testing.T) {
			cfg := Config{Database: "fixture.sqlite", TrustedProxies: []string{"192.0.2.11", invalid}}
			if _, err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "trustedProxies[1]") {
				t.Fatalf("expected an indexed configuration error, got %v", err)
			}
		})
	}
}

func TestClientIPTrustsOnlyRightmostProxyChain(t *testing.T) {
	const proxy = "192.0.2.11:443"
	trusted := Config{Database: "fixture.sqlite", TrustedProxies: []string{
		"192.0.2.0/24", "2001:db8:1::/48", "::ffff:198.51.100.100/128",
	}}
	if _, err := trusted.validate(); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		peer  string
		xff   []string
		trust bool
		want  string
	}{
		{"no trust configured", proxy, []string{"203.0.113.4"}, false, "192.0.2.11"},
		{"direct peer cannot assert a trusted intermediary", "203.0.113.9:444", []string{"203.0.113.4, 192.0.2.10"}, true, "203.0.113.9"},
		{"trusted proxy without XFF", proxy, nil, true, "192.0.2.11"},
		{"one hop", proxy, []string{"\t203.0.113.4 "}, true, "203.0.113.4"},
		{"rightmost untrusted hop wins", proxy, []string{"203.0.113.3, 2001:db8:2::5, 192.0.2.10"}, true, "2001:db8:2::5"},
		{"repeated lines and mixed families", "[2001:db8:1::10]:443", []string{"203.0.113.3, 203.0.113.4", "192.0.2.10, 2001:db8:1::3"}, true, "203.0.113.4"},
		{"all hops trusted", proxy, []string{"192.0.2.100, 2001:db8:1::3"}, true, "192.0.2.11"},
		{"mapped proxy and client normalize", "[::ffff:198.51.100.100]:443", []string{"::ffff:203.0.113.4, ::ffff:192.0.2.10"}, true, "203.0.113.4"},
		{"plain IP peer", "192.0.2.11", []string{"203.0.113.4"}, true, "203.0.113.4"},
		{"scoped peer cannot forward", "[2001:db8:1::10%en0]:443", []string{"203.0.113.4"}, true, "2001:db8:1::10"},
		{"malformed peer cannot forward", "192.0.2.11:bad", []string{"203.0.113.4"}, true, "unknown"},
		{"malformed rightmost entry", proxy, []string{"203.0.113.4, proxy.invalid"}, true, "192.0.2.11"},
		{"malformed entry left of the client", proxy, []string{"proxy.invalid", "203.0.113.4"}, true, "192.0.2.11"},
		{"empty entry", proxy, []string{"203.0.113.4,,192.0.2.10"}, true, "192.0.2.11"},
		{"empty field line", proxy, []string{"203.0.113.4", ""}, true, "192.0.2.11"},
		{"forwarded host and port rejected", proxy, []string{"203.0.113.4:443"}, true, "192.0.2.11"},
		{"forwarded zone rejected", proxy, []string{"fe80::1%en0"}, true, "192.0.2.11"},
		{"line break is not header whitespace", proxy, []string{"203.0.113.4\n"}, true, "192.0.2.11"},
	} {
		t.Run(test.name, func(t *testing.T) {
			a := &App{}
			if test.trust {
				a.cfg = trusted
			}
			req := &http.Request{RemoteAddr: test.peer, Header: http.Header{
				"X-Forwarded-For": test.xff, "X-Real-Ip": {"203.0.113.2"}, "Forwarded": {"for=203.0.113.2"},
			}}
			if got := a.clientIP(req); got != test.want {
				t.Fatalf("client IP = %q, want %q", got, test.want)
			}
		})
	}
}

func TestTrustedProxyRateLimitBuckets(t *testing.T) {
	now := time.Unix(1800000000, 0)
	a, err := Open(t.Context(), Config{
		Database:       filepath.Join(t.TempDir(), "finder.sqlite"),
		TrustedProxies: []string{"192.0.2.11"},
		BootstrapAdmin: BootstrapAdmin{Username: "admin", PasswordEnv: "FIXTURE_PASSWORD"},
	}, Dependencies{
		Now:       func() time.Time { return now },
		LookupEnv: func(string) (string, bool) { return "fixture-only-password", true },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	const blocked, allowed = "203.0.113.4", "203.0.113.5"
	for _, test := range []struct {
		key           string
		max           int
		allowedStatus int
		status        func(*http.Request) int
	}{
		{"auth:", 100, http.StatusOK, func(r *http.Request) int {
			w := httptest.NewRecorder()
			a.ServeHTTP(w, r)
			return w.Code
		}},
		{"password-ip:", 25, http.StatusOK, func(r *http.Request) int {
			release, allowed := a.reservePassword(r, "fixture-user")
			if !allowed {
				return http.StatusTooManyRequests
			}
			release()
			return http.StatusOK
		}},
		{"mcp-oauth:register:", 100, http.StatusOK, func(r *http.Request) int {
			w := httptest.NewRecorder()
			a.mcpOAuthStart(w, r, "register")
			return w.Code
		}},
		{"share-password:", 60, http.StatusUnauthorized, func(r *http.Request) int {
			r.Header.Set("X-SHARE-PASSWORD", "fixture-password")
			err := a.acceptPreviewShare(httptest.NewRecorder(), r, previewShare{passwordHash: "invalid fixture hash"})
			switch {
			case errors.Is(err, errUnauthorized):
				return http.StatusUnauthorized
			case errors.Is(err, errRateLimit):
				return http.StatusTooManyRequests
			default:
				return http.StatusInternalServerError
			}
		}},
	} {
		t.Run(test.key, func(t *testing.T) {
			// Seed a full bucket so each probe only makes one in-process request.
			full := window{count: test.max, start: now, end: now.Add(time.Minute)}
			a.limiter.keys[test.key+blocked] = full
			a.limiter.keys[test.key+"192.0.2.11"] = full
			request := func(peer, xff string) *http.Request {
				r := httptest.NewRequest(http.MethodGet, "/api/auth/accounts", nil)
				r.RemoteAddr = peer
				r.Header.Set("X-Forwarded-For", xff)
				return r
			}
			if got := test.status(request("192.0.2.11:30001", allowed+", "+blocked)); got != http.StatusTooManyRequests {
				t.Fatalf("forged leftmost entry: status %d, want 429", got)
			}
			if got := test.status(request("192.0.2.11:30002", allowed)); got != test.allowedStatus {
				t.Fatalf("different client on the same proxy: status %d, want %d", got, test.allowedStatus)
			}
			if got := test.status(request(blocked+":30003", allowed)); got != http.StatusTooManyRequests {
				t.Fatalf("untrusted peer with XFF: status %d, want 429", got)
			}
			if got := test.status(request("192.0.2.11:30004", allowed+",")); got != http.StatusTooManyRequests {
				t.Fatalf("malformed XFF should use the proxy peer bucket: status %d, want 429", got)
			}
		})
	}
}

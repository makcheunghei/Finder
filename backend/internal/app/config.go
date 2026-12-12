package app

import (
	"errors"
	"fmt"
	"log"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"time"
)

type Config struct {
	Listen         string         `json:"listen"`
	BaseURL        string         `json:"baseURL"`
	PublicURL      string         `json:"publicURL"`
	Database       string         `json:"database"`
	WebDist        string         `json:"webDist"`
	Title          string         `json:"title"`
	Description    string         `json:"description"`
	TrustedProxies []string       `json:"trustedProxies,omitempty"`
	BootstrapAdmin BootstrapAdmin `json:"bootstrapAdmin"`
	Sources        []SourceConfig `json:"sources"`
	MCP            MCPConfig      `json:"mcp"`

	trustedProxyPrefixes []netip.Prefix
}

type MCPConfig struct {
	Enabled               bool     `json:"enabled"`
	ResourceURL           string   `json:"resourceURL,omitempty"`
	ExclusiveWriteSources []string `json:"exclusiveWriteSources"`
}

type BootstrapAdmin struct {
	Username       string `json:"username"`
	PasswordEnv    string `json:"passwordEnv"`
	ChangeRequired bool   `json:"changeRequired"`
	RequireTOTP    bool   `json:"requireTOTP"`
}

type SourceConfig struct {
	Name     string `json:"name"`
	Files    string `json:"files"`
	Trash    string `json:"trash"`
	ReadOnly bool   `json:"readOnly"`
}

type Dependencies struct {
	Now       func() time.Time
	Logger    *log.Logger
	LookupEnv func(string) (string, bool)
}

func (cfg *Config) validate() (*url.URL, error) {
	if cfg.Database == "" {
		return nil, errors.New("database path is required")
	}
	proxies, err := parseTrustedProxies(cfg.TrustedProxies)
	if err != nil {
		return nil, err
	}
	cfg.trustedProxyPrefixes = proxies
	if cfg.BaseURL == "" {
		cfg.BaseURL = "/"
	}
	if !strings.HasPrefix(cfg.BaseURL, "/") || strings.HasPrefix(cfg.BaseURL, "//") ||
		strings.ContainsAny(cfg.BaseURL, "%?#\\{}") ||
		path.Clean(cfg.BaseURL) != strings.TrimSuffix(cfg.BaseURL, "/") && cfg.BaseURL != "/" {
		return nil, errors.New("baseURL must be a canonical absolute path")
	}
	if !strings.HasSuffix(cfg.BaseURL, "/") {
		cfg.BaseURL += "/"
	}
	base, err := url.Parse(cfg.BaseURL)
	if err != nil || base.EscapedPath() != cfg.BaseURL {
		return nil, errors.New("baseURL contains unsupported characters")
	}
	if cfg.Title == "" {
		cfg.Title = "Finder"
	}
	names := make(map[string]bool, len(cfg.Sources))
	for _, source := range cfg.Sources {
		if strings.TrimSpace(source.Name) != source.Name || source.Name == "" ||
			strings.ContainsAny(source.Name, ",:/\\\x00") || names[source.Name] || source.Files == "" {
			return nil, fmt.Errorf("invalid or duplicate source %q", source.Name)
		}
		names[source.Name] = true
	}
	exclusive := make(map[string]bool, len(cfg.MCP.ExclusiveWriteSources))
	for _, name := range cfg.MCP.ExclusiveWriteSources {
		if !names[name] || exclusive[name] {
			return nil, fmt.Errorf("invalid or duplicate MCP exclusive write source %q", name)
		}
		exclusive[name] = true
	}
	if cfg.PublicURL == "" {
		if cfg.MCP.Enabled {
			return nil, errors.New("MCP requires an HTTPS publicURL")
		}
		return nil, nil
	}
	public, err := url.Parse(cfg.PublicURL)
	if err != nil || !validOrigin(public) || public.RawQuery != "" || public.ForceQuery ||
		public.Fragment != "" || public.RawPath != "" ||
		public.Path != cfg.BaseURL && public.Path != strings.TrimSuffix(cfg.BaseURL, "/") {
		return nil, errors.New("publicURL must be an HTTP(S) URL matching baseURL")
	}
	if cfg.MCP.Enabled && public.Scheme != "https" {
		return nil, errors.New("MCP requires an HTTPS publicURL")
	}
	if cfg.MCP.Enabled {
		resource := canonicalOrigin(public) + "/mcp"
		if cfg.MCP.ResourceURL != "" && cfg.MCP.ResourceURL != resource {
			return nil, errors.New("mcp.resourceURL must match the HTTPS publicURL origin followed by /mcp")
		}
		cfg.MCP.ResourceURL = resource
	}
	return public, nil
}

func parseTrustedProxies(values []string) ([]netip.Prefix, error) {
	proxies := make([]netip.Prefix, 0, len(values))
	for i, value := range values {
		if ip, err := netip.ParseAddr(value); err == nil && ip.Zone() == "" {
			ip = ip.Unmap()
			proxies = append(proxies, netip.PrefixFrom(ip, ip.BitLen()))
			continue
		}
		prefix, err := netip.ParsePrefix(value)
		if err != nil || prefix != prefix.Masked() {
			return nil, fmt.Errorf("trustedProxies[%d] must be an IP or canonical CIDR", i)
		}
		if prefix.Addr().Is4In6() {
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}
		proxies = append(proxies, prefix)
	}
	return proxies, nil
}

func validOrigin(u *url.URL) bool {
	return (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil &&
		!strings.ContainsAny(u.Host, " \\%@")
}

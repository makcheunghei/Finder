package settings

import (
	"fmt"
	"net/url"
	"strings"
)

type MCP struct {
	Enabled                 bool     `json:"enabled" yaml:"enabled"`
	ResourceURL             string   `json:"resourceURL" yaml:"resourceURL"`
	Issuer                  string   `json:"issuer" yaml:"issuer"`
	IntrospectionURL        string   `json:"introspectionURL" yaml:"introspectionURL"`
	IntrospectionClientID   string   `json:"introspectionClientID" yaml:"introspectionClientID"`
	IntrospectionSecretFile string   `json:"introspectionSecretFile" yaml:"introspectionSecretFile"`
	GrantsFile              string   `json:"grantsFile" yaml:"grantsFile"`
	ExclusiveWriteSources   []string `json:"exclusiveWriteSources" yaml:"exclusiveWriteSources"`
}

func (c MCP) Validate() error {
	if !c.Enabled {
		return nil
	}
	resource, err := parseMCPHTTPSURL("resourceURL", c.ResourceURL)
	if err != nil {
		return err
	}
	if resource.Path != "/mcp" || resource.RawPath != "" {
		return fmt.Errorf("mcp.resourceURL must use the /mcp path")
	}
	if !c.LocalAuthEnabled() {
		if _, err := parseMCPHTTPSURL("issuer", c.Issuer); err != nil {
			return err
		}
		if _, err := parseMCPHTTPSURL("introspectionURL", c.IntrospectionURL); err != nil {
			return err
		}
		if strings.TrimSpace(c.IntrospectionClientID) == "" || strings.TrimSpace(c.IntrospectionSecretFile) == "" || strings.TrimSpace(c.GrantsFile) == "" {
			return fmt.Errorf("external MCP OAuth requires introspectionClientID, introspectionSecretFile and grantsFile")
		}
	}
	seen := make(map[string]bool, len(c.ExclusiveWriteSources))
	for _, source := range c.ExclusiveWriteSources {
		if strings.TrimSpace(source) != source || source == "" || seen[source] {
			return fmt.Errorf("mcp.exclusiveWriteSources must contain unique non-empty Finder source names")
		}
		seen[source] = true
	}
	return nil
}

func parseMCPHTTPSURL(name, value string) (*url.URL, error) {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.ForceQuery ||
		u.RawQuery != "" || u.Fragment != "" || u.User != nil || strings.ContainsAny(value, "#\r\n") {
		return nil, fmt.Errorf("mcp.%s must be an absolute HTTPS URL without credentials, query or fragment", name)
	}
	return u, nil
}

// LocalAuthEnabled selects Finder-issued OAuth and personal tokens only when no
// external OAuth settings are present. Call Validate before starting either mode.
func (c MCP) LocalAuthEnabled() bool {
	return c.Enabled && c.Issuer == "" && c.IntrospectionURL == "" && c.IntrospectionClientID == "" &&
		c.IntrospectionSecretFile == "" && c.GrantsFile == ""
}

// AuthorizationIssuer returns the issuer advertised in protected resource metadata.
func (c MCP) AuthorizationIssuer() string {
	if !c.LocalAuthEnabled() {
		return c.Issuer
	}
	resource, err := parseMCPHTTPSURL("resourceURL", c.ResourceURL)
	if err != nil {
		return ""
	}
	return resource.Scheme + "://" + resource.Host
}

// ConditionalWritesEnabled activates the Finder mutation interlock.
func (c MCP) ConditionalWritesEnabled() bool {
	return c.Enabled && len(c.ExclusiveWriteSources) > 0
}

package main

import (
	"fmt"
	"net/url"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

type config struct {
	StateDir string `yaml:"state_dir"`
	ReadOnly bool   `yaml:"read_only"`
	// MaxConcurrency bounds simultaneous chat requests per credential.
	// Doubao Work triggers risk controls on parallel conversations per account,
	// so the default is 1.
	MaxConcurrency int `yaml:"max_concurrency"`
	// ClientVersion is the Doubao CLI version sent to Passport and model-catalog
	// endpoints so Doubao returns the full office model roster.
	ClientVersion string `yaml:"client_version"`
	// PublicBaseURL optionally prepends a full http(s) origin/path or a
	// root-relative path prefix (such as /api/v1/plugin-host or /cpa) to the
	// QR sign-in page URL when CPA is behind a reverse proxy or OMC host.
	PublicBaseURL string `yaml:"public_base_url"`
	// ExcludeModels hides matching model IDs or keys from model discovery.
	ExcludeModels []string `yaml:"exclude_models"`
}

var configMu sync.RWMutex
var currentConfig = defaults()

func defaults() config {
	return config{
		MaxConcurrency: 1,
		ClientVersion:  defaultClientVersion,
	}
}

func getConfig() config {
	configMu.RLock()
	defer configMu.RUnlock()
	out := currentConfig
	if len(currentConfig.ExcludeModels) > 0 {
		out.ExcludeModels = append([]string(nil), currentConfig.ExcludeModels...)
	}
	return out
}

func configure(raw []byte) error {
	c := defaults()
	if len(raw) > 0 {
		if err := yaml.Unmarshal(raw, &c); err != nil {
			return fmt.Errorf("invalid plugin configuration")
		}
	}
	if c.MaxConcurrency < 1 || c.MaxConcurrency > 10 {
		return fmt.Errorf("invalid doubaowork plugin configuration: max_concurrency must be 1-10")
	}
	c.ClientVersion = strings.TrimSpace(c.ClientVersion)
	if c.ClientVersion == "" || len(c.ClientVersion) > 32 || strings.ContainsAny(c.ClientVersion, "\r\n\t ") {
		return fmt.Errorf("invalid doubaowork plugin configuration: client_version must be a short version string")
	}
	pub, ok := normalizePublicBaseURL(c.PublicBaseURL)
	if !ok {
		return fmt.Errorf("invalid doubaowork plugin configuration: public_base_url must be an http(s) URL or root-relative path prefix")
	}
	c.PublicBaseURL = pub
	if len(c.ExcludeModels) > 0 {
		cleaned := make([]string, 0, len(c.ExcludeModels))
		for _, item := range c.ExcludeModels {
			item = strings.TrimSpace(item)
			if item != "" {
				cleaned = append(cleaned, item)
			}
		}
		c.ExcludeModels = cleaned
	}
	if err := loadJournal(c.StateDir); err != nil {
		return err
	}
	configMu.Lock()
	currentConfig = c
	configMu.Unlock()
	return nil
}

// normalizePublicBaseURL validates an optional base prefix for the QR sign-in
// page URL. It accepts either an absolute http(s) URL (with optional subpath)
// or a root-relative path prefix such as /api/v1/plugin-host or /cpa, and
// rejects protocol-relative URLs, credentials, queries, fragments, and dot
// segments.
func normalizePublicBaseURL(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", true
	}
	for _, r := range raw {
		if r <= 0x20 || r == 0x7f || r == '\\' {
			return "", false
		}
	}
	if strings.HasPrefix(raw, "/") {
		if strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "?#") {
			return "", false
		}
		trimmed := strings.TrimRight(raw, "/")
		if trimmed == "" {
			return "", true
		}
		if !validPathPrefix(trimmed) {
			return "", false
		}
		return trimmed, true
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	if trimmedPath := strings.TrimRight(u.Path, "/"); trimmedPath != "" && !validPathPrefix(trimmedPath) {
		return "", false
	}
	return strings.TrimRight(u.String(), "/"), true
}

func validPathPrefix(p string) bool {
	if !strings.HasPrefix(p, "/") || strings.Contains(p, "//") {
		return false
	}
	for _, seg := range strings.Split(p[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

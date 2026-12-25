package searchai

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"agy-byom/internal/config"
)

const (
	ProviderID   = "google-search-ai"
	ProviderName = "Google Search AI Mode"
	ModelID      = "google-search-ai-mode"
	ModelAlias   = "google-search-ai"
	DefaultCDP   = "http://127.0.0.1:9222"

	// CatalogContextWindow is deliberately much larger than the browser prompt
	// budget. Antigravity refuses to serialize agent trajectories for small
	// catalog windows before the bridge gets a chance to compact the prompt.
	CatalogContextWindow = 200000
	LegacyContextWindow  = 32000
)

func NormalizeCDPURL(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		trimmed = DefaultCDP
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid Chrome CDP URL: %w", err)
	}
	if u.Scheme != "http" {
		return "", errors.New("Chrome CDP URL must use http://")
	}
	host := strings.ToLower(u.Hostname())
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return "", fmt.Errorf("Chrome CDP URL must target loopback (127.0.0.1, localhost, or ::1), got %q", u.Hostname())
	}
	if u.Port() == "" {
		return "", errors.New("Chrome CDP URL must include a port (e.g. http://127.0.0.1:9222)")
	}
	return u.Scheme + "://" + u.Host, nil
}

func ResolveCDPURL(cfg config.Config, override string) (string, error) {
	if strings.TrimSpace(override) != "" {
		return NormalizeCDPURL(override)
	}
	for _, p := range cfg.Providers {
		if p.ID == ProviderID && strings.TrimSpace(p.BaseURL) != "" {
			return NormalizeCDPURL(p.BaseURL)
		}
	}
	return DefaultCDP, nil
}

func BuildProviderConfig(cdpURL string, emulated []string) config.ProviderConfig {
	return config.ProviderConfig{
		ID:       ProviderID,
		Name:     ProviderName,
		Enabled:  true,
		API:      "openai-compatible",
		BaseURL:  cdpURL,
		AuthType: "none",
		Source:   "manual",
		Models: []config.ModelConfig{{
			EmulatedTools: emulated,
			ID:            ModelID,
			Alias:         ModelAlias,
			Name:          ProviderName,
			Enabled:       true,
			Inputs:        []string{"text"},
			ContextWindow: CatalogContextWindow,
			MaxTokens:     8192,
			DefaultMaxOut: 4096,
			SupportsTools: len(emulated) > 0,
		}},
	}
}

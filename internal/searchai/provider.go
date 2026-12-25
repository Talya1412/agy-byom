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

	VariantHydrogen = "Hydrogen"
	VariantHelium   = "Helium"
	VariantNeon     = "Neon"
	VariantCarbon   = "Carbon"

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

func defaultModelConfig(variant, suffix, aliasSuffix string, emulated []string) config.ModelConfig {
	id := ModelID
	alias := ModelAlias
	if suffix != "" {
		id += "-" + suffix
		alias += "-" + aliasSuffix
	}
	return config.ModelConfig{
		EmulatedTools: append([]string(nil), emulated...),
		ID:            id,
		Alias:         alias,
		Name:          ProviderName + " " + variant,
		Enabled:       true,
		Inputs:        []string{"text"},
		ContextWindow: CatalogContextWindow,
		MaxTokens:     8192,
		DefaultMaxOut: 4096,
		SupportsTools: len(emulated) > 0,
	}
}

func DefaultModelConfigs(emulated []string) []config.ModelConfig {
	return []config.ModelConfig{
		defaultModelConfig(VariantHydrogen, "", "", emulated),
		defaultModelConfig(VariantHelium, "helium", "helium", emulated),
		defaultModelConfig(VariantNeon, "neon", "neon", emulated),
		defaultModelConfig(VariantCarbon, "carbon", "carbon", emulated),
	}
}

func NormalizeVariant(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "helium":
		return VariantHelium
	case "neon":
		return VariantNeon
	case "carbon":
		return VariantCarbon
	default:
		return VariantHydrogen
	}
}

func VariantForModelConfig(model config.ModelConfig) string {
	for _, text := range []string{model.ID, model.Alias, model.Name} {
		lower := strings.ToLower(text)
		for _, variant := range []string{VariantCarbon, VariantNeon, VariantHelium} {
			if strings.Contains(lower, strings.ToLower(variant)) {
				return variant
			}
		}
	}
	return VariantHydrogen
}

func normalizeModel(model *config.ModelConfig, emulated []string) {
	model.EmulatedTools = append([]string(nil), emulated...)
	model.SupportsTools = len(emulated) > 0
	// The browser bridge has no thinking-effort control; advertising reasoning
	// variants makes Antigravity offer levels it cannot honor.
	model.Reasoning = false
	model.Thinking = config.ThinkingConfig{}
	if model.ContextWindow == 0 || model.ContextWindow == LegacyContextWindow {
		model.ContextWindow = CatalogContextWindow
	}
	if len(model.Inputs) == 0 {
		model.Inputs = []string{"text"}
	}
	if model.MaxTokens == 0 {
		model.MaxTokens = 8192
	}
	if model.DefaultMaxOut == 0 {
		model.DefaultMaxOut = 4096
	}
}

func MergeModelCatalog(existing []config.ModelConfig, emulated []string) []config.ModelConfig {
	out := append([]config.ModelConfig(nil), existing...)
	// Every model in this provider is executed by the same browser bridge, even
	// when the user renames both its ID and alias. Apply emulation changes before
	// catalog matching so turning emulation off cannot leave a renamed entry armed.
	for i := range out {
		normalizeModel(&out[i], emulated)
	}
	for _, def := range DefaultModelConfigs(emulated) {
		idx := -1
		for i := range out {
			if strings.EqualFold(out[i].ID, def.ID) {
				idx = i
				break
			}
		}
		if idx < 0 {
			for i := range out {
				if strings.EqualFold(out[i].Alias, def.Alias) {
					idx = i
					break
				}
			}
		}
		if idx >= 0 {
			continue
		}
		out = append(out, def)
	}
	return out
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
		Models:   DefaultModelConfigs(emulated),
	}
}

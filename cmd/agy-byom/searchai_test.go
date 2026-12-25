package main

import (
	"path/filepath"
	"strings"
	"testing"

	"agy-byom/internal/config"
)

func TestPrintUsageListsSearchAICommand(t *testing.T) {
	stdout, _ := captureSyncCommandOutput(t, func() error {
		printUsage()
		return nil
	})
	if !strings.Contains(stdout, "search-ai <add|remove|launch|stop|status>") {
		t.Errorf("usage does not contain search-ai command: %s", stdout)
	}
}

func TestSearchAIAddAndRemove(t *testing.T) {
	home := t.TempDir()
	isolateSyncCommandEnvironment(t, home)
	cfgPath := filepath.Join(home, "config.json")

	stdout, _ := captureSyncCommandOutput(t, func() error {
		return cmdSearchAI([]string{"add", "--config", cfgPath, "--cdp-url", "http://127.0.0.1:9333/", "--emulate-tools=false"})
	})
	if !strings.Contains(stdout, "http://127.0.0.1:9333") {
		t.Fatalf("unexpected add output: %s", stdout)
	}

	store, err := config.NewStore(cfgPath)
	if err != nil {
		t.Fatalf("open vault: %v", err)
	}
	cfg := store.Get()
	var found *config.ProviderConfig
	for i := range cfg.Providers {
		if cfg.Providers[i].ID == searchAIProviderID {
			found = &cfg.Providers[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected %s provider in vault", searchAIProviderID)
	}
	if found.BaseURL != "http://127.0.0.1:9333" {
		t.Fatalf("BaseURL = %q, want http://127.0.0.1:9333", found.BaseURL)
	}
	if len(found.Models) != 4 || len(found.Models[0].EmulatedTools) != 0 || found.Models[0].SupportsTools {
		t.Fatalf("expected 4 variant models with no emulated tools, got %+v", found.Models)
	}

	_, _ = captureSyncCommandOutput(t, func() error {
		return cmdSearchAI([]string{"remove", "--config", cfgPath})
	})
	store2, err := config.NewStore(cfgPath)
	if err != nil {
		t.Fatalf("reopen vault: %v", err)
	}
	for _, p := range store2.Get().Providers {
		if p.ID == searchAIProviderID {
			t.Fatalf("expected %s provider to be removed", searchAIProviderID)
		}
	}
}

func TestSearchAIAddDefaultEmulatesAntigravityTools(t *testing.T) {
	home := t.TempDir()
	isolateSyncCommandEnvironment(t, home)
	cfgPath := filepath.Join(home, "config.json")

	if err := cmdSearchAI([]string{"add", "--config", cfgPath, "--json"}); err != nil {
		t.Fatalf("add: %v", err)
	}
	store, err := config.NewStore(cfgPath)
	if err != nil {
		t.Fatalf("open vault: %v", err)
	}
	for _, p := range store.Get().Providers {
		if p.ID != searchAIProviderID || len(p.Models) == 0 {
			continue
		}
		got := strings.Join(p.Models[0].EmulatedTools, ",")
		if !p.Models[0].SupportsTools {
			t.Fatalf("SupportsTools = false with emulation enabled")
		}
		if got != "*" {
			t.Fatalf("EmulatedTools = %q", got)
		}
		return
	}
	t.Fatalf("expected %s provider", searchAIProviderID)
}

func TestSearchAIAddPreservesVariantCustomization(t *testing.T) {
	home := t.TempDir()
	isolateSyncCommandEnvironment(t, home)
	cfgPath := filepath.Join(home, "config.json")

	if err := cmdSearchAI([]string{"add", "--config", cfgPath, "--json"}); err != nil {
		t.Fatalf("initial add: %v", err)
	}
	store, err := config.NewStore(cfgPath)
	if err != nil {
		t.Fatalf("open vault: %v", err)
	}
	cfg := store.Get()
	for i := range cfg.Providers {
		if cfg.Providers[i].ID != searchAIProviderID {
			continue
		}
		cfg.Providers[i].Name = "Custom Search"
		for j := range cfg.Providers[i].Models {
			if cfg.Providers[i].Models[j].ID == "google-search-ai-mode-helium" {
				cfg.Providers[i].Models[j].Enabled = false
				cfg.Providers[i].Models[j].Alias = "custom-helium"
			}
		}
	}
	if err := store.Save(cfg); err != nil {
		t.Fatalf("save customization: %v", err)
	}

	if err := cmdSearchAI([]string{"add", "--config", cfgPath, "--cdp-url", "http://127.0.0.1:9444", "--json"}); err != nil {
		t.Fatalf("update add: %v", err)
	}
	store, err = config.NewStore(cfgPath)
	if err != nil {
		t.Fatalf("reopen vault: %v", err)
	}
	for _, p := range store.Get().Providers {
		if p.ID != searchAIProviderID {
			continue
		}
		if p.BaseURL != "http://127.0.0.1:9444" || p.Name != "Custom Search" {
			t.Fatalf("provider customization not preserved: %+v", p)
		}
		for _, model := range p.Models {
			if model.ID == "google-search-ai-mode-helium" {
				if model.Enabled || model.Alias != "custom-helium" {
					t.Fatalf("helium customization not preserved: %+v", model)
				}
				return
			}
		}
		t.Fatalf("helium model missing: %+v", p.Models)
	}
	t.Fatalf("expected %s provider", searchAIProviderID)
}

func TestSearchAIAddRejectsInvalidCDPURL(t *testing.T) {
	home := t.TempDir()
	isolateSyncCommandEnvironment(t, home)
	cfgPath := filepath.Join(home, "config.json")

	for _, badURL := range []string{"https://127.0.0.1:9222", "http://example.com:9222", "http://127.0.0.1"} {
		if err := cmdSearchAI([]string{"add", "--config", cfgPath, "--cdp-url", badURL}); err == nil {
			t.Errorf("expected error for invalid CDP URL %q", badURL)
		}
	}
}

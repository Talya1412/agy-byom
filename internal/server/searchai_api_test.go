package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"agy-byom/internal/config"
	"agy-byom/internal/searchai"
	"agy-byom/internal/telemetry"
)

func newSearchAITestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	store, err := config.NewStore(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	srv := New(store, telemetry.NewStore(filepath.Join(dir, "telemetry")))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

func TestSearchAIConfigureStatusAndRemove(t *testing.T) {
	srv, ts := newSearchAITestServer(t)

	resp, err := ts.Client().Post(ts.URL+"/api/v1/search-ai/configure", "application/json", strings.NewReader(`{"cdpUrl":"http://127.0.0.1:9333/","emulateTools":false}`))
	if err != nil {
		t.Fatalf("configure POST: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("configure status = %d: %s", resp.StatusCode, body)
	}

	cfg := srv.store.Get()
	var found *config.ProviderConfig
	for i := range cfg.Providers {
		if cfg.Providers[i].ID == searchai.ProviderID {
			found = &cfg.Providers[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected %s provider", searchai.ProviderID)
	}
	if found.BaseURL != "http://127.0.0.1:9333" || found.AuthType != "none" || found.API != "openai-compatible" {
		t.Fatalf("unexpected provider: %+v", found)
	}
	if len(found.Models) != 4 || len(found.Models[0].EmulatedTools) != 0 || found.Models[0].SupportsTools {
		t.Fatalf("unexpected models: %+v", found.Models)
	}
	for i, suffix := range []string{"", "-helium", "-neon", "-carbon"} {
		if found.Models[i].ID != searchai.ModelID+suffix {
			t.Fatalf("variant model %d = %q, want %q: %+v", i, found.Models[i].ID, searchai.ModelID+suffix, found.Models)
		}
	}

	statusResp, err := ts.Client().Get(ts.URL + "/api/v1/search-ai/status")
	if err != nil {
		t.Fatalf("status GET: %v", err)
	}
	var status struct {
		Configured bool   `json:"configured"`
		Enabled    bool   `json:"enabled"`
		CDPURL     string `json:"cdpUrl"`
		Connected  bool   `json:"connected"`
	}
	if err := json.NewDecoder(statusResp.Body).Decode(&status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	_ = statusResp.Body.Close()
	if !status.Configured || !status.Enabled || status.CDPURL != "http://127.0.0.1:9333" {
		t.Fatalf("unexpected status: %+v", status)
	}
	if status.Connected {
		t.Fatalf("unexpected CDP connection in test environment: %+v", status)
	}

	checkResp, err := ts.Client().Post(ts.URL+"/api/v1/search-ai/check", "application/json", strings.NewReader(`{"cdpUrl":"http://127.0.0.1:9444"}`))
	if err != nil {
		t.Fatalf("check POST: %v", err)
	}
	var check struct {
		CDPURL string `json:"cdpUrl"`
	}
	if err := json.NewDecoder(checkResp.Body).Decode(&check); err != nil {
		t.Fatalf("decode check: %v", err)
	}
	_ = checkResp.Body.Close()
	if check.CDPURL != "http://127.0.0.1:9444" {
		t.Fatalf("check did not use unsaved override: %+v", check)
	}

	removeResp, err := ts.Client().Post(ts.URL+"/api/v1/search-ai/remove", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("remove POST: %v", err)
	}
	removeBody, _ := io.ReadAll(removeResp.Body)
	_ = removeResp.Body.Close()
	if removeResp.StatusCode != http.StatusOK {
		t.Fatalf("remove status = %d: %s", removeResp.StatusCode, removeBody)
	}
	for _, p := range srv.store.Get().Providers {
		if p.ID == searchai.ProviderID {
			t.Fatalf("provider still present after remove")
		}
	}
}

func TestSearchAIConfigurePreservesExistingModelChoices(t *testing.T) {
	srv, ts := newSearchAITestServer(t)

	resp, err := ts.Client().Post(ts.URL+"/api/v1/search-ai/configure", "application/json", strings.NewReader(`{"cdpUrl":"http://127.0.0.1:9333","emulateTools":false}`))
	if err != nil {
		t.Fatalf("initial configure POST: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial configure status = %d", resp.StatusCode)
	}

	cfg := srv.store.Get()
	for i := range cfg.Providers {
		if cfg.Providers[i].ID == searchai.ProviderID {
			cfg.Providers[i].Name = "Custom Search"
			cfg.Providers[i].Models[0].Enabled = false
			cfg.Providers[i].Models[0].Alias = "custom-search-alias"
			cfg.Providers[i].Models[0].ContextWindow = 12345
			break
		}
	}
	if err := srv.store.Save(cfg); err != nil {
		t.Fatalf("save customized config: %v", err)
	}

	resp, err = ts.Client().Post(ts.URL+"/api/v1/search-ai/configure", "application/json", strings.NewReader(`{"cdpUrl":"http://127.0.0.1:9444","emulateTools":true}`))
	if err != nil {
		t.Fatalf("reconfigure POST: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reconfigure status = %d", resp.StatusCode)
	}

	cfg = srv.store.Get()
	for _, p := range cfg.Providers {
		if p.ID != searchai.ProviderID {
			continue
		}
		if p.BaseURL != "http://127.0.0.1:9444" || p.Name != "Custom Search" {
			t.Fatalf("provider customization not preserved: %+v", p)
		}
		if len(p.Models) != 4 {
			t.Fatalf("unexpected models: %+v", p.Models)
		}
		m := p.Models[0]
		if m.Enabled || m.Alias != "custom-search-alias" || m.ContextWindow != 12345 {
			t.Fatalf("model customization not preserved: %+v", m)
		}
		if len(m.EmulatedTools) != 1 || m.EmulatedTools[0] != "*" || !m.SupportsTools {
			t.Fatalf("emulated tools not updated: %+v", m)
		}
		return
	}
	t.Fatal("search provider missing after reconfigure")
}

func TestSearchAIConfigureRestoresBuiltinModel(t *testing.T) {
	srv, ts := newSearchAITestServer(t)

	resp, err := ts.Client().Post(ts.URL+"/api/v1/search-ai/configure", "application/json", strings.NewReader(`{"cdpUrl":"http://127.0.0.1:9333"}`))
	if err != nil {
		t.Fatalf("initial configure POST: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial configure status = %d", resp.StatusCode)
	}

	cfg := srv.store.Get()
	for i := range cfg.Providers {
		if cfg.Providers[i].ID == searchai.ProviderID {
			cfg.Providers[i].Models[0].ID = "custom-search-model"
			cfg.Providers[i].Models[0].Alias = "custom-search-model"
			break
		}
	}
	if err := srv.store.Save(cfg); err != nil {
		t.Fatalf("save custom-only model: %v", err)
	}

	resp, err = ts.Client().Post(ts.URL+"/api/v1/search-ai/configure", "application/json", strings.NewReader(`{"cdpUrl":"http://127.0.0.1:9333"}`))
	if err != nil {
		t.Fatalf("reconfigure POST: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reconfigure status = %d", resp.StatusCode)
	}

	cfg = srv.store.Get()
	for _, p := range cfg.Providers {
		if p.ID != searchai.ProviderID {
			continue
		}
		if len(p.Models) != 5 || p.Models[0].ID != "custom-search-model" {
			t.Fatalf("custom model not preserved while restoring catalog: %+v", p.Models)
		}
		foundBuiltin := false
		for _, model := range p.Models[1:] {
			if model.ID == searchai.ModelID {
				foundBuiltin = true
			}
		}
		if !foundBuiltin {
			t.Fatalf("built-in hydrogen model not restored: %+v", p.Models)
		}
		return
	}
	t.Fatal("search provider missing after reconfigure")
}

func TestSearchAIConfigurePreservesDefaultAliasModelID(t *testing.T) {
	srv, ts := newSearchAITestServer(t)

	resp, err := ts.Client().Post(ts.URL+"/api/v1/search-ai/configure", "application/json", strings.NewReader(`{"cdpUrl":"http://127.0.0.1:9333"}`))
	if err != nil {
		t.Fatalf("initial configure POST: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial configure status = %d", resp.StatusCode)
	}

	cfg := srv.store.Get()
	for i := range cfg.Providers {
		if cfg.Providers[i].ID == searchai.ProviderID {
			cfg.Providers[i].Models[0].ID = "edited-upstream-id"
			cfg.Routing.DefaultModel = searchai.ProviderID + "/edited-upstream-id"
			break
		}
	}
	if err := srv.store.Save(cfg); err != nil {
		t.Fatalf("save edited upstream id: %v", err)
	}

	resp, err = ts.Client().Post(ts.URL+"/api/v1/search-ai/configure", "application/json", strings.NewReader(`{"cdpUrl":"http://127.0.0.1:9444"}`))
	if err != nil {
		t.Fatalf("reconfigure POST: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reconfigure status = %d: %s", resp.StatusCode, body)
	}

	reloaded := srv.store.Get()
	if reloaded.Routing.DefaultModel != searchai.ProviderID+"/edited-upstream-id" {
		t.Fatalf("default route changed: %q", reloaded.Routing.DefaultModel)
	}
	for _, p := range reloaded.Providers {
		if p.ID != searchai.ProviderID {
			continue
		}
		if len(p.Models) != 4 || p.Models[0].ID != "edited-upstream-id" || p.Models[0].Alias != searchai.ModelAlias {
			t.Fatalf("default-alias model not updated in place: %+v", p.Models)
		}
		return
	}
	t.Fatal("search provider missing after reconfigure")
}

func TestSearchAIConfigureRejectsInvalidCDPURL(t *testing.T) {
	_, ts := newSearchAITestServer(t)
	for _, bad := range []string{"https://127.0.0.1:9222", "http://example.com:9222", "http://127.0.0.1"} {
		resp, err := ts.Client().Post(ts.URL+"/api/v1/search-ai/configure", "application/json", strings.NewReader(`{"cdpUrl":`+strconvQuote(bad)+`}`))
		if err != nil {
			t.Fatalf("configure POST: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400", bad, resp.StatusCode)
		}
	}
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestSearchAIConfigureUpgradesLegacyCatalogShape(t *testing.T) {
	srv, ts := newSearchAITestServer(t)

	resp, err := ts.Client().Post(ts.URL+"/api/v1/search-ai/configure", "application/json", strings.NewReader(`{"cdpUrl":"http://127.0.0.1:9333"}`))
	if err != nil {
		t.Fatalf("initial configure POST: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial configure status = %d", resp.StatusCode)
	}

	cfg := srv.store.Get()
	for i := range cfg.Providers {
		if cfg.Providers[i].ID == searchai.ProviderID {
			cfg.Providers[i].Models[0].ContextWindow = searchai.LegacyContextWindow
			cfg.Providers[i].Models[0].Reasoning = true
			cfg.Providers[i].Models[0].Thinking = config.ThinkingConfig{Mode: "anthropic-adaptive", Efforts: []string{"low", "high"}, DefaultLevel: "high"}
			break
		}
	}
	if err := srv.store.Save(cfg); err != nil {
		t.Fatalf("save legacy-shaped config: %v", err)
	}

	resp, err = ts.Client().Post(ts.URL+"/api/v1/search-ai/configure", "application/json", strings.NewReader(`{"cdpUrl":"http://127.0.0.1:9333"}`))
	if err != nil {
		t.Fatalf("reconfigure POST: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reconfigure status = %d", resp.StatusCode)
	}

	cfg = srv.store.Get()
	for _, p := range cfg.Providers {
		if p.ID != searchai.ProviderID {
			continue
		}
		m := p.Models[0]
		if m.ContextWindow != searchai.CatalogContextWindow {
			t.Fatalf("legacy context window not upgraded: %+v", m)
		}
		if m.Reasoning || m.Thinking.Mode != "" || len(m.Thinking.Efforts) != 0 {
			t.Fatalf("unsupported reasoning catalog shape preserved: %+v", m)
		}
		return
	}
	t.Fatal("search provider missing after reconfigure")
}

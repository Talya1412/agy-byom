package config

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestUpdateDefaultsAndPersistence(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Update.Mode != "notify" || cfg.Update.CheckIntervalHours != 6 || cfg.Update.Repository != "minhdevtry/agy-byom" {
		t.Fatalf("unexpected update defaults: %#v", cfg.Update)
	}
	store, err := NewStore(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Update.Mode, cfg.Update.CheckIntervalHours, cfg.Update.Repository = "auto-stage", 24, "example/my-repo"
	if err := store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewStore(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Get().Update; got != cfg.Update {
		t.Fatalf("update settings not preserved: %#v", got)
	}
}

func TestUpdateValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Config)
	}{
		{"invalid update mode", func(c *Config) { c.Update.Mode = "install" }},
		{"negative interval", func(c *Config) { c.Update.CheckIntervalHours = -1 }},
		{"interval above limit", func(c *Config) { c.Update.CheckIntervalHours = 169 }},
		{"repository URL", func(c *Config) { c.Update.Repository = "https://github.com/owner/repo" }},
		{"repository traversal", func(c *Config) { c.Update.Repository = "owner/../repo" }},
		{"repository invalid owner", func(c *Config) { c.Update.Repository = "-owner/repo" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.change(&cfg)
			if err := ValidateConfig(&cfg); err == nil {
				t.Fatal("expected invalid configuration to be rejected")
			}
		})
	}
	for _, mode := range []string{"notify", "auto-stage", "off"} {
		cfg := DefaultConfig()
		cfg.Update.Mode = mode
		if err := ValidateConfig(&cfg); err != nil {
			t.Fatalf("mode %q rejected: %v", mode, err)
		}
	}
}

func TestUpdateFromAPIWithOptionsPreservesOrReplacesPolicy(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := store.Get()
	cfg.Update = UpdateConfig{Mode: "auto-stage", CheckIntervalHours: 24, Repository: "local/repo"}
	if err := store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	incoming := cfg
	incoming.Update = UpdateConfig{Mode: "off", CheckIntervalHours: 12, Repository: "other/repo"}
	preserved, err := store.UpdateFromAPIWithOptions(incoming, true)
	if err != nil || preserved.Update != cfg.Update {
		t.Fatalf("preserved policy=%+v err=%v", preserved.Update, err)
	}
	replaced, err := store.UpdateFromAPIWithOptions(incoming, false)
	if err != nil || replaced.Update != incoming.Update {
		t.Fatalf("replaced policy=%+v err=%v", replaced.Update, err)
	}
}

func TestReloadSerializesWithSaveAndNotifiesCurrentConfig(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := store.Get()
	cfg.Update.Mode = "auto-stage"
	if err := store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	started, proceed := make(chan struct{}), make(chan struct{})
	store.testBeforeReloadLock = func() { close(started); <-proceed }
	notifications := make(chan string, 2)
	store.OnChange(func(current Config) { notifications <- current.Update.Mode })
	done := make(chan error, 1)
	go func() { _, err := store.Reload(); done <- err }()
	<-started
	cfg.Update.Mode = "off"
	saveErr := store.Save(cfg)
	close(proceed)
	reloadErr := <-done
	if saveErr != nil || reloadErr != nil {
		t.Fatalf("save error=%v reload error=%v", saveErr, reloadErr)
	}
	first, last := <-notifications, <-notifications
	if got := store.Get().Update.Mode; got != "off" || first != "off" || last != "off" {
		t.Fatalf("final mode=%q notifications=%q,%q", got, first, last)
	}
}

func TestUpdateConfigTransferPreservesLocalSettings(t *testing.T) {
	for _, mode := range []string{"merge", "replace"} {
		t.Run(mode, func(t *testing.T) {
			store, err := NewStore(filepath.Join(t.TempDir(), "config.json"))
			if err != nil {
				t.Fatal(err)
			}
			cfg := store.Get()
			cfg.Update.Mode, cfg.Update.CheckIntervalHours, cfg.Update.Repository = "auto-stage", 24, "local/repo"
			if err := store.Save(cfg); err != nil {
				t.Fatal(err)
			}
			exported, err := store.ExportRedactedConfig("json")
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(exported, &fields); err != nil {
				t.Fatal(err)
			}
			if _, ok := fields["update"]; ok {
				t.Fatal("export exposes local update settings")
			}
			payload := []byte(`{"update":{"mode":"off","checkIntervalHours":2,"repository":"other/repo"}}`)
			got, err := store.ImportConfig(payload, mode)
			if err != nil {
				t.Fatal(err)
			}
			if got.Update != cfg.Update {
				t.Fatalf("import changed local update settings: %#v", got.Update)
			}
		})
	}
}

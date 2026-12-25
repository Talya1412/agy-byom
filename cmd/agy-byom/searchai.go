package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"agy-byom/internal/antigravity"
	"agy-byom/internal/config"
	"agy-byom/internal/searchai"
)

const (
	searchAIProviderID   = searchai.ProviderID
	searchAIProviderName = searchai.ProviderName
)

func normalizeSearchAICDPURL(raw string) (string, error) {
	return searchai.NormalizeCDPURL(raw)
}

func resolveSearchAICDPURL(cfg config.Config, override string) (string, error) {
	return searchai.ResolveCDPURL(cfg, override)
}

func cmdSearchAI(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: agy-byom search-ai <add|remove|launch|stop|status> [flags]")
	}
	sub := args[0]

	fs := flag.NewFlagSet("search-ai", flag.ExitOnError)
	cfgPath := fs.String("config", "", "Path to config.json vault")
	cdpURLFlag := fs.String("cdp-url", "", "Loopback Chrome CDP URL (default http://127.0.0.1:9222)")
	emulateTools := fs.Bool("emulate-tools", true, "Emulate Antigravity tools through the Browser Bridge")
	headless := fs.Bool("headless", false, "Launch dedicated Chrome in headless mode (only if Google supports AI Mode there)")
	syncFlag := fs.Bool("sync", false, "Apply Antigravity sync after saving")
	jsonOut := fs.Bool("json", false, "Emit JSON output")
	_ = fs.Parse(args[1:])

	fail := func(err error) error {
		if *jsonOut {
			printCLIErrorJSON(err.Error())
			return errSilent
		}
		return err
	}

	store, err := config.NewStore(*cfgPath)
	if err != nil {
		return fail(err)
	}

	switch sub {
	case "add":
		cdpURL, err := normalizeSearchAICDPURL(*cdpURLFlag)
		if err != nil {
			return fail(err)
		}
		var emulated []string
		if *emulateTools {
			emulated = []string{"*"}
		}
		prov := searchai.BuildProviderConfig(cdpURL, emulated)
		cfg := store.Get()
		replaced := false
		for i := range cfg.Providers {
			if cfg.Providers[i].ID == searchAIProviderID {
				existing := cfg.Providers[i]
				prov.Enabled = existing.Enabled
				if strings.TrimSpace(existing.Name) != "" {
					prov.Name = existing.Name
				}
				if len(existing.Models) > 0 {
					prov.Models = searchai.MergeModelCatalog(existing.Models, emulated)
				}
				cfg.Providers[i] = prov
				replaced = true
				break
			}
		}
		dedupeProviderAliases(cfg, searchAIProviderID, searchAIProviderID, prov.Models)
		if !replaced {
			cfg.Providers = append(cfg.Providers, prov)
		}
		if err := store.Save(cfg); err != nil {
			return fail(err)
		}
		notifyGatewayReload(store.Get())
		if *syncFlag {
			if _, serr := antigravity.ApplySync(store.Get()); serr != nil {
				return fail(serr)
			}
		}
		if *jsonOut {
			b, _ := json.MarshalIndent(map[string]any{"ok": true, "provider": prov, "synced": *syncFlag}, "", "  ")
			fmt.Println(string(b))
			return nil
		}
		fmt.Printf("✓ Added %s (%s -> %s)\n", searchAIProviderName, searchAIProviderID, cdpURL)
		if *syncFlag {
			fmt.Println("✓ Synced to Antigravity")
		}
		return nil

	case "remove":
		cfg := store.Get()
		filtered := make([]config.ProviderConfig, 0, len(cfg.Providers))
		removed := false
		for _, p := range cfg.Providers {
			if p.ID == searchAIProviderID {
				removed = true
				continue
			}
			filtered = append(filtered, p)
		}
		cfg.Providers = filtered
		if err := store.Save(cfg); err != nil {
			return fail(err)
		}
		notifyGatewayReload(store.Get())
		if *syncFlag {
			if _, serr := antigravity.ApplySync(store.Get()); serr != nil {
				return fail(serr)
			}
		}
		if *jsonOut {
			b, _ := json.MarshalIndent(map[string]any{"ok": true, "removed": removed, "synced": *syncFlag}, "", "  ")
			fmt.Println(string(b))
			return nil
		}
		if removed {
			fmt.Printf("✓ Removed %s (%s)\n", searchAIProviderName, searchAIProviderID)
		} else {
			fmt.Printf("%s (%s) was not configured\n", searchAIProviderName, searchAIProviderID)
		}
		return nil

	case "launch":
		cdpURL, err := resolveSearchAICDPURL(store.Get(), *cdpURLFlag)
		if err != nil {
			return fail(err)
		}
		res, err := searchai.LaunchDedicatedChrome(context.Background(), cdpURL, *headless)
		if err != nil {
			return fail(err)
		}
		if *jsonOut {
			b, _ := json.MarshalIndent(res, "", "  ")
			fmt.Println(string(b))
			return nil
		}
		mode := "login"
		if res.Headless {
			mode = "headless"
		}
		if res.AlreadyRunning {
			fmt.Printf("✓ Chrome CDP already running on port %s (profile: %s)\n", res.Port, res.ProfileDir)
		} else {
			fmt.Printf("✓ Launched Chrome (%s mode) on port %s (profile: %s)\n", mode, res.Port, res.ProfileDir)
		}
		return nil

	case "stop":
		cdpURL, err := resolveSearchAICDPURL(store.Get(), *cdpURLFlag)
		if err != nil {
			return fail(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := searchai.NewClient().CloseBrowser(ctx, cdpURL); err != nil {
			return fail(err)
		}
		if *jsonOut {
			b, _ := json.MarshalIndent(map[string]any{"ok": true, "cdpUrl": cdpURL, "stopped": true}, "", "  ")
			fmt.Println(string(b))
			return nil
		}
		fmt.Printf("✓ Chrome CDP browser on port %s is closing\n", cdpURL)
		return nil

	case "status":
		cfg := store.Get()
		cdpURL, err := resolveSearchAICDPURL(cfg, *cdpURLFlag)
		if err != nil {
			return fail(err)
		}
		configured := false
		enabled := false
		for _, p := range cfg.Providers {
			if p.ID == searchAIProviderID {
				configured = true
				enabled = p.Enabled
				break
			}
		}
		wsURL, wsErr := searchai.ResolveBrowserWSURL(context.Background(), cdpURL, "")
		connected := wsErr == nil && wsURL != ""
		errMsg := ""
		if wsErr != nil {
			errMsg = wsErr.Error()
		}
		if *jsonOut {
			b, _ := json.MarshalIndent(map[string]any{
				"ok": true, "configured": configured, "enabled": enabled,
				"cdpUrl": cdpURL, "connected": connected, "wsUrl": wsURL, "error": errMsg,
			}, "", "  ")
			fmt.Println(string(b))
			return nil
		}
		fmt.Printf("Provider   : configured=%v enabled=%v\n", configured, enabled)
		fmt.Printf("CDP URL    : %s\n", cdpURL)
		if connected {
			fmt.Printf("Chrome CDP : connected (%s)\n", wsURL)
		} else {
			fmt.Printf("Chrome CDP : disconnected (%s)\n", errMsg)
		}
		return nil

	default:
		return fail(errors.New("usage: agy-byom search-ai <add|remove|launch|stop|status> [flags]"))
	}
}

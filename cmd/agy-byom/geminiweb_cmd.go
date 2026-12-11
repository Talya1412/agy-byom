package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agy-byom/internal/antigravity"
	"agy-byom/internal/auth"
	"agy-byom/internal/config"
)

func cmdGeminiWeb(args []string) error {
	fs := flag.NewFlagSet("gemini-web", flag.ContinueOnError)
	if transferJSONRequested(args) {
		fs.SetOutput(io.Discard)
	}
	cfgPath := fs.String("config", "", "Path to config.json vault")
	accountID := fs.String("account", "", "Gemini Web account ID")
	fileFlag := fs.String("file", "", "Cookie JSON file path for import")
	profileFlag := fs.String("profile", "", "Firefox profile substring filter for import-firefox")
	labelFlag := fs.String("label", "", "Optional label for imported account(s)")
	noExpand := fs.Bool("no-expand", false, "Skip ListAccounts /u/{N}/ multi-account expansion")
	addFlag := fs.Bool("add", false, "Add discovered Gemini Web models as a provider")
	syncFlag := fs.Bool("sync", false, "Sync Antigravity after saving")
	strategyFlag := fs.String("strategy", "", "Pool strategy: round-robin or fill-first")
	jsonOut := fs.Bool("json", false, "Emit JSON output")

	flagArgs, positional := splitFlagArgs(fs, args)
	for _, a := range args {
		if a == "--help" || a == "-h" {
			printGeminiWebUsage()
			return nil
		}
	}
	if len(positional) == 0 || positional[0] == "help" {
		printGeminiWebUsage()
		return nil
	}
	sub := positional[0]
	if err := fs.Parse(append(flagArgs, positional[1:]...)); err != nil {
		return transferCLIError(*jsonOut, err)
	}
	fail := func(err error) error { return transferCLIError(*jsonOut, err) }

	store, err := config.NewStore(*cfgPath)
	if err != nil {
		return fail(err)
	}
	mgr := auth.NewGeminiWebManager(filepath.Join(filepath.Dir(store.Path()), "gemini_web_accounts.json"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	switch sub {
	case "import-firefox":
		accounts, err := mgr.ImportFirefoxCookies(ctx, strings.TrimSpace(*profileFlag))
		if err != nil {
			return fail(err)
		}
		if *addFlag {
			if err := addGeminiWebProvider(store, mgr, *syncFlag); err != nil {
				return fail(err)
			}
		} else {
			notifyGatewayReload(store.Get())
		}
		return printGeminiWebAccountsResult(accounts, *jsonOut)

	case "import":
		if strings.TrimSpace(*fileFlag) == "" {
			return fail(errors.New("--file is required (Cookie JSON array exported from Firefox/Chrome)"))
		}
		raw, err := os.ReadFile(*fileFlag)
		if err != nil {
			return fail(err)
		}
		accounts, err := mgr.ImportCookies(ctx, raw, "json", strings.TrimSpace(*labelFlag), !*noExpand)
		if err != nil {
			return fail(err)
		}
		if *addFlag {
			if err := addGeminiWebProvider(store, mgr, *syncFlag); err != nil {
				return fail(err)
			}
		} else {
			notifyGatewayReload(store.Get())
		}
		return printGeminiWebAccountsResult(accounts, *jsonOut)

	case "status":
		accounts, err := mgr.List()
		if err != nil {
			return fail(err)
		}
		return printGeminiWebAccountsResult(accounts, *jsonOut)

	case "refresh":
		accounts, err := mgr.RefreshAll(ctx)
		if err != nil {
			return fail(err)
		}
		return printGeminiWebAccountsResult(accounts, *jsonOut)

	case "models":
		models := buildGeminiWebModelConfigs(mgr)
		if *addFlag {
			if err := addGeminiWebProvider(store, mgr, *syncFlag); err != nil {
				return fail(err)
			}
		}
		if *jsonOut {
			b, _ := json.MarshalIndent(map[string]any{"ok": true, "added": *addFlag, "models": models}, "", "  ")
			fmt.Println(string(b))
			return nil
		}
		for _, m := range models {
			fmt.Printf("  - %s (%s)\n", m.ID, m.Name)
		}
		return nil

	case "pool":
		if strings.TrimSpace(*strategyFlag) == "" {
			pool, err := mgr.PoolConfig()
			if err != nil {
				return fail(err)
			}
			if *jsonOut {
				b, _ := json.MarshalIndent(map[string]any{"ok": true, "pool": pool}, "", "  ")
				fmt.Println(string(b))
				return nil
			}
			fmt.Printf("Pool strategy: %s\n", pool.Strategy)
			return nil
		}
		pool, err := mgr.SetPoolConfig(auth.PoolConfig{Strategy: *strategyFlag, StickyLimit: 1})
		if err != nil {
			return fail(err)
		}
		notifyGatewayReload(store.Get())
		if *jsonOut {
			b, _ := json.MarshalIndent(map[string]any{"ok": true, "pool": pool}, "", "  ")
			fmt.Println(string(b))
			return nil
		}
		fmt.Printf("✓ Pool strategy updated: %s\n", pool.Strategy)
		return nil

	case "enable", "disable":
		if strings.TrimSpace(*accountID) == "" {
			return fail(errors.New("--account is required"))
		}
		accounts, err := mgr.SetAccountEnabled(strings.TrimSpace(*accountID), sub == "enable")
		if err != nil {
			return fail(err)
		}
		return printGeminiWebAccountsResult(accounts, *jsonOut)

	case "remove":
		if strings.TrimSpace(*accountID) == "" {
			return fail(errors.New("--account is required"))
		}
		accounts, err := mgr.RemoveAccount(strings.TrimSpace(*accountID))
		if err != nil {
			return fail(err)
		}
		return printGeminiWebAccountsResult(accounts, *jsonOut)

	case "reset-cooldown":
		mgr.ResetCooldowns()
		accounts, _ := mgr.List()
		return printGeminiWebAccountsResult(accounts, *jsonOut)

	default:
		return fail(fmt.Errorf("unknown gemini-web subcommand %q (try: agy-byom gemini-web --help)", sub))
	}
}

func buildGeminiWebModelConfigs(mgr *auth.GeminiWebManager) []config.ModelConfig {
	discovered := mgr.ListDiscoveredModels()
	out := make([]config.ModelConfig, 0, len(discovered))
	seen := make(map[string]bool)
	for _, m := range discovered {
		id := m.Name
		if id == "" {
			id = m.ModelID
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		display := m.DisplayName
		if display == "" {
			display = id
		}
		out = append(out, config.ModelConfig{
			ID:        id,
			Alias:     config.SanitizeModelAlias(id),
			Name:      display + " (Web)",
			Enabled:   true,
			Inputs:    []string{"text", "image"},
			Reasoning: true,
			Thinking: config.ThinkingConfig{
				Mode:         "enabled",
				Efforts:      []string{"low", "high"},
				DefaultLevel: "high",
			},
			ContextWindow: 1000000,
			MaxTokens:     65536,
			DefaultMaxOut: 16384,
			SupportsTools: true,
			Roles:         []string{"orchestrator", "executor"},
		})
	}
	return out
}

func addGeminiWebProvider(store *config.Store, mgr *auth.GeminiWebManager, sync bool) error {
	cfg := store.Get()
	models := buildGeminiWebModelConfigs(mgr)
	dedupeProviderAliases(cfg, "gemini-web", "gemini-web", models)
	prov := config.ProviderConfig{
		ID:       "gemini-web",
		Name:     "Gemini Web (Firefox / Cookie)",
		Enabled:  true,
		API:      "gemini-web",
		BaseURL:  "https://gemini.google.com",
		AuthType: "none",
		Source:   "gemini-web",
		Models:   models,
	}
	updated := false
	for i := range cfg.Providers {
		if cfg.Providers[i].ID == "gemini-web" {
			cfg.Providers[i] = prov
			updated = true
			break
		}
	}
	if !updated {
		cfg.Providers = append(cfg.Providers, prov)
	}
	if err := store.Save(cfg); err != nil {
		return err
	}
	notifyGatewayReload(store.Get())
	if sync {
		if _, err := antigravity.ApplySync(store.Get()); err != nil {
			return err
		}
	}
	return nil
}

func printGeminiWebAccountsResult(accounts []auth.GeminiWebAccountSummary, jsonOut bool) error {
	if jsonOut {
		b, _ := json.MarshalIndent(map[string]any{"ok": true, "accounts": accounts}, "", "  ")
		fmt.Println(string(b))
		return nil
	}
	if len(accounts) == 0 {
		fmt.Println("No Gemini Web accounts configured. Run `agy-byom gemini-web import-firefox --add --sync` or `agy-byom gemini-web import --file cookies.json --add --sync`.")
		return nil
	}
	for _, a := range accounts {
		stateStr := a.Status
		if a.Disabled {
			stateStr = "disabled"
		}
		line := fmt.Sprintf("  %s  %-22s  tier=%-4s  status=%s  reqs=%d", a.ID, a.Label, a.Tier, stateStr, a.RequestCount)
		if a.TosURL != "" {
			line += "  Accept ToS: " + a.TosURL
		}
		fmt.Println(line)
	}
	return nil
}

func printGeminiWebUsage() {
	fmt.Print(`Manage Gemini Web accounts (Firefox auto-import / Cookie JSON) and multi-account pool:

  agy-byom gemini-web import-firefox [--profile filter] [--add] [--sync] [--json]
  agy-byom gemini-web import --file cookies.json [--label name] [--no-expand] [--add] [--sync] [--json]
  agy-byom gemini-web status [--json]
  agy-byom gemini-web refresh [--json]
  agy-byom gemini-web models [--add] [--sync] [--json]
  agy-byom gemini-web pool [--strategy round-robin|fill-first] [--json]
  agy-byom gemini-web enable|disable|remove --account <id> [--json]
  agy-byom gemini-web reset-cooldown [--json]
`)
}

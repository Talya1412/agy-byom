package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"agy-byom/internal/config"
	"agy-byom/internal/version"
)

type cliUpdateTransport func(*http.Request) (*http.Response, error)

func (f cliUpdateTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type cliUpdateFixture struct {
	home, executable string
	calls            atomic.Int32
	lastAPI          string
}

func setupCLIUpdate(t *testing.T) *cliUpdateFixture {
	t.Helper()
	home := cliEnv(t)
	t.Setenv(version.UpdateCheckEnvVar, "")
	f := &cliUpdateFixture{home: home, executable: filepath.Join(home, "agy-byom.exe")}
	if err := os.WriteFile(f.executable, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	asset, err := version.ReleaseAssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skipf("unsupported platform: %v", err)
	}
	payload := "verified release binary"
	hash := sha256.Sum256([]byte(payload))
	metadata, err := json.Marshal(map[string]any{"tag_name": "v99.0.0", "html_url": "https://github.com/owner/repo/releases/tag/v99.0.0", "assets": []map[string]string{
		{"name": asset, "browser_download_url": "https://github.com/owner/repo/releases/download/v99.0.0/" + asset},
		{"name": "SHA256SUMS.txt", "browser_download_url": "https://github.com/owner/repo/releases/download/v99.0.0/SHA256SUMS.txt"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: cliUpdateTransport(func(r *http.Request) (*http.Response, error) {
		f.calls.Add(1)
		body := payload
		if r.URL.Hostname() == "api.github.com" {
			f.lastAPI = r.URL.String()
			body = string(metadata)
		}
		if strings.HasSuffix(r.URL.Path, "/SHA256SUMS.txt") {
			body = hex.EncodeToString(hash[:]) + "  " + asset + "\n"
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	oldClient, oldExe, oldOrigin, oldTTY, oldInput, oldApply := updateCLIClient, updateCLIExecutable, updateCLIBuildOrigin, isInteractiveStdin, stdinReader, updateCLIApply
	t.Cleanup(func() {
		updateCLIClient, updateCLIExecutable, updateCLIBuildOrigin, isInteractiveStdin, stdinReader, updateCLIApply = oldClient, oldExe, oldOrigin, oldTTY, oldInput, oldApply
	})
	updateCLIClient = client
	updateCLIExecutable = func() (string, error) { return f.executable, nil }
	updateCLIBuildOrigin = "release"
	isInteractiveStdin = func() bool { return false }
	stdinReader = strings.NewReader("")
	updateCLIApply = version.ApplyUpdate
	return f
}

func TestUpdateCLIHelpAndJSONFailures(t *testing.T) {
	f := setupCLIUpdate(t)
	usage, _, _ := runCLI(t, func() error { printUsage(); return nil })
	if !strings.Contains(usage, "agy-byom update ") {
		t.Fatalf("usage missing update: %s", usage)
	}
	for _, arg := range []string{"--help", "-h", "help"} {
		out, stderr, err := runCLI(t, func() error { return cmdUpdate([]string{arg}) })
		if err != nil || !strings.Contains(out+stderr, "--check") || !strings.Contains(out+stderr, "--force") {
			t.Fatalf("help %s: out=%q stderr=%q err=%v", arg, out, stderr, err)
		}
	}
	for _, args := range [][]string{{"--bad", "--json"}, {"--json"}, {"--yes", "--repo", "bad/../repo", "--json"}, {"--json", "unexpected"}} {
		out, stderr, err := runCLI(t, func() error { return cmdUpdate(args) })
		var result struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if !errors.Is(err, errSilent) || stderr != "" || json.Unmarshal([]byte(out), &result) != nil || result.OK || result.Error == "" {
			t.Fatalf("args=%v out=%q stderr=%q err=%v", args, out, stderr, err)
		}
	}
	if f.calls.Load() != 0 {
		t.Fatalf("invalid requests touched network %d times", f.calls.Load())
	}
}

func TestUpdateCLIJSONFailureExitsNonzero(t *testing.T) {
	if os.Getenv("BYOM_UPDATE_CLI_CHILD") == "1" {
		os.Args = []string{"agy-byom", "update", "--bad", "--json"}
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestUpdateCLIJSONFailureExitsNonzero$")
	cmd.Env = append(os.Environ(), "BYOM_UPDATE_CLI_CHILD=1")
	out, err := cmd.Output()
	var result struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err == nil || json.Unmarshal(out, &result) != nil || result.OK || result.Error == "" {
		t.Fatalf("exit=%v stdout=%q", err, out)
	}
}

func TestUpdateCLICheckReadsOnlyMetadataAndDoesNotCreateConfig(t *testing.T) {
	f := setupCLIUpdate(t)
	path := filepath.Join(f.home, "missing", "config.json")
	out, stderr, err := runCLI(t, func() error {
		return cmdUpdate([]string{"--check", "--repo", "owner/repo", "--config", path, "--json"})
	})
	var result struct {
		OK     bool               `json:"ok"`
		Update version.UpdateInfo `json:"update"`
	}
	if err != nil || stderr != "" || json.Unmarshal([]byte(out), &result) != nil || !result.OK || !result.Update.UpdateAvailable || result.Update.LatestVersion != "99.0.0" || f.calls.Load() != 1 || !strings.Contains(f.lastAPI, "/repos/owner/repo/releases/latest") {
		t.Fatalf("out=%q stderr=%q err=%v calls=%d URL=%q", out, stderr, err, f.calls.Load(), f.lastAPI)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("--check created config: %v", err)
	}
}

func TestUpdateCLICheckUsesSavedRepository(t *testing.T) {
	f := setupCLIUpdate(t)
	path := filepath.Join(f.home, "config.json")
	store, err := config.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := store.Get()
	cfg.Update.Repository = "example/custom"
	if err := store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	_, _, err = runCLI(t, func() error { return cmdUpdate([]string{"--check", "--config", path, "--json"}) })
	if err != nil || !strings.Contains(f.lastAPI, "/repos/example/custom/releases/latest") {
		t.Fatalf("repo URL=%q err=%v", f.lastAPI, err)
	}
}

func TestUpdateCLIRequiresYesOrInteractiveConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name, input         string
		tty, yes, wantApply bool
	}{
		{"noninteractive", "", false, false, false},
		{"rejected", "no\n", true, false, false},
		{"confirmed", "yes\n", true, false, true},
		{"flag", "", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupCLIUpdate(t)
			isInteractiveStdin = func() bool { return tc.tty }
			stdinReader = strings.NewReader(tc.input)
			args := []string{}
			if tc.yes {
				args = append(args, "--yes")
			}
			out, _, err := runCLI(t, func() error { return cmdUpdate(args) })
			if tc.wantApply {
				if err != nil || !strings.Contains(strings.ToLower(out), "restart") {
					t.Fatalf("out=%q err=%v", out, err)
				}
				b, readErr := os.ReadFile(f.executable)
				if readErr != nil || string(b) != "verified release binary" {
					t.Fatalf("target=%q err=%v", b, readErr)
				}
			} else if err == nil || f.calls.Load() != 0 {
				t.Fatalf("confirmation missing: err=%v calls=%d", err, f.calls.Load())
			}
		})
	}
}

type cliInputFunc func([]byte) (int, error)

func (f cliInputFunc) Read(p []byte) (int, error) { return f(p) }

func TestUpdateCLIRejectsReplacementDuringConfirmation(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%v", force), func(t *testing.T) {
			f := setupCLIUpdate(t)
			isInteractiveStdin = func() bool { return true }
			stdinReader = cliInputFunc(func(p []byte) (int, error) {
				if err := os.WriteFile(f.executable, []byte("external replacement"), 0o755); err != nil {
					return 0, err
				}
				return copy(p, "yes\n"), nil
			})
			var args []string
			if force {
				args = append(args, "--force")
			}
			_, _, err := runCLI(t, func() error { return cmdUpdate(args) })
			if !errors.Is(err, version.ErrInvalidTarget) || f.calls.Load() != 0 {
				t.Fatalf("expected invalid target before network, err=%v calls=%d", err, f.calls.Load())
			}
			got, err := os.ReadFile(f.executable)
			if err != nil || string(got) != "external replacement" {
				t.Fatalf("replacement overwritten: %q, %v", got, err)
			}
		})
	}
}

func TestUpdateCLIFailsClosedWhenExecutableMissing(t *testing.T) {
	f := setupCLIUpdate(t)
	if err := os.Remove(f.executable); err != nil {
		t.Fatal(err)
	}
	isInteractiveStdin = func() bool { return true }
	out, _, err := runCLI(t, func() error { return cmdUpdate(nil) })
	if err == nil || f.calls.Load() != 0 || strings.Contains(out, "[y/N]") {
		t.Fatalf("missing target must fail before prompt/network: out=%q err=%v calls=%d", out, err, f.calls.Load())
	}
}

func TestUpdateCLIExplainsSafeReplacementAndPluginRefresh(t *testing.T) {
	for _, staged := range []bool{true, false} {
		name := "applied"
		if staged {
			name = "staged"
		}
		t.Run(name, func(t *testing.T) {
			f := setupCLIUpdate(t)
			updateCLIApply = func(_ context.Context, _ version.UpdateOptions) (version.UpdateResult, error) {
				return version.UpdateResult{Applied: !staged, Staged: staged, StagedPath: f.executable + ".new", RestartRequired: true}, nil
			}
			out, stderr, err := runCLI(t, func() error { return cmdUpdate([]string{"--yes", "--json"}) })
			var response struct {
				Message string `json:"message"`
			}
			if err != nil || stderr != "" || json.Unmarshal([]byte(out), &response) != nil {
				t.Fatalf("output=%q stderr=%q err=%v", out, stderr, err)
			}
			message := strings.ToLower(response.Message)
			if !strings.Contains(message, "if the studio plugin is installed") || !strings.Contains(message, "new binary") || !strings.Contains(message, "agy-byom install-plugin") || !strings.Contains(message, "antigravity") || !strings.Contains(message, "agy-byom manually") {
				t.Fatalf("missing plugin refresh or manual restart guidance: %q", response.Message)
			}
			parts := []string{"agy-byom install-plugin", "restart"}
			if staged {
				parts = []string{"back up", "close", "replace", "agy-byom install-plugin", "restart"}
				if !strings.Contains(message, "verified") || !strings.Contains(message, "staged") {
					t.Fatalf("missing verified stage guidance: %q", response.Message)
				}
			}
			for _, part := range parts {
				i := strings.Index(message, part)
				if i < 0 {
					t.Fatalf("missing or misordered %q in %q", part, response.Message)
				}
				message = message[i+len(part):]
			}
		})
	}
}

func TestUpdateCLIForceAndStage(t *testing.T) {
	t.Run("source requires force", func(t *testing.T) {
		f := setupCLIUpdate(t)
		updateCLIBuildOrigin = "source"
		out, _, err := runCLI(t, func() error { return cmdUpdate([]string{"--yes", "--json"}) })
		if !errors.Is(err, errSilent) || f.calls.Load() != 0 || !strings.Contains(out, "force") {
			t.Fatalf("unforced out=%q err=%v calls=%d", out, err, f.calls.Load())
		}
		out, _, err = runCLI(t, func() error { return cmdUpdate([]string{"--yes", "--force", "--json"}) })
		var result struct {
			OK     bool                 `json:"ok"`
			Result version.UpdateResult `json:"result"`
		}
		if err != nil || json.Unmarshal([]byte(out), &result) != nil || !result.OK || !result.Result.Applied {
			t.Fatalf("forced out=%q err=%v", out, err)
		}
	})
	t.Run("staged result", func(t *testing.T) {
		f := setupCLIUpdate(t)
		updateCLIApply = func(_ context.Context, opts version.UpdateOptions) (version.UpdateResult, error) {
			if opts.AllowSourceReplace || opts.ExecutablePath != f.executable {
				t.Errorf("bad apply options: %+v", opts)
			}
			return version.UpdateResult{Staged: true, RestartRequired: true, StagedPath: f.executable + ".new"}, nil
		}
		out, _, err := runCLI(t, func() error { return cmdUpdate([]string{"--yes"}) })
		if err != nil || !strings.Contains(strings.ToLower(out), "staged") || !strings.Contains(strings.ToLower(out), "restart") {
			t.Fatalf("out=%q err=%v", out, err)
		}
	})
}

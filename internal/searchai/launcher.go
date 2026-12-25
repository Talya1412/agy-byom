package searchai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type LaunchResult struct {
	OK             bool   `json:"ok"`
	Port           string `json:"port"`
	ProfileDir     string `json:"profileDir"`
	ChromePath     string `json:"chromePath,omitempty"`
	Headless       bool   `json:"headless"`
	AlreadyRunning bool   `json:"alreadyRunning,omitempty"`
}

func DefaultProfileDir() string {
	if runtime.GOOS == "windows" {
		localAppData := os.Getenv("LOCALAPPDATA")
		if localAppData == "" {
			home, _ := os.UserHomeDir()
			localAppData = filepath.Join(home, "AppData", "Local")
		}
		return filepath.Join(localAppData, "agy-byom", "chrome-profile")
	}
	cfgDir, err := os.UserConfigDir()
	if err != nil || cfgDir == "" {
		home, _ := os.UserHomeDir()
		cfgDir = filepath.Join(home, ".config")
	}
	return filepath.Join(cfgDir, "agy-byom", "chrome-profile")
}

func FindChromeExecutable() (string, error) {
	var candidates []string
	switch runtime.GOOS {
	case "windows":
		for _, env := range []string{"PROGRAMFILES", "PROGRAMFILES(X86)", "LOCALAPPDATA"} {
			if base := os.Getenv(env); base != "" {
				candidates = append(candidates, filepath.Join(base, "Google", "Chrome", "Application", "chrome.exe"))
			}
		}
	case "darwin":
		candidates = append(candidates, "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome")
	default:
		candidates = append(candidates, "google-chrome", "google-chrome-stable", "chromium", "chromium-browser")
	}

	for _, c := range candidates {
		if filepath.IsAbs(c) {
			if info, err := os.Stat(c); err == nil && !info.IsDir() {
				return c, nil
			}
		} else if p, err := exec.LookPath(c); err == nil {
			return p, nil
		}
	}
	return "", errors.New("Google Chrome executable not found")
}

// LaunchDedicatedChrome starts Chrome with agy-byom's isolated profile and
// --remote-debugging-port so CDP works without per-session "Allow" prompts.
func LaunchDedicatedChrome(ctx context.Context, cdpBaseURL string, headless bool) (LaunchResult, error) {
	base, err := NormalizeCDPURL(cdpBaseURL)
	if err != nil {
		return LaunchResult{}, err
	}
	u, err := url.Parse(base)
	if err != nil {
		return LaunchResult{}, fmt.Errorf("invalid Chrome CDP URL: %w", err)
	}
	port := u.Port()

	profileDir := DefaultProfileDir()
	client := cdpHTTPClient(1500 * time.Millisecond)
	if resp, err := client.Get(base + "/json/version"); err == nil {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			var info struct {
				Browser   string `json:"Browser"`
				UserAgent string `json:"User-Agent"`
			}
			_ = json.Unmarshal(body, &info)
			runningHeadless := strings.Contains(strings.ToLower(info.Browser), "headless") || strings.Contains(strings.ToLower(info.UserAgent), "headlesschrome")
			if runningHeadless == headless {
				return LaunchResult{
					OK:             true,
					Port:           port,
					ProfileDir:     profileDir,
					Headless:       headless,
					AlreadyRunning: true,
				}, nil
			}
			runningMode := "visible"
			if runningHeadless {
				runningMode = "headless"
			}
			wantMode := "visible"
			if headless {
				wantMode = "headless"
			}
			return LaunchResult{}, fmt.Errorf("Chrome is already running in %s mode on port %s; stop it before switching to %s mode", runningMode, port, wantMode)
		}
	}

	chromePath, err := FindChromeExecutable()
	if err != nil {
		return LaunchResult{}, err
	}
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		return LaunchResult{}, fmt.Errorf("create chrome profile dir: %w", err)
	}

	args := []string{
		"--remote-debugging-port=" + port,
		"--remote-debugging-address=127.0.0.1",
		"--user-data-dir=" + profileDir,
		"--no-first-run",
		"--no-default-browser-check",
	}
	if headless {
		args = append(args, "--headless=new", "--disable-gpu")
	} else {
		args = append(args, "https://www.google.com/search?udm=50")
	}

	cmd := exec.Command(chromePath, args...)
	if err := cmd.Start(); err != nil {
		return LaunchResult{}, fmt.Errorf("start Chrome: %w", err)
	}
	go func() { _ = cmd.Wait() }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return LaunchResult{}, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		resp, err := client.Get(base + "/json/version")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return LaunchResult{
					OK:         true,
					Port:       port,
					ProfileDir: profileDir,
					ChromePath: chromePath,
					Headless:   headless,
				}, nil
			}
		}
	}

	return LaunchResult{}, fmt.Errorf("Chrome did not expose CDP on port %s within 5s (if your main Chrome already uses port %s, set URL to http://127.0.0.1:9333)", port, port)
}

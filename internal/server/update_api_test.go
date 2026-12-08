package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agy-byom/internal/config"
	"agy-byom/internal/telemetry"
	"agy-byom/internal/version"
)

func newUpdateTestServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	store, err := config.NewStore(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return New(store, telemetry.NewStore(filepath.Join(dir, "data")))
}

// pointUpdateCheckerAt redirects the server's update checker to a local test
// endpoint so no test ever talks to GitHub.
func pointUpdateCheckerAt(t *testing.T, srv *Server, apiURL string, client *http.Client, ttl time.Duration) {
	t.Helper()
	srv.updateChecker = version.NewUpdateCheckerWithConfig(version.Version, apiURL, client, ttl)
}

func TestOverviewIncludesCachedUpdateInfo(t *testing.T) {
	srv := newUpdateTestServer(t)
	release := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"v9.9.9","html_url":"https://example.test/releases/v9.9.9"}`))
	}))
	defer release.Close()
	pointUpdateCheckerAt(t, srv, release.URL, release.Client(), time.Hour)

	// Warm the cache so the overview has something meaningful to report.
	srv.updateChecker.Refresh(t.Context())

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/overview", nil)
	req.Host = "127.0.0.1:24180"
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Version          string             `json:"version"`
		Update           version.UpdateInfo `json:"update"`
		UpdateRepository string             `json:"updateRepository"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode overview: %v", err)
	}
	if out.UpdateRepository != srv.lastUpdateCfg.Repository {
		t.Fatalf("overview repository=%q, want %q", out.UpdateRepository, srv.lastUpdateCfg.Repository)
	}
	if out.Update.CurrentVersion != version.Version {
		t.Fatalf("unexpected update.currentVersion: %q", out.Update.CurrentVersion)
	}
	if !out.Update.UpdateAvailable {
		t.Fatalf("expected updateAvailable=true: %+v", out.Update)
	}
	if out.Update.LatestVersion != "9.9.9" {
		t.Fatalf("unexpected update.latestVersion: %q", out.Update.LatestVersion)
	}
}

func TestUpdateStatusSnapshotsSettingsAndUpdateAtomically(t *testing.T) {
	t.Setenv(version.UpdateCheckEnvVar, "")
	srv := newUpdateTestServer(t)
	exe := filepath.Join(t.TempDir(), "agy-byom.exe")
	if err := os.WriteFile(exe, []byte("test executable"), 0o700); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: updateAPITransport(func(req *http.Request) (*http.Response, error) {
		var body string
		switch {
		case strings.Contains(req.URL.Path, "/repos/minhdevtry/agy-byom/"):
			body = `{"tag_name":"v1.0.1"}`
		case strings.Contains(req.URL.Path, "/repos/other/repo/"):
			body = `{"tag_name":"v9.9.9"}`
		default:
			return nil, fmt.Errorf("unexpected update URL: %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	srv.updateChecker = version.NewUpdateCheckerWithConfig(version.Version, "https://api.github.com/repos/minhdevtry/agy-byom/releases/latest", client, time.Hour)
	srv.updateChecker.SetOnRefreshSnapshot(nil)
	if info := srv.updateChecker.Refresh(t.Context()); info.LatestVersion != "1.0.1" {
		t.Fatalf("warm cache: %+v", info)
	}
	var once sync.Once
	srv.selfUpdateExe = func() (string, error) {
		once.Do(func() {
			// resolveSelfUpdateTarget holds updateMu, so calling configureUpdate here would deadlock.
			srv.lastUpdateCfg.Repository = "other/repo"
			apiURL, err := version.ReleaseAPIURLForRepo("other/repo")
			if err != nil {
				t.Fatal(err)
			}
			srv.updateChecker.Configure(apiURL, time.Hour)
			if info := srv.updateChecker.Refresh(t.Context()); info.LatestVersion != "9.9.9" {
				t.Fatalf("refresh changed repo: %+v", info)
			}
		})
		return exe, nil
	}
	rec := updateAPIRequest(srv, http.MethodGet, "/api/v1/update/status", "")
	var out struct {
		Settings config.UpdateConfig `json:"settings"`
		Update   version.UpdateInfo  `json:"update"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !(out.Settings.Repository == "minhdevtry/agy-byom" && out.Update.LatestVersion == "1.0.1") && !(out.Settings.Repository == "other/repo" && out.Update.LatestVersion == "9.9.9") {
		t.Fatalf("repository and update are from different snapshots: %s", rec.Body.String())
	}
}

func TestOverviewUpdateInfoNeverBlocksOnNetwork(t *testing.T) {
	srv := newUpdateTestServer(t)
	release := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulate a slow/hanging GitHub: the overview must not wait for it.
		time.Sleep(3 * time.Second)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"v9.9.9"}`))
	}))
	defer release.Close()
	pointUpdateCheckerAt(t, srv, release.URL, release.Client(), time.Hour)

	start := time.Now()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/overview", nil)
	req.Host = "127.0.0.1:24180"
	srv.Handler().ServeHTTP(rec, req)
	elapsed := time.Since(start)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if elapsed > 2*time.Second {
		t.Fatalf("overview blocked on the update endpoint for %s", elapsed)
	}
}

func TestUpdateCheckEndpointReturnsInfo(t *testing.T) {
	srv := newUpdateTestServer(t)
	release := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"v9.9.9","html_url":"https://example.test/releases/v9.9.9"}`))
	}))
	defer release.Close()
	pointUpdateCheckerAt(t, srv, release.URL, release.Client(), time.Hour)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/update/check", nil)
	req.Host = "127.0.0.1:24180"
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var out version.UpdateInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode update check response: %v", err)
	}
	if !out.UpdateAvailable {
		t.Fatalf("expected updateAvailable=true: %+v", out)
	}
	if out.LatestVersion != "9.9.9" {
		t.Fatalf("unexpected latestVersion %q", out.LatestVersion)
	}
	if out.CurrentVersion != version.Version {
		t.Fatalf("unexpected currentVersion %q", out.CurrentVersion)
	}
}

func TestUpdateCheckExpectedRepository(t *testing.T) {
	srv := newUpdateTestServer(t)
	release := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v9.9.9"}`))
	}))
	defer release.Close()
	pointUpdateCheckerAt(t, srv, release.URL, release.Client(), time.Hour)
	current := srv.lastUpdateCfg.Repository
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"empty body", "", http.StatusOK},
		{"empty object", `{}`, http.StatusOK},
		{"matching repository case insensitive", `{"expectedRepository":"` + strings.ToUpper(current) + `"}`, http.StatusOK},
		{"different repository", `{"expectedRepository":"other/repo"}`, http.StatusConflict},
		{"invalid repository", `{"expectedRepository":"owner/../bad"}`, http.StatusBadRequest},
		{"malformed JSON", `{`, http.StatusBadRequest},
		{"oversized JSON", `{"x":"` + strings.Repeat("a", 64<<10) + `"}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := updateAPIRequest(srv, http.MethodPost, "/api/v1/update/check", tc.body)
			if rec.Code != tc.want {
				t.Fatalf("status=%d body=%s, want %d", rec.Code, rec.Body.String(), tc.want)
			}
			if tc.want == http.StatusConflict {
				var out struct {
					OK         bool   `json:"ok"`
					Repository string `json:"repository"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.OK || out.Repository != current {
					t.Fatalf("conflict body=%s err=%v", rec.Body.String(), err)
				}
			}
		})
	}
}

func TestUpdateCheckRejectsRepositoryChangeDuringRefresh(t *testing.T) {
	srv := newUpdateTestServer(t)
	started, finish := make(chan struct{}), make(chan struct{})
	release := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-finish
		_, _ = w.Write([]byte(`{"tag_name":"v9.9.9"}`))
	}))
	defer release.Close()
	pointUpdateCheckerAt(t, srv, release.URL, release.Client(), time.Hour)
	current := srv.lastUpdateCfg.Repository
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- updateAPIRequest(srv, http.MethodPost, "/api/v1/update/check", `{"expectedRepository":"`+current+`"}`)
	}()
	<-started
	next := srv.lastUpdateCfg
	next.Repository = "other/repo"
	srv.configureUpdate(next)
	close(finish)
	rec := <-done
	var out struct {
		OK         bool   `json:"ok"`
		Repository string `json:"repository"`
	}
	if rec.Code != http.StatusConflict || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.OK || out.Repository != next.Repository {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestUpdateCheckEndpointFailsOpenOnUpstreamError(t *testing.T) {
	srv := newUpdateTestServer(t)
	release := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer release.Close()
	pointUpdateCheckerAt(t, srv, release.URL, release.Client(), time.Hour)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/update/check", nil)
	req.Host = "127.0.0.1:24180"
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 even when the upstream fails, got %d: %s", rec.Code, rec.Body.String())
	}
	var out version.UpdateInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode update check response: %v", err)
	}
	if out.UpdateAvailable {
		t.Fatalf("expected no update on upstream failure: %+v", out)
	}
	if out.Error == "" {
		t.Fatal("expected the failure to be reported in the error field")
	}
}

func TestUpdateCheckEndpointGuards(t *testing.T) {
	srv := newUpdateTestServer(t)
	release := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v9.9.9"}`))
	}))
	defer release.Close()
	pointUpdateCheckerAt(t, srv, release.URL, release.Client(), time.Hour)

	// GET is not allowed.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/update/check", nil)
	req.Host = "127.0.0.1:24180"
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET, got %d: %s", rec.Code, rec.Body.String())
	}

	// Non-loopback Host is blocked like the other admin endpoints.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/update/check", nil)
	req.Host = "evil.example.com:24180"
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for a non-loopback Host, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestUpdateCheckDisabledSkipsNetwork(t *testing.T) {
	t.Setenv(version.UpdateCheckEnvVar, "1")
	srv := newUpdateTestServer(t)
	release := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("update check must not hit the network when disabled")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer release.Close()
	pointUpdateCheckerAt(t, srv, release.URL, release.Client(), time.Hour)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/update/check", nil)
	req.Host = "127.0.0.1:24180"
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var out version.UpdateInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode update check response: %v", err)
	}
	if out.UpdateAvailable {
		t.Fatalf("expected no update when disabled: %+v", out)
	}
	if out.Error == "" {
		t.Fatal("expected the disabled state to be described")
	}
}

func TestUpdateCheckAutoStartDisabledUnderTest(t *testing.T) {
	// The gateway must never perform real GitHub calls from unit tests.
	if updateCheckAutoStartEnabled() {
		t.Fatal("background update checks must stay disabled while running tests")
	}
}

func TestStartUpdateCheckerIsNoopWhenDisabled(t *testing.T) {
	t.Setenv(version.UpdateCheckEnvVar, "yes")
	srv := newUpdateTestServer(t)
	release := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("StartUpdateChecker must not hit the network when disabled")
	}))
	defer release.Close()
	pointUpdateCheckerAt(t, srv, release.URL, release.Client(), 50*time.Millisecond)

	srv.StartUpdateChecker(t.Context())
	time.Sleep(150 * time.Millisecond)
}

func TestStartUpdateCheckerRefreshesInBackground(t *testing.T) {
	srv := newUpdateTestServer(t)
	release := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"v9.9.9"}`))
	}))
	defer release.Close()
	pointUpdateCheckerAt(t, srv, release.URL, release.Client(), 50*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.StartUpdateChecker(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if srv.updateChecker.Cached().UpdateAvailable {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("background update check never populated the cache")
}

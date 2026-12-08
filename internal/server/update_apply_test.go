package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agy-byom/internal/config"
	"agy-byom/internal/version"
)

type updateAPITransport func(*http.Request) (*http.Response, error)

func (f updateAPITransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type updateEOFBody struct {
	io.ReadCloser
	done chan struct{}
}

func (b *updateEOFBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		close(b.done)
	}
	return n, err
}

type updateAPIFixture struct {
	path           string
	requests       atomic.Int32
	releaseVersion atomic.Value
	broken         bool
}

func makeUpdateAPIFixture(t *testing.T) (*Server, *updateAPIFixture) {
	t.Helper()
	t.Setenv(version.UpdateCheckEnvVar, "")
	t.Setenv("AGY_BYOM_CONFIG_DIR", t.TempDir())
	srv := newUpdateTestServer(t)
	f := &updateAPIFixture{path: filepath.Join(t.TempDir(), "agy-byom.exe")}
	f.releaseVersion.Store("99.0.0")
	if err := os.WriteFile(f.path, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	asset, err := version.ReleaseAssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skipf("unsupported test platform: %v", err)
	}
	client := &http.Client{Transport: updateAPITransport(func(req *http.Request) (*http.Response, error) {
		f.requests.Add(1)
		release := f.releaseVersion.Load().(string)
		payload := "verified new binary"
		if release != "99.0.0" {
			payload += " " + release
		}
		hash := sha256.Sum256([]byte(payload))
		metadata, err := json.Marshal(map[string]any{"tag_name": "v" + release, "assets": []map[string]string{
			{"name": asset, "browser_download_url": "https://github.com/minhdevtry/agy-byom/releases/download/v" + release + "/" + asset},
			{"name": "SHA256SUMS.txt", "browser_download_url": "https://github.com/minhdevtry/agy-byom/releases/download/v" + release + "/SHA256SUMS.txt"},
		}})
		if err != nil {
			return nil, err
		}
		body := payload
		if req.URL.Hostname() == "api.github.com" {
			body = string(metadata)
		}
		if strings.HasSuffix(req.URL.Path, "/SHA256SUMS.txt") {
			body = hex.EncodeToString(hash[:]) + "  " + asset + "\n"
			if f.broken {
				body = strings.Repeat("0", 64) + "  " + asset + "\n"
			}
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	srv.selfUpdateExe = func() (string, error) { return f.path, nil }
	srv.selfUpdateOrigin = "release"
	srv.selfUpdateClient = client
	srv.autoStageAllowed = func() bool { return true }
	return srv, f
}

func updateAPIRequest(srv *Server, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = "127.0.0.1:24180"
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestUpdateStatusIsCachedProtectedAndDetectsStagedFile(t *testing.T) {
	srv, f := makeUpdateAPIFixture(t)
	if err := os.WriteFile(f.path+".new", []byte("staged"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := updateAPIRequest(srv, http.MethodGet, "/api/v1/update/status", "")
	var result struct {
		Settings             config.UpdateConfig `json:"settings"`
		BuildOrigin          string              `json:"buildOrigin"`
		Staged               bool                `json:"staged"`
		StagedPath           string              `json:"stagedPath"`
		StagedVersion        string              `json:"stagedVersion"`
		UnverifiedStagedPath string              `json:"unverifiedStagedPath"`
		StagedWarning        string              `json:"stagedWarning"`
		RestartRequired      bool                `json:"restartRequired"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Settings.Mode != "notify" || result.BuildOrigin != "release" || result.Staged || result.StagedPath != "" || result.UnverifiedStagedPath != f.path+".new" || result.StagedWarning != "missing_meta" || result.RestartRequired || f.requests.Load() != 0 {
		t.Fatalf("unverified status=%d body=%s network calls=%d", rec.Code, rec.Body.String(), f.requests.Load())
	}
	digest := sha256.Sum256([]byte("staged"))
	metadata := version.StagedUpdateInfo{Version: "99.0.0", Repository: "minhdevtry/agy-byom", SHA256: hex.EncodeToString(digest[:]), StagedAt: "2026-01-01T00:00:00Z"}
	data, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.path+".new.meta", data, 0o600); err != nil {
		t.Fatal(err)
	}
	rec = updateAPIRequest(srv, http.MethodGet, "/api/v1/update/status", "")
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil || !result.Staged || result.StagedPath != f.path+".new" || result.StagedVersion != "99.0.0" || result.UnverifiedStagedPath != "" || !result.RestartRequired || f.requests.Load() != 0 {
		t.Fatalf("verified status=%d body=%s network calls=%d", rec.Code, rec.Body.String(), f.requests.Load())
	}
	for _, route := range []struct{ method, path string }{{http.MethodPost, "/api/v1/update/status"}, {http.MethodGet, "/api/v1/update/apply"}} {
		r := updateAPIRequest(srv, route.method, route.path, "")
		if r.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s = %d", route.method, route.path, r.Code)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/update/status", nil)
	req.Host = "evil.test:24180"
	r := httptest.NewRecorder()
	srv.Handler().ServeHTTP(r, req)
	if r.Code != http.StatusForbidden {
		t.Fatalf("unsafe host status=%d", r.Code)
	}
}

func TestUpdateApplyEndpointUsesOnlyVerifiedFixture(t *testing.T) {
	srv, f := makeUpdateAPIFixture(t)
	rec := updateAPIRequest(srv, http.MethodPost, "/api/v1/update/apply", `{}`)
	var out struct {
		OK     bool                 `json:"ok"`
		Result version.UpdateResult `json:"result"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil || !out.OK || !out.Result.Applied || !out.Result.RestartRequired {
		t.Fatalf("apply=%d %s", rec.Code, rec.Body.String())
	}
	binary, err := os.ReadFile(f.path)
	if err != nil || string(binary) != "verified new binary" {
		t.Fatalf("target=%q err=%v", binary, err)
	}
	backup, err := os.ReadFile(f.path + ".bak")
	if err != nil || string(backup) != "old binary" {
		t.Fatalf("backup=%q err=%v", backup, err)
	}
	status := updateAPIRequest(srv, http.MethodGet, "/api/v1/update/status", "")
	if !strings.Contains(status.Body.String(), `"applied":true`) {
		t.Fatalf("status lost last result: %s", status.Body.String())
	}
}

func TestUpdateApplyExpectedRepositoryMismatchHasNoSideEffects(t *testing.T) {
	srv, f := makeUpdateAPIFixture(t)
	rec := updateAPIRequest(srv, http.MethodPost, "/api/v1/update/apply", `{"repository":"other/repo","expectedRepository":"other/repo"}`)
	var out struct {
		OK         bool   `json:"ok"`
		Repository string `json:"repository"`
	}
	if rec.Code != http.StatusConflict || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.OK || out.Repository != srv.lastUpdateCfg.Repository {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	binary, err := os.ReadFile(f.path)
	if err != nil || string(binary) != "old binary" || f.requests.Load() != 0 {
		t.Fatalf("binary=%q err=%v requests=%d", binary, err, f.requests.Load())
	}
	for _, suffix := range []string{".bak", ".new", ".new.meta"} {
		if _, err := os.Stat(f.path + suffix); !os.IsNotExist(err) {
			t.Fatalf("unexpected file %s: %v", suffix, err)
		}
	}
}

func TestUpdateApplyEndpointRejectsBadRequestsAndUnverifiedAssets(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		origin     string
		broken     bool
		want       int
	}{
		{"malformed JSON", `{`, "release", false, http.StatusBadRequest},
		{"invalid repo", `{"repository":"owner/../bad"}`, "release", false, http.StatusBadRequest},
		{"invalid expected repo", `{"expectedRepository":"owner/../bad"}`, "release", false, http.StatusBadRequest},
		{"oversize body", `{"x":"` + strings.Repeat("a", 64<<10) + `"}`, "release", false, http.StatusBadRequest},
		{"source without force", `{}`, "source", false, http.StatusBadRequest},
		{"source with force", `{"force":true}`, "source", false, http.StatusOK},
		{"wrong checksum", `{}`, "release", true, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, f := makeUpdateAPIFixture(t)
			srv.selfUpdateOrigin = tc.origin
			f.broken = tc.broken
			rec := updateAPIRequest(srv, http.MethodPost, "/api/v1/update/apply", tc.body)
			if rec.Code != tc.want {
				t.Fatalf("apply=%d body=%s want=%d", rec.Code, rec.Body.String(), tc.want)
			}
			if tc.want != http.StatusOK {
				b, err := os.ReadFile(f.path)
				if err != nil || string(b) != "old binary" {
					t.Fatalf("failure changed binary: %q %v", b, err)
				}
			}
		})
	}
}

func TestUpdateSettingsReconfigureOnlyWhenChanged(t *testing.T) {
	srv := newUpdateTestServer(t)
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"tag_name":"v99.0.0"}`) }))
	defer fixture.Close()
	pointUpdateCheckerAt(t, srv, fixture.URL, fixture.Client(), time.Hour)
	srv.updateChecker.Refresh(context.Background())
	cfg := srv.store.Get()
	cfg.Routing.DefaultModel = "other/model"
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	if got := srv.updateChecker.Cached(); got.LatestVersion != "99.0.0" {
		t.Fatalf("unrelated save reset update cache: %+v", got)
	}
	cfg = srv.store.Get()
	cfg.Update.Repository = "example/repo"
	cfg.Update.CheckIntervalHours = 12
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	if got := srv.updateChecker.Cached(); got.LatestVersion != "" {
		t.Fatalf("repo change retained old cache: %+v", got)
	}
	if got := srv.updateChecker.TTL(); got != 12*time.Hour {
		t.Fatalf("interval=%s", got)
	}
}

func TestLegacyConfigPutPreservesOmittedUpdatePolicy(t *testing.T) {
	for _, tc := range []struct{ name, update, wantMode string }{
		{"omitted", "", "auto-stage"},
		{"null", "null", "auto-stage"},
		{"explicit", `{"mode":"off","checkIntervalHours":12,"repository":"other/repo"}`, "off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := makeUpdateAPIFixture(t)
			cfg := srv.store.Get()
			cfg.Update.Mode, cfg.Update.Repository = "auto-stage", "local/repo"
			if err := srv.store.Save(cfg); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(data, &fields); err != nil {
				t.Fatal(err)
			}
			delete(fields, "update")
			if tc.update != "" {
				fields["update"] = json.RawMessage(tc.update)
			}
			data, err = json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			rec := updateAPIRequest(srv, http.MethodPut, "/api/v1/config", string(data))
			if rec.Code != http.StatusOK {
				t.Fatalf("config PUT=%d %s", rec.Code, rec.Body.String())
			}
			got := srv.store.Get().Update
			if got.Mode != tc.wantMode || (tc.wantMode == "auto-stage" && got != cfg.Update) || (tc.wantMode == "off" && got.Repository != "other/repo") {
				t.Fatalf("update policy=%+v", got)
			}
		})
	}
}

func TestConfigPutRejectsNonObjectAndOversizedBody(t *testing.T) {
	for _, body := range []string{"null", "[]", "{}" + strings.Repeat(" ", 2<<20)} {
		srv, _ := makeUpdateAPIFixture(t)
		rec := updateAPIRequest(srv, http.MethodPut, "/api/v1/config", body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid config PUT=%d", rec.Code)
		}
	}
}

func TestAutoStagePolicyChangeCancelsDownload(t *testing.T) {
	for _, change := range []string{"notify", "off", "repository"} {
		t.Run(change, func(t *testing.T) {
			srv, f := makeUpdateAPIFixture(t)
			cfg := srv.store.Get()
			cfg.Update.Mode = "auto-stage"
			if err := srv.store.Save(cfg); err != nil {
				t.Fatal(err)
			}
			started, release := make(chan struct{}), make(chan struct{})
			var blocked atomic.Bool
			original := srv.selfUpdateClient.Transport
			srv.selfUpdateClient = &http.Client{Transport: updateAPITransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Hostname() != "api.github.com" && !strings.HasSuffix(req.URL.Path, "/SHA256SUMS.txt") && blocked.CompareAndSwap(false, true) {
					close(started)
					<-release
				}
				return original.RoundTrip(req)
			})}
			done := make(chan struct{})
			info := version.UpdateInfo{CurrentVersion: version.Version, LatestVersion: "99.0.0", UpdateAvailable: true}
			go func() { srv.afterUpdateCheck(info); close(done) }()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				close(release)
				t.Fatal("download did not start")
			}
			cfg = srv.store.Get()
			if change == "repository" {
				cfg.Update.Repository = "other/repo"
			} else {
				cfg.Update.Mode = change
			}
			if err := srv.store.Save(cfg); err != nil {
				close(release)
				t.Fatal(err)
			}
			close(release)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("update did not finish")
			}
			if b, err := os.ReadFile(f.path); err != nil || string(b) != "old binary" {
				t.Fatalf("policy change did not stop update: %q, %v", b, err)
			}
			if srv.lastUpdateError != "" || srv.lastFailedVersion != "" || srv.autoStageInFlight {
				t.Fatalf("cancellation recorded as failure: %q %q", srv.lastUpdateError, srv.lastFailedVersion)
			}
			cfg = srv.store.Get()
			cfg.Update.Mode = "auto-stage"
			if err := srv.store.Save(cfg); err != nil {
				t.Fatal(err)
			}
			srv.afterUpdateCheck(info)
			if b, err := os.ReadFile(f.path); err != nil || string(b) != "verified new binary" {
				t.Fatalf("re-enable did not update: %q, %v", b, err)
			}
		})
	}
}

func TestAutoStagePolicyChangeWaitsForSwapBarrier(t *testing.T) {
	for _, change := range []string{"notify", "off", "repository"} {
		t.Run(change, func(t *testing.T) {
			srv, f := makeUpdateAPIFixture(t)
			cfg := srv.store.Get()
			cfg.Update.Mode = "auto-stage"
			if err := srv.store.Save(cfg); err != nil {
				t.Fatal(err)
			}
			srv.autoStageSwapMu.Lock()
			locked := true
			defer func() {
				if locked {
					srv.autoStageSwapMu.Unlock()
				}
			}()
			ready := make(chan struct{})
			requestContext := make(chan context.Context, 1)
			original := srv.selfUpdateClient.Transport
			srv.selfUpdateClient = &http.Client{Transport: updateAPITransport(func(req *http.Request) (*http.Response, error) {
				resp, err := original.RoundTrip(req)
				if err == nil && req.URL.Hostname() != "api.github.com" && !strings.HasSuffix(req.URL.Path, "/SHA256SUMS.txt") {
					requestContext <- req.Context()
					resp.Body = &updateEOFBody{ReadCloser: resp.Body, done: ready}
				}
				return resp, err
			})}
			updateDone := make(chan struct{})
			info := version.UpdateInfo{CurrentVersion: version.Version, LatestVersion: "99.0.0", UpdateAvailable: true}
			go func() { srv.afterUpdateCheck(info); close(updateDone) }()
			select {
			case <-ready:
			case <-time.After(5 * time.Second):
				t.Fatal("download did not finish")
			}
			ctx := <-requestContext
			cfg = srv.store.Get()
			if change == "repository" {
				cfg.Update.Repository = "other/repo"
			} else {
				cfg.Update.Mode = change
			}
			saveDone := make(chan error, 1)
			go func() { saveDone <- srv.store.Save(cfg) }()
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("policy change did not cancel update")
			}
			select {
			case err := <-saveDone:
				t.Fatalf("policy save returned before swap barrier released: %v", err)
			default:
			}
			srv.autoStageSwapMu.Unlock()
			locked = false
			select {
			case err := <-saveDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("policy save did not finish")
			}
			select {
			case <-updateDone:
			case <-time.After(5 * time.Second):
				t.Fatal("update did not finish")
			}
			if b, err := os.ReadFile(f.path); err != nil || string(b) != "old binary" {
				t.Fatalf("cancelled update changed binary: %q %v", b, err)
			}
		})
	}
}

func TestUpdateApplyKeepsStableExecutablePath(t *testing.T) {
	srv, f := makeUpdateAPIFixture(t)
	var calls atomic.Int32
	srv.selfUpdateExe = func() (string, error) {
		if calls.Add(1) == 1 {
			return f.path, nil
		}
		return f.path + ".bak", nil
	}
	for i := 0; i < 2; i++ {
		rec := updateAPIRequest(srv, http.MethodPost, "/api/v1/update/apply", `{}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("apply %d = %d %s", i+1, rec.Code, rec.Body.String())
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("executable resolved %d times", calls.Load())
	}
	if b, err := os.ReadFile(f.path + ".bak"); err != nil || string(b) != "old binary" {
		t.Fatalf("backup changed: %q %v", b, err)
	}
}

func TestAutoStageCompletedBeforePolicyChangeRetainsResult(t *testing.T) {
	srv, f := makeUpdateAPIFixture(t)
	cfg := srv.store.Get()
	cfg.Update.Mode = "auto-stage"
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	finishedSwap, release := make(chan struct{}), make(chan struct{})
	var clockCalls atomic.Int32
	srv.nowFunc = func() time.Time {
		if clockCalls.Add(1) == 2 {
			close(finishedSwap)
			<-release
		}
		return time.Now()
	}
	done := make(chan struct{})
	info := version.UpdateInfo{CurrentVersion: version.Version, LatestVersion: "99.0.0", UpdateAvailable: true}
	go func() { srv.afterUpdateCheck(info); close(done) }()
	select {
	case <-finishedSwap:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("update did not complete replacement")
	}
	if b, err := os.ReadFile(f.path); err != nil || string(b) != "verified new binary" {
		close(release)
		t.Fatalf("replacement=%q err=%v", b, err)
	}
	cfg = srv.store.Get()
	cfg.Update.Mode = "notify"
	if err := srv.store.Save(cfg); err != nil {
		close(release)
		t.Fatal(err)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("update did not finish recording result")
	}
	if srv.lastUpdateResult == nil || !srv.lastUpdateResult.Applied || srv.lastCompletedVersion != "99.0.0" || srv.lastUpdateError != "" {
		t.Fatalf("completed result lost: result=%+v completed=%q error=%q", srv.lastUpdateResult, srv.lastCompletedVersion, srv.lastUpdateError)
	}
	cfg = srv.store.Get()
	cfg.Update.Mode = "auto-stage"
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	before := f.requests.Load()
	srv.afterUpdateCheck(info)
	if after := f.requests.Load(); after != before {
		t.Fatalf("completed release repeated: %d -> %d requests", before, after)
	}
}

// holdFinishedAutoStage pauses an attempt after ApplyUpdate but before recording its result.
func holdFinishedAutoStage(t *testing.T, srv *Server) (func(), <-chan struct{}) {
	t.Helper()
	finishedSwap, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var clockCalls atomic.Int32
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	srv.nowFunc = func() time.Time {
		if clockCalls.Add(1) == 2 {
			close(finishedSwap)
			<-release
		}
		return time.Now()
	}
	go func() {
		srv.afterUpdateCheck(version.UpdateInfo{CurrentVersion: version.Version, LatestVersion: "99.0.0", UpdateAvailable: true})
		close(done)
	}()
	t.Cleanup(func() {
		unblock()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("held auto-stage attempt did not finish")
		}
	})
	select {
	case <-finishedSwap:
	case <-time.After(5 * time.Second):
		t.Fatal("auto-stage did not complete replacement")
	}
	return unblock, done
}

func TestAutoStageDelayedAttemptDoesNotOverwriteNewerAttemptResult(t *testing.T) {
	srv, f := makeUpdateAPIFixture(t)
	cfg := srv.store.Get()
	cfg.Update.Mode = "auto-stage"
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	unblock, done := holdFinishedAutoStage(t, srv)
	cfg.Update.Mode = "notify"
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Update.Mode = "auto-stage"
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	f.releaseVersion.Store("100.0.0")
	srv.afterUpdateCheck(version.UpdateInfo{CurrentVersion: version.Version, LatestVersion: "100.0.0", UpdateAvailable: true})
	if srv.lastUpdateResult == nil || srv.lastUpdateResult.LatestVersion != "100.0.0" || srv.lastCompletedVersion != "100.0.0" {
		t.Fatalf("newer attempt not recorded: result=%+v completed=%q", srv.lastUpdateResult, srv.lastCompletedVersion)
	}
	unblock()
	<-done
	if srv.lastUpdateResult == nil || srv.lastUpdateResult.LatestVersion != "100.0.0" || srv.lastCompletedVersion != "100.0.0" || srv.autoStageInFlight || srv.activeAutoStageSeq != 0 {
		t.Fatalf("older attempt overwrote newer result: result=%+v completed=%q inFlight=%t active=%d", srv.lastUpdateResult, srv.lastCompletedVersion, srv.autoStageInFlight, srv.activeAutoStageSeq)
	}
}

func TestAutoStageDelayedAttemptDoesNotOverwriteManualApply(t *testing.T) {
	srv, f := makeUpdateAPIFixture(t)
	cfg := srv.store.Get()
	cfg.Update.Mode = "auto-stage"
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	unblock, done := holdFinishedAutoStage(t, srv)
	f.releaseVersion.Store("100.0.0")
	rec := updateAPIRequest(srv, http.MethodPost, "/api/v1/update/apply", `{}`)
	if rec.Code != http.StatusOK || srv.lastUpdateResult == nil || srv.lastUpdateResult.LatestVersion != "100.0.0" {
		t.Fatalf("manual apply not recorded: status=%d body=%s result=%+v", rec.Code, rec.Body.String(), srv.lastUpdateResult)
	}
	unblock()
	<-done
	if srv.lastUpdateResult == nil || srv.lastUpdateResult.LatestVersion != "100.0.0" || srv.lastCompletedVersion != "100.0.0" || srv.autoStageInFlight || srv.activeAutoStageSeq != 0 || srv.autoStageCancel != nil {
		t.Fatalf("older attempt overwrote manual result or left active state: result=%+v completed=%q inFlight=%t active=%d cancel=%t", srv.lastUpdateResult, srv.lastCompletedVersion, srv.autoStageInFlight, srv.activeAutoStageSeq, srv.autoStageCancel != nil)
	}
	f.releaseVersion.Store("101.0.0")
	srv.afterUpdateCheck(version.UpdateInfo{CurrentVersion: version.Version, LatestVersion: "101.0.0", UpdateAvailable: true})
	if srv.lastUpdateResult == nil || srv.lastUpdateResult.LatestVersion != "101.0.0" || srv.lastCompletedVersion != "101.0.0" {
		t.Fatalf("auto-stage did not resume: result=%+v completed=%q", srv.lastUpdateResult, srv.lastCompletedVersion)
	}
}

func TestAutoStageRequiresOptInAndNeverRepeatsVersion(t *testing.T) {
	for _, tc := range []struct {
		name, mode, origin              string
		allowed, disabled, wantDownload bool
	}{
		{"notify", "notify", "release", true, false, false},
		{"off", "off", "release", true, false, false},
		{"source", "auto-stage", "source", true, false, false},
		{"test process", "auto-stage", "release", false, false, false},
		{"disabled", "auto-stage", "release", true, true, false},
		{"opt in", "auto-stage", "release", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, f := makeUpdateAPIFixture(t)
			srv.selfUpdateOrigin = tc.origin
			srv.autoStageAllowed = func() bool { return tc.allowed }
			cfg := srv.store.Get()
			cfg.Update.Mode = tc.mode
			if err := srv.store.Save(cfg); err != nil {
				t.Fatal(err)
			}
			if tc.disabled {
				t.Setenv(version.UpdateCheckEnvVar, "1")
			}
			info := version.UpdateInfo{CurrentVersion: version.Version, LatestVersion: "99.0.0", UpdateAvailable: true}
			srv.afterUpdateCheck(info)
			count := f.requests.Load()
			if (count > 0) != tc.wantDownload {
				t.Fatalf("download requests=%d wantDownload=%t", count, tc.wantDownload)
			}
			srv.afterUpdateCheck(info)
			if f.requests.Load() != count {
				t.Fatalf("same release downloaded twice: %d then %d", count, f.requests.Load())
			}
			if tc.wantDownload {
				b, err := os.ReadFile(f.path)
				if err != nil || string(b) != "verified new binary" {
					t.Fatalf("target=%q err=%v", b, err)
				}
			}
		})
	}
}

func TestAutoStageSkipsReleaseAlreadyManuallyApplied(t *testing.T) {
	srv, f := makeUpdateAPIFixture(t)
	cfg := srv.store.Get()
	cfg.Update.Mode = "auto-stage"
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	rec := updateAPIRequest(srv, http.MethodPost, "/api/v1/update/apply", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("manual apply: %d %s", rec.Code, rec.Body.String())
	}
	before := f.requests.Load()
	srv.afterUpdateCheck(version.UpdateInfo{CurrentVersion: version.Version, LatestVersion: "99.0.0", UpdateAvailable: true})
	if after := f.requests.Load(); after != before {
		t.Fatalf("already applied release downloaded again: %d -> %d", before, after)
	}
	backup, err := os.ReadFile(f.path + ".bak")
	if err != nil || string(backup) != "old binary" {
		t.Fatalf("original backup lost: %q %v", backup, err)
	}
}

func TestAutoStageRetriesFailedVersionAfterCooldown(t *testing.T) {
	srv, f := makeUpdateAPIFixture(t)
	start := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	now := start
	srv.nowFunc = func() time.Time { return now }
	if srv.failedRetryCooldown != 30*time.Minute {
		t.Fatalf("retry cooldown=%s", srv.failedRetryCooldown)
	}
	f.broken = true
	cfg := srv.store.Get()
	cfg.Update.Mode = "auto-stage"
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	info := version.UpdateInfo{CurrentVersion: version.Version, LatestVersion: "99.0.0", UpdateAvailable: true}
	srv.afterUpdateCheck(info)
	before := f.requests.Load()
	if before == 0 || srv.lastUpdateError == "" {
		t.Fatalf("failed fixture not recorded: requests=%d error=%q", before, srv.lastUpdateError)
	}
	now = start.Add(5 * time.Minute)
	srv.afterUpdateCheck(info)
	if after := f.requests.Load(); after != before {
		t.Fatalf("failed release retried before cooldown: %d -> %d", before, after)
	}
	now = start.Add(31 * time.Minute)
	f.broken = false
	srv.afterUpdateCheck(info)
	after := f.requests.Load()
	binary, err := os.ReadFile(f.path)
	if after <= before || err != nil || string(binary) != "verified new binary" || srv.lastUpdateError != "" {
		t.Fatalf("retry failed: requests=%d -> %d binary=%q read=%v error=%q", before, after, binary, err, srv.lastUpdateError)
	}
	now = start.Add(62 * time.Minute)
	srv.afterUpdateCheck(info)
	if got := f.requests.Load(); got != after {
		t.Fatalf("completed release downloaded again: %d -> %d", after, got)
	}
}

func TestAutoStageSuppressesConcurrentInFlightAttempt(t *testing.T) {
	srv, _ := makeUpdateAPIFixture(t)
	cfg := srv.store.Get()
	cfg.Update.Mode = "auto-stage"
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	original := srv.selfUpdateClient.Transport
	var calls atomic.Int32
	srv.selfUpdateClient = &http.Client{Transport: updateAPITransport(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return original.RoundTrip(req)
	})}
	firstDone, secondDone := make(chan struct{}), make(chan struct{})
	info := version.UpdateInfo{CurrentVersion: version.Version, LatestVersion: "99.0.0", UpdateAvailable: true}
	go func() { srv.afterUpdateCheck(info); close(firstDone) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first update did not reach fixture")
	}
	newer := info
	newer.LatestVersion = "99.0.1"
	go func() { srv.afterUpdateCheck(newer); close(secondDone) }()
	returnedWhileHeld := false
	select {
	case <-secondDone:
		returnedWhileHeld = true
	case <-time.After(250 * time.Millisecond):
	}
	whileHeld := calls.Load()
	close(release)
	released = true
	select {
	case <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("first update did not finish")
	}
	if !returnedWhileHeld {
		select {
		case <-secondDone:
		case <-time.After(5 * time.Second):
			t.Fatal("second update did not finish")
		}
	}
	if !returnedWhileHeld || whileHeld != 1 {
		t.Fatalf("concurrent auto-stage was not suppressed: returned=%t calls=%d", returnedWhileHeld, whileHeld)
	}
}

func TestManualApplyDoesNotReplaceNewRepositoryCache(t *testing.T) {
	srv, f := makeUpdateAPIFixture(t)
	startedA, releaseA := make(chan struct{}), make(chan struct{})
	startedB, releaseB := make(chan struct{}), make(chan struct{})
	var releaseAOnce, releaseBOnce sync.Once
	t.Cleanup(func() { releaseAOnce.Do(func() { close(releaseA) }); releaseBOnce.Do(func() { close(releaseB) }) })
	original := srv.selfUpdateClient.Transport
	srv.selfUpdateClient = &http.Client{Transport: updateAPITransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() == "api.github.com" {
			close(startedA)
			<-releaseA
		}
		return original.RoundTrip(req)
	})}
	checkerClient := &http.Client{Transport: updateAPITransport(func(req *http.Request) (*http.Response, error) {
		close(startedB)
		<-releaseB
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"tag_name":"v7.0.0"}`)), Request: req}, nil
	})}
	initialURL, _ := version.ReleaseAPIURLForRepo(srv.store.Get().Update.Repository)
	srv.updateChecker = version.NewUpdateCheckerWithConfig(version.Version, initialURL, checkerClient, time.Hour)
	applyDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { applyDone <- updateAPIRequest(srv, http.MethodPost, "/api/v1/update/apply", `{}`) }()
	select {
	case <-startedA:
	case <-time.After(5 * time.Second):
		t.Fatal("manual update did not start")
	}
	cfg := srv.store.Get()
	cfg.Update.Repository = "other/repo"
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	refreshDone := make(chan struct{})
	go func() { srv.updateChecker.Refresh(context.Background()); close(refreshDone) }()
	select {
	case <-startedB:
	case <-time.After(5 * time.Second):
		t.Fatal("new repository refresh did not start")
	}
	releaseAOnce.Do(func() { close(releaseA) })
	select {
	case rec := <-applyDone:
		if rec.Code != http.StatusOK {
			t.Fatalf("manual apply = %d %s", rec.Code, rec.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("manual update did not finish")
	}
	releaseBOnce.Do(func() { close(releaseB) })
	<-refreshDone
	if got := srv.updateChecker.Cached(); got.LatestVersion != "7.0.0" {
		t.Fatalf("new repository cache overwritten: %+v", got)
	}
	if f.requests.Load() == 0 {
		t.Fatal("manual update did not use fixture")
	}
}

func TestUpdateApplyRejectsExternallyReplacedBinary(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%v", force), func(t *testing.T) {
			srv, f := makeUpdateAPIFixture(t)
			if _, _, _, err := srv.resolveSelfUpdateTarget(); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f.path, []byte("external binary"), 0o755); err != nil {
				t.Fatal(err)
			}
			body := `{}`
			if force {
				body = `{"force":true}`
			}
			rec := updateAPIRequest(srv, http.MethodPost, "/api/v1/update/apply", body)
			got, err := os.ReadFile(f.path)
			if rec.Code != http.StatusBadRequest || err != nil || string(got) != "external binary" || f.requests.Load() != 0 {
				t.Fatalf("status=%d body=%s binary=%q err=%v calls=%d", rec.Code, rec.Body.String(), got, err, f.requests.Load())
			}
		})
	}
}

func TestAutoStageIgnoresStaleRepositorySnapshot(t *testing.T) {
	srv, f := makeUpdateAPIFixture(t)
	cfg := srv.store.Get()
	cfg.Update.Mode = "auto-stage"
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	oldURL, _ := version.ReleaseAPIURLForRepo(cfg.Update.Repository)
	if !srv.updateChecker.RecordUpdateForURL(oldURL, version.UpdateInfo{CurrentVersion: version.Version, LatestVersion: "99.0.0", UpdateAvailable: true}) {
		t.Fatal("could not seed old cache")
	}
	old := srv.updateChecker.Snapshot()
	cfg.Update.Repository = "other/repo"
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	srv.afterUpdateCheckSnapshot(old)
	if f.requests.Load() != 0 {
		t.Fatalf("stale callback started %d requests", f.requests.Load())
	}
}

func TestAutoStageStartsWhenFreshNotifyCacheIsEnabled(t *testing.T) {
	srv, f := makeUpdateAPIFixture(t)
	cfg := srv.store.Get()
	apiURL, _ := version.ReleaseAPIURLForRepo(cfg.Update.Repository)
	if !srv.updateChecker.RecordUpdateForURL(apiURL, version.UpdateInfo{CurrentVersion: version.Version, LatestVersion: "99.0.0", UpdateAvailable: true}) {
		t.Fatal("could not seed cache")
	}
	cfg.Update.Mode = "auto-stage"
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	for {
		b, _ := os.ReadFile(f.path)
		srv.updateMu.Lock()
		running := srv.autoStageInFlight
		srv.updateMu.Unlock()
		if string(b) == "verified new binary" && !running {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("fresh cache did not start update: binary=%q requests=%d", b, f.requests.Load())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestUpdateStatusRecognizesVerifiedOneOffRepositoryStage(t *testing.T) {
	srv, f := makeUpdateAPIFixture(t)
	stage := []byte("staged one-off binary")
	digest := sha256.Sum256(stage)
	meta, err := json.Marshal(version.StagedUpdateInfo{Version: "99.0.0", Repository: "other/repo", SHA256: hex.EncodeToString(digest[:]), StagedAt: "2026-01-01T00:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.path+".new", stage, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.path+".new.meta", meta, 0o600); err != nil {
		t.Fatal(err)
	}
	before := updateAPIRequest(srv, http.MethodGet, "/api/v1/update/status", "")
	if !strings.Contains(before.Body.String(), `"stagedWarning":"repo_mismatch"`) {
		t.Fatalf("unrecognized stage trusted: %s", before.Body.String())
	}
	srv.recordAppliedUpdate(version.UpdateResult{Staged: true, Repository: "other/repo"})
	after := updateAPIRequest(srv, http.MethodGet, "/api/v1/update/status", "")
	if !strings.Contains(after.Body.String(), `"staged":true`) || !strings.Contains(after.Body.String(), `"stagedRepository":"other/repo"`) {
		t.Fatalf("verified one-off stage not recognized: %s", after.Body.String())
	}
	if err := os.WriteFile(f.path+".new", []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	tampered := updateAPIRequest(srv, http.MethodGet, "/api/v1/update/status", "")
	if !strings.Contains(tampered.Body.String(), `"staged":false`) || !strings.Contains(tampered.Body.String(), `"stagedWarning":"hash_mismatch"`) {
		t.Fatalf("tampered stage trusted: %s", tampered.Body.String())
	}
}

func TestAutoStagePreservesOtherRepositoryStage(t *testing.T) {
	srv, f := makeUpdateAPIFixture(t)
	stage := []byte("other repository binary")
	digest := sha256.Sum256(stage)
	meta, err := json.Marshal(version.StagedUpdateInfo{Version: "99.0.0", Repository: "other/repo", SHA256: hex.EncodeToString(digest[:]), StagedAt: "2026-01-01T00:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.path+".new", stage, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.path+".new.meta", meta, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := srv.store.Get()
	cfg.Update.Mode = "auto-stage"
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	srv.afterUpdateCheck(version.UpdateInfo{CurrentVersion: version.Version, LatestVersion: "99.0.0", UpdateAvailable: true})
	got, err := os.ReadFile(f.path + ".new")
	binary, binaryErr := os.ReadFile(f.path)
	if err != nil || binaryErr != nil || string(got) != string(stage) || string(binary) != "old binary" || srv.lastUpdateError == "" {
		t.Fatalf("other stage overwritten: staged=%q binary=%q error=%q", got, binary, srv.lastUpdateError)
	}
}

func TestReloadConfigSerializesWithOptOut(t *testing.T) {
	srv, _ := makeUpdateAPIFixture(t)
	cfg := srv.store.Get()
	cfg.Update.Mode = "auto-stage"
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	srv.store.OnChange(func(current config.Config) {
		if current.Update.Mode == "auto-stage" {
			close(entered)
			<-release
		}
	})
	reloaded := make(chan *httptest.ResponseRecorder, 1)
	go func() { reloaded <- updateAPIRequest(srv, http.MethodPost, "/api/v1/reload", "") }()
	select {
	case <-entered:
	case rec := <-reloaded:
		t.Fatalf("reload returned before notifying listener: %d %s", rec.Code, rec.Body.String())
	case <-time.After(5 * time.Second):
		t.Fatal("reload did not notify listener")
	}
	cfg.Update.Mode = "off"
	saved := make(chan error, 1)
	go func() { saved <- srv.store.Save(cfg) }()
	releaseOnce.Do(func() { close(release) })
	if rec := <-reloaded; rec.Code != http.StatusOK {
		t.Fatalf("reload=%d %s", rec.Code, rec.Body.String())
	}
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	srv.updateMu.Lock()
	mode := srv.lastUpdateCfg.Mode
	srv.updateMu.Unlock()
	if got := srv.store.Get().Update.Mode; got != "off" || mode != "off" {
		t.Fatalf("opt-out lost: store=%q server=%q", got, mode)
	}
}

func TestAutoStageRunsAfterSuccessfulBackgroundRefresh(t *testing.T) {
	srv, f := makeUpdateAPIFixture(t)
	cfg := srv.store.Get()
	cfg.Update.Mode = "auto-stage"
	if err := srv.store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	api, _ := version.ReleaseAPIURLForRepo(cfg.Update.Repository)
	srv.updateChecker = version.NewUpdateCheckerWithConfig(version.Version, api, srv.selfUpdateClient, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.StartUpdateChecker(ctx)
	deadline := time.After(3 * time.Second)
	for {
		b, _ := os.ReadFile(f.path)
		if string(b) == "verified new binary" {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("background updater did not run (%d requests)", f.requests.Load())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

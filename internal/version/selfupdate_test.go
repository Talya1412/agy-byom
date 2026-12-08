package version

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type updateRoundTripFunc func(*http.Request) (*http.Response, error)

func (f updateRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type releaseFixture struct {
	binary   string
	sums     string
	metadata string
	calls    atomic.Int32
}

func updateFixture(t *testing.T) (UpdateOptions, *releaseFixture) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "agy-byom.exe")
	if err := os.WriteFile(path, []byte("old executable"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := &releaseFixture{binary: "new release bytes"}
	hash := sha256.Sum256([]byte(f.binary))
	f.sums = hex.EncodeToString(hash[:]) + "  agy-byom-windows-amd64.exe\n"
	metadata, err := json.Marshal(map[string]any{"tag_name": "v9.0.0", "draft": false, "prerelease": false, "assets": []map[string]string{
		{"name": "agy-byom-windows-amd64.exe", "browser_download_url": "https://github.com/owner/repo/releases/download/v9.0.0/agy-byom-windows-amd64.exe"},
		{"name": "SHA256SUMS.txt", "browser_download_url": "https://github.com/owner/repo/releases/download/v9.0.0/SHA256SUMS.txt"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	f.metadata = string(metadata)
	client := &http.Client{Transport: updateRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		f.calls.Add(1)
		var body string
		switch {
		case req.URL.Hostname() == "api.github.com":
			body = f.metadata
		case strings.HasSuffix(req.URL.Path, "/SHA256SUMS.txt"):
			body = f.sums
		case strings.HasSuffix(req.URL.Path, "/agy-byom-windows-amd64.exe"):
			body = f.binary
		default:
			return nil, fmt.Errorf("unexpected fixture URL: %s", req.URL)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	return UpdateOptions{Repository: "owner/repo", CurrentVersion: "1.0.0", ExecutablePath: path, BuildOrigin: "release", GOOS: "windows", GOARCH: "amd64", LockPath: filepath.Join(dir, "update.lock"), HTTPClient: client}, f
}

func readUpdateFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Base(path), err)
	}
	return string(b)
}

func TestUpdateCheckerReconfigureDiscardsOldInFlightResult(t *testing.T) {
	t.Setenv(UpdateCheckEnvVar, "")
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			close(started)
			<-release
			_, _ = io.WriteString(w, `{"tag_name":"v9.0.0"}`)
			return
		}
		_, _ = io.WriteString(w, `{"tag_name":"v2.0.0"}`)
	}))
	defer srv.Close()
	checker := NewUpdateCheckerWithConfig("1.0.0", srv.URL+"/old", srv.Client(), time.Hour)
	done := make(chan struct{})
	go func() { checker.Refresh(context.Background()); close(done) }()
	<-started
	checker.Configure(srv.URL+"/new", 2*time.Hour)
	close(release)
	<-done
	if checker.TTL() != 2*time.Hour {
		t.Fatalf("TTL was not changed: %s", checker.TTL())
	}
	if got := checker.Cached(); got.LatestVersion != "" || got.UpdateAvailable {
		t.Fatalf("old result cached after repo change: %+v", got)
	}
	if got := checker.Refresh(context.Background()); got.LatestVersion != "2.0.0" || !got.UpdateAvailable {
		t.Fatalf("new repo = %+v", got)
	}
}

// A completed update for an old repository must not overwrite or cancel the new repo's refresh.
func TestUpdateCheckerRecordsOnlyForCurrentURL(t *testing.T) {
	t.Setenv(UpdateCheckEnvVar, "")
	started, finish := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-finish
		_, _ = io.WriteString(w, `{"tag_name":"v2.0.0"}`)
	}))
	defer srv.Close()
	oldURL, newURL := srv.URL+"/old", srv.URL+"/new"
	checker := NewUpdateCheckerWithConfig("1.0.0", oldURL, srv.Client(), time.Hour)
	checker.Configure(newURL, time.Hour)
	done := make(chan struct{})
	go func() { checker.Refresh(context.Background()); close(done) }()
	<-started
	accepted := checker.RecordUpdateForURL(oldURL, UpdateInfo{CurrentVersion: "1.0.0", LatestVersion: "9.0.0", UpdateAvailable: true})
	if accepted {
		t.Error("accepted a result for the old URL")
	}
	if got := checker.Cached(); got.LatestVersion != "" {
		t.Errorf("old result cached: %+v", got)
	}
	close(finish)
	<-done
	if got := checker.Cached(); got.LatestVersion != "2.0.0" || !got.UpdateAvailable {
		t.Fatalf("current refresh discarded: %+v", got)
	}
	if !checker.RecordUpdateForURL(newURL, UpdateInfo{CurrentVersion: "1.0.0", LatestVersion: "3.0.0", UpdateAvailable: true}) {
		t.Fatal("current URL rejected")
	}
	if got := checker.Cached(); got.LatestVersion != "3.0.0" {
		t.Fatalf("current result not recorded: %+v", got)
	}
}

// A snapshot must bind the cached result to its endpoint, freshness, and generation.
func TestUpdateCheckerSnapshotTracksConfiguration(t *testing.T) {
	checker := NewUpdateCheckerWithConfig("1.0.0", "https://example.test/old", nil, time.Hour)
	initial := checker.Snapshot()
	if initial.APIURL != "https://example.test/old" || initial.HasResult || initial.Fresh || initial.Info.CurrentVersion != "1.0.0" {
		t.Fatalf("initial snapshot = %+v", initial)
	}
	info := UpdateInfo{CurrentVersion: "1.0.0", LatestVersion: "2.0.0", UpdateAvailable: true}
	if !checker.RecordUpdateForURL(initial.APIURL, info) {
		t.Fatal("record rejected")
	}
	cached := checker.Snapshot()
	if cached.APIURL != initial.APIURL || !cached.HasResult || !cached.Fresh || cached.Info != info || cached.Generation <= initial.Generation {
		t.Fatalf("cached snapshot = %+v", cached)
	}
	checker.Configure("https://example.test/new", time.Hour)
	reconfigured := checker.Snapshot()
	if reconfigured.APIURL != "https://example.test/new" || reconfigured.HasResult || reconfigured.Fresh || reconfigured.Generation <= cached.Generation {
		t.Fatalf("reconfigured snapshot = %+v", reconfigured)
	}
	if checker.RecordUpdateForURL(initial.APIURL, info) || checker.Snapshot() != reconfigured {
		t.Fatal("old record mutated new snapshot")
	}
}

// Refresh notifications must identify the exact checker state and exclude errors.
func TestUpdateCheckerRefreshSnapshotCallback(t *testing.T) {
	t.Setenv(UpdateCheckEnvVar, "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/error" {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"tag_name":"v2.0.0"}`)
	}))
	defer server.Close()

	checker := NewUpdateCheckerWithConfig("1.0.0", server.URL+"/old", server.Client(), time.Hour)
	checker.Configure(server.URL+"/success", time.Hour)
	callback := make(chan UpdateCheckerSnapshot, 2)
	checker.SetOnRefreshSnapshot(func(snap UpdateCheckerSnapshot) { callback <- snap })
	result := checker.Refresh(context.Background())
	select {
	case snap := <-callback:
		current := checker.Snapshot()
		if snap.APIURL != server.URL+"/success" || snap.Generation != current.Generation || snap.Info != result || !snap.HasResult || !snap.Fresh {
			t.Fatalf("callback snapshot = %+v; current = %+v; result = %+v", snap, current, result)
		}
	case <-time.After(time.Second):
		t.Fatal("successful refresh did not invoke callback")
	}

	checker.Configure(server.URL+"/error", time.Hour)
	if result := checker.Refresh(context.Background()); result.Error == "" {
		t.Fatal("expected refresh error")
	}
	select {
	case snap := <-callback:
		t.Fatalf("error invoked callback: %+v", snap)
	case <-time.After(100 * time.Millisecond):
	}
}

// A stale updater must never replace a newer verified stage, even from another repository.
func TestSelfUpdateProtectsNewerVerifiedStage(t *testing.T) {
	for _, repo := range []string{"owner/repo", "other/repo"} {
		t.Run(repo, func(t *testing.T) {
			opts, _ := updateFixture(t)
			stage := []byte("newer staged executable")
			hash := sha256.Sum256(stage)
			meta, err := json.Marshal(StagedUpdateInfo{Version: "10.0.0", Repository: repo, SHA256: hex.EncodeToString(hash[:]), StagedAt: "2026-01-01T00:00:00Z"})
			if err != nil {
				t.Fatal(err)
			}
			for path, data := range map[string][]byte{opts.ExecutablePath + ".new": stage, opts.ExecutablePath + ".new.meta": meta, opts.ExecutablePath + ".bak": []byte("previous backup")} {
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err = ApplyUpdate(context.Background(), opts)
			if !errors.Is(err, ErrInvalidTarget) {
				t.Fatalf("newer stage should block update; error = %v", err)
			}
			for path, want := range map[string]string{opts.ExecutablePath: "old executable", opts.ExecutablePath + ".new": string(stage), opts.ExecutablePath + ".new.meta": string(meta), opts.ExecutablePath + ".bak": "previous backup"} {
				if got := readUpdateFile(t, path); got != want {
					t.Fatalf("%s changed: %q", filepath.Base(path), got)
				}
			}
		})
	}
}

// An externally replaced executable must never be overwritten, including with force.
func TestSelfUpdateRejectsExternalBinaryChange(t *testing.T) {
	for _, duringDownload := range []bool{false, true} {
		for _, force := range []bool{false, true} {
			t.Run(fmt.Sprintf("during-download=%t/force=%t", duringDownload, force), func(t *testing.T) {
				opts, fixture := updateFixture(t)
				hash := sha256.Sum256([]byte("old executable"))
				opts.ExpectedBinarySHA256 = hex.EncodeToString(hash[:])
				opts.AllowSourceReplace = force
				replace := func() {
					if err := os.WriteFile(opts.ExecutablePath, []byte("external executable"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if duringDownload {
					transport := opts.HTTPClient.Transport
					opts.HTTPClient.Transport = updateRoundTripFunc(func(req *http.Request) (*http.Response, error) {
						if strings.HasSuffix(req.URL.Path, "/agy-byom-windows-amd64.exe") {
							replace()
						}
						return transport.RoundTrip(req)
					})
				} else {
					replace()
				}
				_, err := ApplyUpdate(context.Background(), opts)
				if !errors.Is(err, ErrInvalidTarget) {
					t.Fatalf("external change should block update; error = %v", err)
				}
				if !strings.Contains(strings.ToLower(err.Error()), "restart") {
					t.Fatalf("missing restart guidance: %v", err)
				}
				if !duringDownload && fixture.calls.Load() != 0 {
					t.Fatal("network used before validating executable")
				}
				if got := readUpdateFile(t, opts.ExecutablePath); got != "external executable" {
					t.Fatalf("changed executable: %q", got)
				}
				for _, suffix := range []string{".bak", ".new", ".new.meta"} {
					if _, err := os.Stat(opts.ExecutablePath + suffix); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("unexpected %s: %v", suffix, err)
					}
				}
			})
		}
	}
}

// A background update cannot take over an equal-version stage from another repo.
func TestSelfUpdateEqualStageRepositoryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		auto, corrupt, block bool
	}{
		{"auto-different-repo", true, false, true},
		{"manual-different-repo", false, false, false},
		{"auto-corrupted-stage", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, fixture := updateFixture(t)
			opts.Auto = tc.auto
			stage := []byte("different staged executable")
			hash := sha256.Sum256(stage)
			meta, err := json.Marshal(StagedUpdateInfo{Version: "9.0.0", Repository: "other/repo", SHA256: hex.EncodeToString(hash[:]), StagedAt: "2026-01-01T00:00:00Z"})
			if err != nil {
				t.Fatal(err)
			}
			if tc.corrupt {
				stage = []byte("corrupted staged executable")
			}
			for path, data := range map[string][]byte{opts.ExecutablePath + ".new": stage, opts.ExecutablePath + ".new.meta": meta, opts.ExecutablePath + ".bak": []byte("previous backup")} {
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			result, err := ApplyUpdate(context.Background(), opts)
			if tc.block {
				if !errors.Is(err, ErrInvalidTarget) {
					t.Fatalf("cross-repo stage should block: %+v, %v", result, err)
				}
				for path, want := range map[string]string{opts.ExecutablePath: "old executable", opts.ExecutablePath + ".new": string(stage), opts.ExecutablePath + ".new.meta": string(meta), opts.ExecutablePath + ".bak": "previous backup"} {
					if got := readUpdateFile(t, path); got != want {
						t.Fatalf("%s changed: %q", filepath.Base(path), got)
					}
				}
			} else if err != nil || !result.Applied || readUpdateFile(t, opts.ExecutablePath) != fixture.binary {
				t.Fatalf("update should proceed: %+v, %v", result, err)
			}
		})
	}
}

// Tracking must be updated before another updater can acquire the same lock.
func TestSelfUpdateReportsTrackedResultBeforeUnlock(t *testing.T) {
	for _, locked := range []bool{false, true} {
		t.Run(fmt.Sprintf("staged=%t", locked), func(t *testing.T) {
			opts, fixture := updateFixture(t)
			if locked {
				var lockErr error = syscall.Errno(16)
				if runtime.GOOS == "windows" {
					lockErr = syscall.Errno(32)
				}
				opts.renameFile = func(from, to string) error {
					if to == opts.ExecutablePath && strings.HasPrefix(filepath.Base(from), ".agy-byom-update-") {
						return lockErr
					}
					return replaceUpdateFile(from, to)
				}
			}
			var tracked UpdateResult
			called := 0
			opts.OnApplied = func(result UpdateResult) {
				called++
				tracked = result
				if selfUpdateMu.TryLock() {
					selfUpdateMu.Unlock()
					t.Error("tracking callback ran after updater unlocked")
				}
			}
			result, err := ApplyUpdate(context.Background(), opts)
			if err != nil || called != 1 || result.Repository != "owner/repo" || tracked.Repository != result.Repository || tracked.Applied != result.Applied || tracked.Staged != result.Staged {
				t.Fatalf("result=%+v tracked=%+v calls=%d err=%v", result, tracked, called, err)
			}
			if locked {
				stage := InspectStagedUpdate(opts.ExecutablePath, "1.0.0", "owner/repo", "release", 0)
				if !stage.Valid || stage.Repository != "owner/repo" {
					t.Fatalf("stage = %+v", stage)
				}
			} else {
				hash := sha256.Sum256([]byte(fixture.binary))
				if result.BinarySHA256 != hex.EncodeToString(hash[:]) || tracked.BinarySHA256 != result.BinarySHA256 {
					t.Fatalf("missing resulting hash: %+v", result)
				}
			}
			encoded, err := json.Marshal(result)
			if err != nil || strings.Contains(string(encoded), "BinarySHA256") || strings.Contains(string(encoded), "binarySHA256") {
				t.Fatalf("result leaked internal hash: %s, %v", encoded, err)
			}
		})
	}
}

func TestSelfUpdateGuardsRedirectsAndStripsSensitiveHeaders(t *testing.T) {
	for _, mode := range []string{"allowed", "unsafe", "too-many"} {
		t.Run(mode, func(t *testing.T) {
			opts, fixture := updateFixture(t)
			var redirects, leaked atomic.Int32
			opts.HTTPClient = &http.Client{Transport: updateRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Request: req}
				if req.URL.Hostname() == "api.github.com" {
					count := redirects.Add(1)
					if mode == "too-many" || count == 1 {
						req.Header.Set("Authorization", "fake-secret")
						req.Header.Set("X-Api-Key", "fake-secret")
						req.Header.Set("Cookie", "fake-secret")
						location := "https://objects.githubusercontent.com/latest"
						if mode == "unsafe" {
							location = "https://evil.test/private"
						}
						if mode == "too-many" {
							location = fmt.Sprintf("https://api.github.com/next?n=%d", count)
						}
						response.StatusCode = http.StatusFound
						response.Header.Set("Location", location)
						response.Body = io.NopCloser(strings.NewReader(""))
						return response, nil
					}
				}
				if req.URL.Hostname() == "evil.test" {
					t.Error("unsafe redirect reached transport")
				}
				if req.URL.Hostname() == "objects.githubusercontent.com" {
					for name := range req.Header {
						lower := strings.ToLower(name)
						if lower == "cookie" || strings.Contains(lower, "auth") || strings.Contains(lower, "key") || strings.Contains(lower, "token") || strings.Contains(lower, "secret") {
							leaked.Add(1)
						}
					}
					response.Body = io.NopCloser(strings.NewReader(fixture.metadata))
					return response, nil
				}
				body := fixture.binary
				if strings.HasSuffix(req.URL.Path, "/SHA256SUMS.txt") {
					body = fixture.sums
				}
				response.Body = io.NopCloser(strings.NewReader(body))
				return response, nil
			})}
			_, err := ApplyUpdate(context.Background(), opts)
			if mode == "allowed" && (err != nil || leaked.Load() != 0) {
				t.Fatalf("allowed redirect failed or leaked credentials: %v, leak count %d", err, leaked.Load())
			}
			if mode != "allowed" && err == nil {
				t.Fatal("unsafe redirect accepted")
			}
			if mode != "allowed" && readUpdateFile(t, opts.ExecutablePath) != "old executable" {
				t.Fatal("redirect error changed executable")
			}
		})
	}
}

func TestSelfUpdateAllowsExplicitSourceOverrideAndSkipsCurrentRelease(t *testing.T) {
	t.Run("force source", func(t *testing.T) {
		opts, _ := updateFixture(t)
		opts.BuildOrigin = "source"
		opts.AllowSourceReplace = true
		got, err := ApplyUpdate(context.Background(), opts)
		if err != nil || !got.Applied {
			t.Fatalf("forced source update = %+v, %v", got, err)
		}
	})
	t.Run("up to date", func(t *testing.T) {
		opts, fixture := updateFixture(t)
		fixture.metadata = strings.Replace(fixture.metadata, `"tag_name":"v9.0.0"`, `"tag_name":"v1.0.0"`, 1)
		got, err := ApplyUpdate(context.Background(), opts)
		if err != nil || !got.UpToDate || got.Applied || fixture.calls.Load() != 1 {
			t.Fatalf("up-to-date = %+v, %v, requests=%d", got, err, fixture.calls.Load())
		}
		if readUpdateFile(t, opts.ExecutablePath) != "old executable" {
			t.Fatal("up-to-date update changed file")
		}
	})
}

func TestSelfUpdateReusesVerifiedStageWithoutDownloadingBinary(t *testing.T) {
	for _, locked := range []bool{false, true} {
		t.Run(fmt.Sprintf("locked=%t", locked), func(t *testing.T) {
			opts, fixture := updateFixture(t)
			if err := os.WriteFile(opts.ExecutablePath+".new", []byte(fixture.binary), 0o755); err != nil {
				t.Fatal(err)
			}
			if locked {
				var lockErr error = syscall.Errno(16)
				if runtime.GOOS == "windows" {
					lockErr = syscall.Errno(32)
				}
				opts.renameFile = func(from, to string) error {
					if to == opts.ExecutablePath && strings.HasPrefix(filepath.Base(from), ".agy-byom-update-") {
						return lockErr
					}
					return replaceUpdateFile(from, to)
				}
			}
			got, err := ApplyUpdate(context.Background(), opts)
			if err != nil || fixture.calls.Load() != 2 || got.Staged != locked || got.Applied == locked || !got.RestartRequired {
				t.Fatalf("result=%+v err=%v requests=%d", got, err, fixture.calls.Load())
			}
			if locked && readUpdateFile(t, opts.ExecutablePath+".new") != fixture.binary {
				t.Fatal("verified stage was lost")
			}
		})
	}
}

type cancelOnEOFBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnEOFBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		b.cancel()
	}
	return n, err
}

func TestSelfUpdateStopsWhenCancelledBeforeSwap(t *testing.T) {
	opts, _ := updateFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	transport := opts.HTTPClient.Transport
	opts.HTTPClient = &http.Client{Transport: updateRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(req)
		if err == nil && strings.HasSuffix(req.URL.Path, "/agy-byom-windows-amd64.exe") {
			resp.Body = &cancelOnEOFBody{ReadCloser: resp.Body, cancel: cancel}
		}
		return resp, err
	})}
	_, err := ApplyUpdate(ctx, opts)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled update error = %v", err)
	}
	if value := readUpdateFile(t, opts.ExecutablePath); value != "old executable" {
		t.Fatalf("cancelled update changed executable: %q", value)
	}
}

func TestSelfUpdateWritesVerifiedStageMetadata(t *testing.T) {
	opts, fixture := updateFixture(t)
	var lockErr error = syscall.Errno(16)
	if runtime.GOOS == "windows" {
		lockErr = syscall.Errno(32)
	}
	opts.renameFile = func(from, to string) error {
		if to == opts.ExecutablePath && strings.HasPrefix(filepath.Base(from), ".agy-byom-update-") {
			return lockErr
		}
		return replaceUpdateFile(from, to)
	}
	result, err := ApplyUpdate(context.Background(), opts)
	if err != nil || !result.Staged {
		t.Fatalf("stage = %+v, %v", result, err)
	}
	data, err := os.ReadFile(opts.ExecutablePath + ".new.meta")
	if err != nil {
		t.Fatalf("stage metadata missing: %v", err)
	}
	var meta map[string]string
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(fixture.binary))
	if meta["version"] != "9.0.0" || meta["repository"] != "owner/repo" || meta["sha256"] != hex.EncodeToString(digest[:]) || meta["stagedAt"] == "" {
		t.Fatalf("incorrect stage metadata: %+v", meta)
	}
}

func TestSelfUpdateRemovesOnlyKnownStaleStagesWhenUpToDate(t *testing.T) {
	for _, tc := range []struct {
		name, metadata string
		remove         bool
	}{
		{"stale", `{"version":"1.0.0","repository":"owner/repo","sha256":"e31a73d21ad966e4251ef59b858a503d1040465e855f26b0716710f152b1de1b","stagedAt":"2026-01-01T00:00:00Z"}`, true},
		{"invalid metadata", `not-json`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, fixture := updateFixture(t)
			fixture.metadata = strings.Replace(fixture.metadata, `"tag_name":"v9.0.0"`, `"tag_name":"v1.0.0"`, 1)
			if err := os.WriteFile(opts.ExecutablePath+".new", []byte("stale executable"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(opts.ExecutablePath+".new.meta", []byte(tc.metadata), 0o600); err != nil {
				t.Fatal(err)
			}
			if result, err := ApplyUpdate(context.Background(), opts); err != nil || !result.UpToDate {
				t.Fatalf("update=%+v err=%v", result, err)
			}
			_, err := os.Stat(opts.ExecutablePath + ".new")
			if tc.remove != errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stale stage removal = %v, err=%v", tc.remove, err)
			}
		})
	}
}

func TestSelfUpdateRemovesStageWhenReleaseAlreadyInstalled(t *testing.T) {
	opts, _ := updateFixture(t)
	if _, err := ApplyUpdate(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{".new", ".new.meta"} {
		if err := os.WriteFile(opts.ExecutablePath+suffix, []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ApplyUpdate(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{".new", ".new.meta"} {
		if _, err := os.Lstat(opts.ExecutablePath + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale %s remains: %v", suffix, err)
		}
	}
}

func TestInspectStagedUpdateRejectsUntrustedStages(t *testing.T) {
	for _, tc := range []struct {
		name, warning string
		mutate        func(*testing.T, UpdateOptions)
		repo, current string
	}{
		{name: "verified", repo: "owner/repo", current: "1.0.0"},
		{name: "missing metadata", warning: "missing_meta", repo: "owner/repo", current: "1.0.0", mutate: func(t *testing.T, o UpdateOptions) {
			if err := os.Remove(o.ExecutablePath + ".new.meta"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "invalid metadata", warning: "invalid_meta", repo: "owner/repo", current: "1.0.0", mutate: func(t *testing.T, o UpdateOptions) {
			if err := os.WriteFile(o.ExecutablePath+".new.meta", []byte("invalid"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "different repository", warning: "repo_mismatch", repo: "other/repo", current: "1.0.0"},
		{name: "stale release", warning: "stale_version", repo: "owner/repo", current: "9.0.0"},
		{name: "modified binary", warning: "hash_mismatch", repo: "owner/repo", current: "1.0.0", mutate: func(t *testing.T, o UpdateOptions) {
			if err := os.WriteFile(o.ExecutablePath+".new", []byte("tampered"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "already installed", warning: "already_installed", repo: "owner/repo", current: "1.0.0", mutate: func(t *testing.T, o UpdateOptions) {
			if err := os.WriteFile(o.ExecutablePath, []byte("new release bytes"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "unsafe metadata", warning: "unsafe_file", repo: "owner/repo", current: "1.0.0", mutate: func(t *testing.T, o UpdateOptions) {
			if err := os.Remove(o.ExecutablePath + ".new.meta"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(o.ExecutablePath+".new.meta", 0o700); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, _ := updateFixture(t)
			var lockErr error = syscall.Errno(16)
			if runtime.GOOS == "windows" {
				lockErr = syscall.Errno(32)
			}
			opts.renameFile = func(from, to string) error {
				if to == opts.ExecutablePath && strings.HasPrefix(filepath.Base(from), ".agy-byom-update-") {
					return lockErr
				}
				return replaceUpdateFile(from, to)
			}
			if result, err := ApplyUpdate(context.Background(), opts); err != nil || !result.Staged {
				t.Fatalf("stage=%+v err=%v", result, err)
			}
			if tc.mutate != nil {
				tc.mutate(t, opts)
			}
			status := InspectStagedUpdate(opts.ExecutablePath, tc.current, tc.repo, "release", 0)
			if !status.Present || status.Valid != (tc.warning == "") || status.Warning != tc.warning {
				t.Fatalf("stage status = %+v", status)
			}
		})
	}
}

func TestSelfUpdateRemovesNewStageWhenMetadataWriteFails(t *testing.T) {
	opts, _ := updateFixture(t)
	var lockErr error = syscall.Errno(16)
	if runtime.GOOS == "windows" {
		lockErr = syscall.Errno(32)
	}
	opts.renameFile = func(from, to string) error {
		if to == opts.ExecutablePath && strings.HasPrefix(filepath.Base(from), ".agy-byom-update-") {
			return lockErr
		}
		if to == opts.ExecutablePath+".new.meta" {
			return errors.New("metadata write failed")
		}
		return replaceUpdateFile(from, to)
	}
	if _, err := ApplyUpdate(context.Background(), opts); err == nil {
		t.Fatal("metadata failure was ignored")
	}
	if _, err := os.Lstat(opts.ExecutablePath + ".new"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unverified stage remains: %v", err)
	}
	if got := readUpdateFile(t, opts.ExecutablePath); got != "old executable" {
		t.Fatalf("executable changed: %q", got)
	}
}

func TestSelfUpdateStagesWhenPreviousBackupIsLocked(t *testing.T) {
	opts, _ := updateFixture(t)
	if err := os.WriteFile(opts.ExecutablePath+".bak", []byte("previous backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	var lockErr error = syscall.Errno(16)
	if runtime.GOOS == "windows" {
		lockErr = syscall.Errno(32)
	}
	opts.renameFile = func(from, to string) error {
		if from == opts.ExecutablePath+".bak" && strings.HasPrefix(filepath.Base(to), ".agy-byom-backup-") {
			return lockErr
		}
		return replaceUpdateFile(from, to)
	}
	got, err := ApplyUpdate(context.Background(), opts)
	if err != nil || !got.Staged || !got.RestartRequired {
		t.Fatalf("result=%+v err=%v", got, err)
	}
	if readUpdateFile(t, opts.ExecutablePath) != "old executable" || readUpdateFile(t, opts.ExecutablePath+".bak") != "previous backup" || readUpdateFile(t, opts.ExecutablePath+".new") != "new release bytes" {
		t.Fatal("locked backup changed original files or lost staged update")
	}
}

func TestUpdateLockIsKeyedByNormalizedExecutable(t *testing.T) {
	for _, name := range []string{"AGY_BYOM_CONFIG_DIR", "XDG_CACHE_HOME", "LOCALAPPDATA"} {
		t.Setenv(name, t.TempDir())
	}
	exe := filepath.Join(t.TempDir(), "agy-byom.exe")
	first := updateLockPath(UpdateOptions{ExecutablePath: exe})
	for _, name := range []string{"AGY_BYOM_CONFIG_DIR", "XDG_CACHE_HOME", "LOCALAPPDATA"} {
		t.Setenv(name, t.TempDir())
	}
	second := updateLockPath(UpdateOptions{ExecutablePath: filepath.Join(filepath.Dir(exe), ".", filepath.Base(exe))})
	wantDir := filepath.Dir(exe)
	if resolved, err := filepath.EvalSymlinks(wantDir); err == nil {
		wantDir = resolved
	}
	if first == "" || first != second || filepath.Dir(first) != wantDir || !strings.HasPrefix(filepath.Base(first), ".agy-byom-update-") || !strings.HasSuffix(first, ".lock") {
		t.Fatalf("lock paths differ or use wrong directory: %q / %q, want dir %q", first, second, wantDir)
	}
	if runtime.GOOS == "windows" {
		upper := updateLockPath(UpdateOptions{ExecutablePath: strings.ToUpper(exe)})
		if filepath.Base(first) != filepath.Base(upper) {
			t.Fatalf("Windows case changed lock key: %q / %q", first, upper)
		}
	}
}

func TestUpdateLockDirectoryAndFileSymlinks(t *testing.T) {
	dir := t.TempDir()
	linkDir := filepath.Join(t.TempDir(), "lock-dir")
	if err := os.Symlink(dir, linkDir); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	if err := ensureUpdateLockDir(filepath.Join(linkDir, "update.lock")); err != nil {
		t.Fatalf("symlinked lock directory rejected: %v", err)
	}
	opts, fixture := updateFixture(t)
	opts.LockPath = filepath.Join(dir, "lock-link")
	if err := os.Symlink(opts.ExecutablePath, opts.LockPath); err != nil {
		t.Skipf("file symlinks unavailable: %v", err)
	}
	if _, err := ApplyUpdate(context.Background(), opts); !errors.Is(err, ErrInvalidTarget) || fixture.calls.Load() != 0 {
		t.Fatalf("unsafe lock file accepted or contacted network: %v, calls=%d", err, fixture.calls.Load())
	}
}

func crossProcessUpdateOptions(path string, onRequest func(*http.Request) error) UpdateOptions {
	binary := "verified binary v2"
	hash := sha256.Sum256([]byte(binary))
	metadata := `{"tag_name":"v9.0.0","assets":[{"name":"agy-byom-windows-amd64.exe","browser_download_url":"https://github.com/owner/repo/releases/download/v9.0.0/agy-byom-windows-amd64.exe"},{"name":"SHA256SUMS.txt","browser_download_url":"https://github.com/owner/repo/releases/download/v9.0.0/SHA256SUMS.txt"}]}`
	client := &http.Client{Transport: updateRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if onRequest != nil {
			if err := onRequest(req); err != nil {
				return nil, err
			}
		}
		body := binary
		if req.URL.Hostname() == "api.github.com" {
			body = metadata
		} else if strings.HasSuffix(req.URL.Path, "/SHA256SUMS.txt") {
			body = hex.EncodeToString(hash[:]) + "  agy-byom-windows-amd64.exe\n"
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	return UpdateOptions{Repository: "owner/repo", CurrentVersion: "1.0.0", ExecutablePath: path, BuildOrigin: "release", GOOS: "windows", GOARCH: "amd64", HTTPClient: client}
}

func TestApplyUpdateCrossProcessLockWithDifferentConfigDirs(t *testing.T) {
	if os.Getenv("AGY_BYOM_TEST_UPDATE_LOCK_HELPER") == "1" {
		exe, ready, release := os.Getenv("BYOM_TEST_EXE"), os.Getenv("BYOM_TEST_READY"), os.Getenv("BYOM_TEST_RELEASE")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		opts := crossProcessUpdateOptions(exe, func(req *http.Request) error {
			if req.URL.Hostname() != "api.github.com" {
				return nil
			}
			if err := os.WriteFile(ready, []byte("locked"), 0o600); err != nil {
				return err
			}
			for {
				if _, err := os.Stat(release); err == nil {
					return nil
				} else if !errors.Is(err, os.ErrNotExist) {
					return err
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(10 * time.Millisecond):
				}
			}
		})
		if result, err := ApplyUpdate(ctx, opts); err != nil || !result.Applied {
			t.Fatalf("child update=%+v err=%v", result, err)
		}
		return
	}

	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(binDir, "agy-byom.exe")
	if err := os.WriteFile(exe, []byte("original executable"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgA, cacheA, localA := t.TempDir(), t.TempDir(), t.TempDir()
	cfgB, cacheB, localB := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("AGY_BYOM_CONFIG_DIR", cfgB)
	t.Setenv("XDG_CACHE_HOME", cacheB)
	t.Setenv("LOCALAPPDATA", localB)
	ready, release := filepath.Join(root, "ready"), filepath.Join(root, "release")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestApplyUpdateCrossProcessLockWithDifferentConfigDirs$")
	cmd.Env = append(os.Environ(), "AGY_BYOM_TEST_UPDATE_LOCK_HELPER=1", "BYOM_TEST_EXE="+exe, "BYOM_TEST_READY="+ready, "BYOM_TEST_RELEASE="+release, "AGY_BYOM_CONFIG_DIR="+cfgA, "XDG_CACHE_HOME="+cacheA, "LOCALAPPDATA="+localA)
	var output strings.Builder
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	childDone := make(chan error, 1)
	go func() { childDone <- cmd.Wait() }()
	childWaited := false
	t.Cleanup(func() {
		if !childWaited {
			cancel()
			<-childDone
		}
	})
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case err := <-childDone:
			childWaited = true
			t.Fatalf("child exited before locking: %v, output=%s", err, output.String())
		case <-ctx.Done():
			t.Fatal("child did not reach update fixture")
		case <-time.After(10 * time.Millisecond):
		}
	}
	var bEntered atomic.Bool
	type updateOutcome struct {
		result UpdateResult
		err    error
	}
	secondDone := make(chan updateOutcome, 1)
	go func() {
		opts := crossProcessUpdateOptions(exe, func(*http.Request) error { bEntered.Store(true); return nil })
		result, err := ApplyUpdate(ctx, opts)
		secondDone <- updateOutcome{result, err}
	}()
	var second updateOutcome
	finishedEarly := false
	select {
	case second = <-secondDone:
		finishedEarly = true
	case <-time.After(250 * time.Millisecond):
	}
	enteredEarly := bEntered.Load()
	if err := os.WriteFile(release, []byte("continue"), 0o600); err != nil {
		t.Fatal(err)
	}
	childErr := <-childDone
	childWaited = true
	if !finishedEarly {
		second = <-secondDone
	}
	if finishedEarly || enteredEarly {
		t.Fatalf("second process entered update while first held lock: finished=%t entered=%t", finishedEarly, enteredEarly)
	}
	if childErr != nil || second.err != nil || !second.result.Applied {
		t.Fatalf("child=%v output=%s second=%+v err=%v", childErr, output.String(), second.result, second.err)
	}
	if got := readUpdateFile(t, exe); got != "verified binary v2" {
		t.Fatalf("updated executable=%q", got)
	}
	if got := readUpdateFile(t, exe+".bak"); got != "original executable" {
		t.Fatalf("original backup lost: %q", got)
	}
	lock := updateLockPath(UpdateOptions{ExecutablePath: exe})
	wantDir := binDir
	if resolved, err := filepath.EvalSymlinks(binDir); err == nil {
		wantDir = resolved
	}
	if filepath.Dir(lock) != wantDir {
		t.Fatalf("lock %q is not beside executable %q", lock, exe)
	}
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("update lock missing: %v", err)
	}
}

func TestSelfUpdateRepeatedReleaseKeepsOriginalBackup(t *testing.T) {
	opts, _ := updateFixture(t)
	first, err := ApplyUpdate(context.Background(), opts)
	if err != nil || !first.Applied {
		t.Fatalf("first update=%+v err=%v", first, err)
	}
	second, err := ApplyUpdate(context.Background(), opts)
	if err != nil {
		t.Fatalf("second update=%+v err=%v", second, err)
	}
	if backup := readUpdateFile(t, opts.ExecutablePath+".bak"); backup != "old executable" {
		t.Fatalf("repeating same release destroyed original backup: %q", backup)
	}
}

func TestSelfUpdateKeepsExecutablePresentThroughoutSwap(t *testing.T) {
	opts, _ := updateFixture(t)
	missing := false
	opts.renameFile = func(from, to string) error {
		if _, err := os.Stat(opts.ExecutablePath); errors.Is(err, os.ErrNotExist) {
			missing = true
		}
		return replaceUpdateFile(from, to)
	}
	result, err := ApplyUpdate(context.Background(), opts)
	if err != nil || !result.Applied {
		t.Fatalf("update=%+v err=%v", result, err)
	}
	if missing {
		t.Fatal("executable path disappeared during replacement")
	}
}

func TestSelfUpdateCrashNeverRemovesExecutable(t *testing.T) {
	if path := os.Getenv("AGY_TEST_CRASH_PATH"); path != "" {
		opts, _ := updateFixture(t)
		_ = os.RemoveAll(filepath.Dir(opts.ExecutablePath))
		opts.ExecutablePath, opts.LockPath = path, path+".lock"
		opts.swapStageHook = func(step string) error {
			if step == os.Getenv("AGY_TEST_CRASH_STEP") {
				os.Exit(21)
			}
			return nil
		}
		_, err := ApplyUpdate(context.Background(), opts)
		t.Fatalf("failed to stop at swap hook: %v", err)
	}
	for _, step := range []string{"after-backup-copy", "before-replace"} {
		t.Run(step, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "agy-byom.exe")
			if err := os.WriteFile(path, []byte("old executable"), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestSelfUpdateCrashNeverRemovesExecutable$")
			cmd.Env = append(os.Environ(), "AGY_TEST_CRASH_PATH="+path, "AGY_TEST_CRASH_STEP="+step)
			output, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 21 {
				t.Fatalf("child did not stop at %s: %v; %s", step, err, output)
			}
			if got := readUpdateFile(t, path); got != "old executable" {
				t.Fatalf("executable after interrupted update: %q", got)
			}
		})
	}
}

func TestSelfUpdateRepeatedDistinctReleasesKeepLatestBackup(t *testing.T) {
	opts, fixture := updateFixture(t)
	if _, err := ApplyUpdate(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	fixture.binary = "newer release bytes"
	digest := sha256.Sum256([]byte(fixture.binary))
	fixture.sums = hex.EncodeToString(digest[:]) + "  agy-byom-windows-amd64.exe\n"
	fixture.metadata = strings.ReplaceAll(fixture.metadata, "v9.0.0", "v10.0.0")
	if got, err := ApplyUpdate(context.Background(), opts); err != nil || !got.Applied {
		t.Fatalf("second update=%+v err=%v", got, err)
	}
	if got := readUpdateFile(t, opts.ExecutablePath); got != "newer release bytes" {
		t.Fatalf("second executable=%q", got)
	}
	if got := readUpdateFile(t, opts.ExecutablePath+".bak"); got != "new release bytes" {
		t.Fatalf("second backup=%q", got)
	}
}

func TestSelfUpdateSwapsVerifiedBinaryAndPreservesBackup(t *testing.T) {
	opts, _ := updateFixture(t)
	if err := os.WriteFile(opts.ExecutablePath+".bak", []byte("previous backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(opts.ExecutablePath+".new", []byte("older stage"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ApplyUpdate(context.Background(), opts)
	if err != nil || !got.Applied || got.Staged || !got.RestartRequired || got.BackupPath != opts.ExecutablePath+".bak" {
		t.Fatalf("update=%+v, err=%v", got, err)
	}
	if value := readUpdateFile(t, opts.ExecutablePath); value != "new release bytes" {
		t.Fatalf("binary=%q", value)
	}
	if value := readUpdateFile(t, opts.ExecutablePath+".bak"); value != "old executable" {
		t.Fatalf("backup=%q", value)
	}
	if _, err := os.Lstat(opts.ExecutablePath + ".new"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old staging file remains: %v", err)
	}
}

func TestSelfUpdateRejectsUnsafeOrUnverifiedReleaseWithoutChangingBinary(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*UpdateOptions, *releaseFixture)
	}{
		{"wrong checksum", func(_ *UpdateOptions, f *releaseFixture) {
			f.sums = strings.Repeat("0", 64) + "  agy-byom-windows-amd64.exe\n"
		}},
		{"missing checksum", func(_ *UpdateOptions, f *releaseFixture) { f.sums = strings.Repeat("0", 64) + "  another-file\n" }},
		{"invalid checksum", func(_ *UpdateOptions, f *releaseFixture) {
			f.sums = strings.Repeat("z", 64) + "  agy-byom-windows-amd64.exe\n"
		}},
		{"conflicting checksums", func(_ *UpdateOptions, f *releaseFixture) {
			f.sums += strings.Repeat("0", 64) + "  agy-byom-windows-amd64.exe\n"
		}},
		{"missing asset", func(_ *UpdateOptions, f *releaseFixture) {
			f.metadata = strings.Replace(f.metadata, "agy-byom-windows-amd64.exe", "different.exe", -1)
		}},
		{"unsafe asset URL", func(_ *UpdateOptions, f *releaseFixture) {
			f.metadata = strings.ReplaceAll(f.metadata, "https://github.com/", "https://evil.test/")
		}},
		{"oversize metadata", func(_ *UpdateOptions, f *releaseFixture) { f.metadata += strings.Repeat(" ", 64<<10) }},
		{"oversize sums", func(_ *UpdateOptions, f *releaseFixture) { f.sums += strings.Repeat(" ", 1<<20) }},
		{"oversize binary", func(o *UpdateOptions, _ *releaseFixture) { o.maxBinaryBytes = 8 }},
		{"empty binary", func(_ *UpdateOptions, f *releaseFixture) {
			f.binary = ""
			h := sha256.Sum256(nil)
			f.sums = hex.EncodeToString(h[:]) + "  agy-byom-windows-amd64.exe\n"
		}},
		{"source build", func(o *UpdateOptions, _ *releaseFixture) { o.BuildOrigin = "source" }},
		{"draft release", func(_ *UpdateOptions, f *releaseFixture) {
			f.metadata = strings.Replace(f.metadata, `"draft":false`, `"draft":true`, 1)
		}},
		{"invalid version", func(_ *UpdateOptions, f *releaseFixture) {
			f.metadata = strings.Replace(f.metadata, `"tag_name":"v9.0.0"`, `"tag_name":"invalid"`, 1)
		}},
		{"malformed duplicate checksum", func(_ *UpdateOptions, f *releaseFixture) {
			f.sums += "invalid  agy-byom-windows-amd64.exe extra\n"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, fixture := updateFixture(t)
			tc.mutate(&opts, fixture)
			_, err := ApplyUpdate(context.Background(), opts)
			if err == nil {
				t.Fatal("unsafe update succeeded")
			}
			if value := readUpdateFile(t, opts.ExecutablePath); value != "old executable" {
				t.Fatalf("binary changed: %q", value)
			}
			for _, suffix := range []string{".bak", ".new"} {
				if _, err := os.Lstat(opts.ExecutablePath + suffix); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected %s: %v", suffix, err)
				}
			}
		})
	}
}

func TestSelfUpdateRejectsUnsafeTargetsBeforeNetwork(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, *UpdateOptions)
	}{
		{"test binary", func(t *testing.T, o *UpdateOptions) {
			newPath := filepath.Join(filepath.Dir(o.ExecutablePath), "dummy.test.exe")
			if err := os.Rename(o.ExecutablePath, newPath); err != nil {
				t.Fatal(err)
			}
			o.ExecutablePath = newPath
		}},
		{"backup directory", func(t *testing.T, o *UpdateOptions) {
			if err := os.Mkdir(o.ExecutablePath+".bak", 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{"staging directory", func(t *testing.T, o *UpdateOptions) {
			if err := os.Mkdir(o.ExecutablePath+".new", 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{"executable parent symlink", func(t *testing.T, o *UpdateOptions) {
			linkDir := filepath.Join(t.TempDir(), "binary-dir")
			if err := os.Symlink(filepath.Dir(o.ExecutablePath), linkDir); err != nil {
				t.Skipf("directory symlinks unavailable: %v", err)
			}
			o.ExecutablePath = filepath.Join(linkDir, filepath.Base(o.ExecutablePath))
		}},
		{"executable symlink", func(t *testing.T, o *UpdateOptions) {
			link := o.ExecutablePath + "-link"
			if err := os.Symlink(o.ExecutablePath, link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			o.ExecutablePath = link
		}},
		{"backup symlink", func(t *testing.T, o *UpdateOptions) {
			if err := os.Symlink(o.ExecutablePath, o.ExecutablePath+".bak"); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}},
		{"staging symlink", func(t *testing.T, o *UpdateOptions) {
			if err := os.Symlink(o.ExecutablePath, o.ExecutablePath+".new"); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, fixture := updateFixture(t)
			tc.mutate(t, &opts)
			if _, err := ApplyUpdate(context.Background(), opts); !errors.Is(err, ErrInvalidTarget) {
				t.Fatalf("expected invalid target, got %v", err)
			}
			if fixture.calls.Load() != 0 {
				t.Fatalf("unsafe target reached network %d times", fixture.calls.Load())
			}
			if value := readUpdateFile(t, opts.ExecutablePath); value != "old executable" {
				t.Fatalf("binary changed: %q", value)
			}
		})
	}
}

func TestSelfUpdateLockStagesAndRollbackPreservesOldBackup(t *testing.T) {
	for _, failure := range []string{"backup", "replacement"} {
		t.Run(failure, func(t *testing.T) {
			opts, _ := updateFixture(t)
			if err := os.WriteFile(opts.ExecutablePath+".bak", []byte("older backup"), 0o600); err != nil {
				t.Fatal(err)
			}
			var lockErr error = syscall.Errno(16)
			if runtime.GOOS == "windows" {
				lockErr = syscall.Errno(32)
			}
			opts.renameFile = func(from, to string) error {
				if (failure == "backup" && to == opts.ExecutablePath+".bak" && strings.HasPrefix(filepath.Base(from), ".agy-byom-bak-")) || (failure == "replacement" && to == opts.ExecutablePath && strings.HasPrefix(filepath.Base(from), ".agy-byom-update-")) {
					return lockErr
				}
				return replaceUpdateFile(from, to)
			}
			got, err := ApplyUpdate(context.Background(), opts)
			if err != nil || got.Applied || !got.Staged || !got.RestartRequired || got.StagedPath != opts.ExecutablePath+".new" {
				t.Fatalf("result=%+v err=%v", got, err)
			}
			if readUpdateFile(t, opts.ExecutablePath) != "old executable" || readUpdateFile(t, opts.ExecutablePath+".bak") != "older backup" || readUpdateFile(t, opts.ExecutablePath+".new") != "new release bytes" {
				t.Fatal("staging did not preserve original and old backup")
			}
		})
	}
}

func TestSelfUpdateNonLockFailureRollsBack(t *testing.T) {
	opts, _ := updateFixture(t)
	if err := os.WriteFile(opts.ExecutablePath+".bak", []byte("older backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts.renameFile = func(from, to string) error {
		if to == opts.ExecutablePath && strings.HasPrefix(filepath.Base(from), ".agy-byom-update-") {
			return errors.New("simulated I/O failure")
		}
		return replaceUpdateFile(from, to)
	}
	if _, err := ApplyUpdate(context.Background(), opts); err == nil {
		t.Fatal("I/O failure ignored")
	}
	if readUpdateFile(t, opts.ExecutablePath) != "old executable" || readUpdateFile(t, opts.ExecutablePath+".bak") != "older backup" {
		t.Fatal("rollback did not restore original and backup")
	}
	if _, err := os.Lstat(opts.ExecutablePath + ".new"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("non-lock failure staged file: %v", err)
	}
}

func TestReleaseAssetNamesMatchPublishedPlatforms(t *testing.T) {
	for _, tc := range []struct{ os, arch, want string }{
		{"linux", "amd64", "agy-byom-linux-amd64"},
		{"linux", "arm64", "agy-byom-linux-arm64"},
		{"darwin", "amd64", "agy-byom-darwin-amd64"},
		{"darwin", "arm64", "agy-byom-darwin-arm64"},
		{"windows", "amd64", "agy-byom-windows-amd64.exe"},
		{"windows", "arm64", ""},
		{"freebsd", "amd64", ""},
	} {
		got, err := ReleaseAssetName(tc.os, tc.arch)
		if tc.want == "" {
			if !errors.Is(err, ErrInvalidTarget) {
				t.Errorf("%s/%s must reject unsupported target: %v", tc.os, tc.arch, err)
			}
		} else if err != nil || got != tc.want {
			t.Errorf("%s/%s = %q, %v; want %q", tc.os, tc.arch, got, err, tc.want)
		}
	}
}

func TestUpdateRepositoryValidationAndDefault(t *testing.T) {
	for _, repo := range []string{"", "minhdevtry/agy-byom", "Example-Org/a_b.c"} {
		if err := ValidateUpdateRepository(repo); err != nil {
			t.Errorf("valid repo %q: %v", repo, err)
		}
	}
	for _, repo := range []string{"owner", "../repo", "owner/../repo", "owner/repo?x=y", "owner/repo#fragment", "owner/repo with spaces", "-owner/repo", "owner-/repo"} {
		if err := ValidateUpdateRepository(repo); err == nil {
			t.Errorf("invalid repo accepted: %q", repo)
		}
	}
	got, err := ReleaseAPIURLForRepo("")
	if err != nil || got != "https://api.github.com/repos/minhdevtry/agy-byom/releases/latest" {
		t.Fatalf("default API URL = %q, %v", got, err)
	}
	got, err = ReleaseAPIURLForRepo("Example-Org/a_b.c")
	if err != nil || got != "https://api.github.com/repos/Example-Org/a_b.c/releases/latest" {
		t.Fatalf("custom API URL = %q, %v", got, err)
	}
}

func TestTrustedGitHubUpdateURL(t *testing.T) {
	for _, raw := range []string{
		"https://api.github.com/repos/o/r/releases/latest", "https://github.com/o/r/releases/download/v1/a",
		"https://objects.githubusercontent.com:443/file?token=public", "https://release-assets.githubusercontent.com/file",
		"https://raw.githubusercontent.com/o/r/main/file",
	} {
		u, err := url.Parse(raw)
		if err != nil || !TrustedGitHubUpdateURL(u) {
			t.Errorf("trusted URL rejected %q: %v", raw, err)
		}
	}
	for _, raw := range []string{
		"http://api.github.com/repos/o/r", "https://api.github.com.evil.test/file", "https://evil.test/file",
		"https://api.github.com:444/file", "https://user:password@api.github.com/file", "https://api.github.com/file#fragment",
		"https://127.0.0.1/file", "https://api.github.com./file",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		if TrustedGitHubUpdateURL(u) {
			t.Errorf("unsafe URL accepted: %q", raw)
		}
	}
	if TrustedGitHubUpdateURL(nil) {
		t.Fatal("nil URL accepted")
	}
}

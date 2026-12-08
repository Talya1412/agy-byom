package server

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"agy-byom/internal/auth"
	"agy-byom/internal/config"
	"agy-byom/internal/router"
	"agy-byom/internal/telemetry"
	"agy-byom/internal/version"
)

type Server struct {
	store      *config.Store
	guard      *router.Guard
	telemetry  *telemetry.Store
	cloudCode  *cloudCodeClient
	siwc       *auth.SIWCManager
	kiroSignIn *auth.KiroSignIn
	kiroUsage  struct {
		sync.Mutex
		at   time.Time
		acct auth.KiroAccount
		ok   bool
	}
	geminiUpstreamURL string // defaults to https://generativelanguage.googleapis.com; overridable in tests
	httpClient        *http.Client
	startedAt         time.Time
	mux               *http.ServeMux
	updateChecker     *version.UpdateChecker
	updateMu          sync.Mutex
	// Lock order: store write lock -> swap lock -> updateMu -> checker lock;
	// the updater's file locks precede the swap lock.
	autoStageSwapMu          sync.Mutex
	cachedSelfUpdateExe      string
	selfUpdateHash           string
	selfUpdateTrackedVersion string
	lastStagedRepo           string
	autoStageCancel          context.CancelFunc
	activeAutoStageSeq       uint64
	nextAutoStageSeq         uint64
	updatePolicySeq          uint64
	lastUpdateCfg            config.UpdateConfig
	updateLoopCtx            context.Context
	lastUpdateResult         *version.UpdateResult
	lastUpdateError          string
	autoStageInFlight        bool
	lastCompletedVersion     string
	lastFailedVersion        string
	lastFailedAt             time.Time
	failedRetryCooldown      time.Duration
	nowFunc                  func() time.Time
	selfUpdateExe            func() (string, error)
	selfUpdateClient         *http.Client
	selfUpdateOrigin         string
	autoStageAllowed         func() bool
}

func New(store *config.Store, tel *telemetry.Store) *Server {
	cfg := store.Get()
	headerTimeout := time.Duration(cfg.Server.UpstreamTimeout) * time.Second
	if headerTimeout <= 0 {
		headerTimeout = 120 * time.Second
	}
	updateURL, _ := version.ReleaseAPIURLForRepo(cfg.Update.Repository)
	s := &Server{
		store:                    store,
		guard:                    router.NewGuard(cfg.Guardrails),
		telemetry:                tel,
		cloudCode:                newCloudCodeClient(),
		geminiUpstreamURL:        "https://generativelanguage.googleapis.com",
		startedAt:                time.Now().UTC(),
		mux:                      http.NewServeMux(),
		updateChecker:            version.NewUpdateCheckerWithConfig(version.Version, updateURL, version.NewUpdateHTTPClient(nil), time.Duration(cfg.Update.CheckIntervalHours)*time.Hour),
		lastUpdateCfg:            cfg.Update,
		failedRetryCooldown:      30 * time.Minute,
		nowFunc:                  time.Now,
		selfUpdateExe:            os.Executable,
		selfUpdateOrigin:         version.BuildOrigin,
		selfUpdateTrackedVersion: version.Version,
		autoStageAllowed:         updateCheckAutoStartEnabled,
	}
	s.httpClient = &http.Client{
		// Timeout=0 so long streaming responses are never killed mid-stream;
		// ResponseHeaderTimeout guards stalled upstreams before first byte.
		Timeout: 0,
		Transport: &http.Transport{
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: headerTimeout,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("stopped after 3 redirects")
			}
			if req.URL == nil {
				return errors.New("redirect missing target URL")
			}
			allowLAN := s.store.Get().Server.AllowInsecureLAN
			if err := config.ValidateUpstreamURL(req.URL.String(), allowLAN); err != nil {
				return fmt.Errorf("blocked unsafe redirect target %q: %w", req.URL.Host, err)
			}
			if len(via) > 0 && via[0].URL != nil {
				// Prevent remote upstreams from pivoting via redirect into loopback/private hosts
				if !isLoopbackHostname(via[0].URL.Hostname()) && (isLoopbackHostname(req.URL.Hostname()) || isPrivateOrLocalHostname(req.URL.Hostname())) {
					return fmt.Errorf("blocked cross-boundary redirect to local address %q", req.URL.Hostname())
				}
				if !strings.EqualFold(via[0].URL.Host, req.URL.Host) {
					req.Header.Del("Authorization")
					req.Header.Del("x-api-key")
					req.Header.Del("Cookie")
					for k := range req.Header {
						lk := strings.ToLower(k)
						if strings.Contains(lk, "key") || strings.Contains(lk, "token") || strings.Contains(lk, "auth") || strings.Contains(lk, "secret") {
							req.Header.Del(k)
						}
					}
				}
			}
			return nil
		},
	}

	if !runningUnderTests() {
		_, _, _, _ = s.resolveSelfUpdateTarget()
	}
	s.updateChecker.SetOnRefreshSnapshot(s.afterUpdateCheckSnapshot)
	store.OnChange(func(next config.Config) {
		s.guard.UpdateConfig(next.Guardrails)
		s.configureUpdate(next.Update)
	})

	accountsPath := auth.DefaultChatGPTAccountsPath(filepath.Dir(store.Path()))
	s.siwc = auth.NewSIWCManager(accountsPath, s.httpClient)
	auth.SetKiroAccountPath(filepath.Join(filepath.Dir(store.Path()), "kiro", "kiro-auth-token.json"))
	s.kiroSignIn = auth.NewKiroSignIn()

	s.registerRoutes()
	if updateCheckAutoStartEnabled() && cfg.Update.Mode != "off" {
		// Warm the update cache in the background so neither startup nor the
		// overview endpoint ever blocks on GitHub.
		s.StartUpdateChecker(context.Background())
	}
	return s
}

// updateCheckAutoStartEnabled reports whether the gateway may start the
// background update checker on its own. Unit tests never auto-start it:
// they must not perform real network calls to GitHub.
func runningUnderTests() bool {
	return flag.Lookup("test.v") != nil || (len(os.Args) > 0 && (strings.HasSuffix(os.Args[0], ".test") || strings.HasSuffix(os.Args[0], ".test.exe")))
}

func updateCheckAutoStartEnabled() bool {
	return !version.UpdateCheckDisabled() && !runningUnderTests()
}

// StartUpdateChecker starts the non-blocking background update refresher.
// It is a no-op when update checks are disabled via AGY_BYOM_NO_UPDATE_CHECK
// and safe to call more than once (only the first call starts a goroutine).
func (s *Server) StartUpdateChecker(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.updateMu.Lock()
	s.updateLoopCtx = ctx
	checker, mode := s.updateChecker, s.lastUpdateCfg.Mode
	s.updateMu.Unlock()
	if checker == nil || mode == "off" || version.UpdateCheckDisabled() {
		return
	}
	checker.SetOnRefreshSnapshot(s.afterUpdateCheckSnapshot)
	checker.StartBackground(ctx)
}

func (s *Server) resolveSelfUpdateTarget() (path, hash, trackedVer string, err error) {
	s.updateMu.Lock()
	defer s.updateMu.Unlock()
	if s.cachedSelfUpdateExe == "" {
		if s.selfUpdateExe == nil {
			return "", "", "", errors.New("executable path unavailable")
		}
		path, err = s.selfUpdateExe()
		if err != nil {
			return "", "", "", err
		}
		path = strings.TrimSuffix(path, " (deleted)")
		if path == "" {
			return "", "", "", errors.New("executable path unavailable")
		}
		s.cachedSelfUpdateExe = path
	}
	if s.selfUpdateHash == "" {
		hash, err = version.FileSHA256(s.cachedSelfUpdateExe)
		if err != nil {
			return "", "", "", fmt.Errorf("cannot verify current executable: %w", err)
		}
		if hash == "" {
			return "", "", "", errors.New("cannot verify current executable: empty hash")
		}
		s.selfUpdateHash = hash
	}
	return s.cachedSelfUpdateExe, s.selfUpdateHash, s.selfUpdateTrackedVersion, nil
}

func (s *Server) recordAppliedUpdate(result version.UpdateResult) {
	s.updateMu.Lock()
	defer s.updateMu.Unlock()
	if result.Applied {
		if result.BinarySHA256 != "" {
			s.selfUpdateHash = result.BinarySHA256
		}
		if result.LatestVersion != "" {
			s.selfUpdateTrackedVersion = result.LatestVersion
		}
		s.lastStagedRepo = ""
	} else if result.Staged {
		s.lastStagedRepo = result.Repository
	}
}

func (s *Server) configureUpdate(next config.UpdateConfig) {
	s.updateMu.Lock()
	previous := s.lastUpdateCfg
	disabled := version.UpdateCheckDisabled()
	if previous == next && !disabled {
		s.updateMu.Unlock()
		return
	}
	s.lastUpdateCfg = next
	invalidate := next.Mode != "auto-stage" || previous.Repository != next.Repository || disabled
	var cancel context.CancelFunc
	if invalidate {
		s.updatePolicySeq++
		cancel, s.autoStageCancel = s.autoStageCancel, nil
		s.activeAutoStageSeq = 0
		s.autoStageInFlight = false
	}
	if previous.Repository != next.Repository {
		s.lastCompletedVersion = ""
		s.lastFailedVersion = ""
		s.lastFailedAt = time.Time{}
	}
	checker, ctx := s.updateChecker, s.updateLoopCtx
	apiURL, apiErr := version.ReleaseAPIURLForRepo(next.Repository)
	var snap version.UpdateCheckerSnapshot
	if checker != nil && apiErr == nil {
		checker.Configure(apiURL, time.Duration(next.CheckIntervalHours)*time.Hour)
		snap = checker.Snapshot()
	}
	launchImmediate := next.Mode == "auto-stage" && !disabled && apiErr == nil && checker != nil && !s.autoStageInFlight && s.selfUpdateOrigin == "release" && s.autoStageAllowed != nil && s.autoStageAllowed() && snap.HasResult && snap.Fresh && snap.Info.Error == "" && snap.Info.UpdateAvailable && snap.APIURL == apiURL && snap.Info.LatestVersion != s.lastCompletedVersion
	s.updateMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if invalidate {
		s.autoStageSwapMu.Lock()
		s.autoStageSwapMu.Unlock()
	}
	if checker == nil {
		return
	}
	if apiErr != nil || next.Mode == "off" || disabled {
		checker.StopBackground()
		return
	}
	if ctx != nil {
		s.StartUpdateChecker(ctx)
	} else if updateCheckAutoStartEnabled() {
		s.StartUpdateChecker(context.Background())
	}
	if launchImmediate {
		go s.afterUpdateCheckSnapshot(snap)
	}
}

// afterUpdateCheck permits synthetic checks in tests without a checker snapshot.
func (s *Server) afterUpdateCheck(info version.UpdateInfo) {
	s.runAutoStage(info, nil)
}

func (s *Server) afterUpdateCheckSnapshot(snap version.UpdateCheckerSnapshot) {
	if snap.Info.Error == "" {
		s.runAutoStage(snap.Info, &snap)
	}
}

func (s *Server) runAutoStage(info version.UpdateInfo, snap *version.UpdateCheckerSnapshot) {
	s.updateMu.Lock()
	cfg := s.lastUpdateCfg
	if snap != nil {
		expectedURL, err := version.ReleaseAPIURLForRepo(cfg.Repository)
		if err != nil || s.updateChecker == nil || snap.APIURL != expectedURL {
			s.updateMu.Unlock()
			return
		}
		cur := s.updateChecker.Snapshot()
		if cur.APIURL != expectedURL || cur.Generation != snap.Generation || !cur.HasResult {
			s.updateMu.Unlock()
			return
		}
	}
	nowFn := s.nowFunc
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	cooldown := s.failedRetryCooldown
	if cooldown <= 0 {
		cooldown = 30 * time.Minute
	}
	inFailureCooldown := info.LatestVersion != "" && info.LatestVersion == s.lastFailedVersion && !s.lastFailedAt.IsZero() && !now.Before(s.lastFailedAt) && now.Before(s.lastFailedAt.Add(cooldown))
	if cfg.Mode != "auto-stage" || version.UpdateCheckDisabled() || s.selfUpdateOrigin != "release" || s.autoStageAllowed == nil || !s.autoStageAllowed() || !info.UpdateAvailable || info.LatestVersion == "" || s.autoStageInFlight || info.LatestVersion == s.lastCompletedVersion || inFailureCooldown {
		s.updateMu.Unlock()
		return
	}
	s.autoStageInFlight = true
	s.nextAutoStageSeq++
	seq, policySeq := s.nextAutoStageSeq, s.updatePolicySeq
	s.activeAutoStageSeq = seq
	parent := s.updateLoopCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, 120*time.Second)
	s.autoStageCancel = cancel
	client, origin := s.selfUpdateClient, s.selfUpdateOrigin
	s.updateMu.Unlock()
	path, expectedHash, trackedVer, err := s.resolveSelfUpdateTarget()
	if err == nil && expectedHash == "" {
		err = errors.New("cannot verify current executable: empty hash")
	}
	var result version.UpdateResult
	if err == nil {
		beforeSwap := func(ctx context.Context) (func(), error) {
			s.autoStageSwapMu.Lock()
			s.updateMu.Lock()
			valid := ctx.Err() == nil && s.activeAutoStageSeq == seq && s.nextAutoStageSeq == seq && s.updatePolicySeq == policySeq && s.lastUpdateCfg.Mode == "auto-stage" && s.lastUpdateCfg.Repository == cfg.Repository && !version.UpdateCheckDisabled() && s.autoStageAllowed != nil && s.autoStageAllowed()
			s.updateMu.Unlock()
			if !valid {
				s.autoStageSwapMu.Unlock()
				return nil, context.Canceled
			}
			return s.autoStageSwapMu.Unlock, nil
		}
		result, err = version.ApplyUpdate(ctx, version.UpdateOptions{Repository: cfg.Repository, ExecutablePath: path, BuildOrigin: origin, HTTPClient: client, BeforeSwap: beforeSwap, Auto: true, CurrentVersion: trackedVer, ExpectedBinarySHA256: expectedHash, OnApplied: s.recordAppliedUpdate})
	}
	cancel()
	finishedAt := nowFn()
	s.updateMu.Lock()
	stillCurrent := s.nextAutoStageSeq == seq
	if s.activeAutoStageSeq != seq {
		if stillCurrent && s.activeAutoStageSeq == 0 && s.lastUpdateCfg.Repository == cfg.Repository && err == nil && (result.Applied || result.Staged) {
			s.lastUpdateResult = &result
			s.lastUpdateError = ""
			s.lastCompletedVersion = result.LatestVersion
			if s.lastCompletedVersion == "" {
				s.lastCompletedVersion = info.LatestVersion
			}
			if s.lastFailedVersion == info.LatestVersion || s.lastFailedVersion == s.lastCompletedVersion {
				s.lastFailedVersion = ""
				s.lastFailedAt = time.Time{}
			}
		}
		s.updateMu.Unlock()
		return
	}
	s.activeAutoStageSeq = 0
	s.autoStageCancel = nil
	s.autoStageInFlight = false
	if !stillCurrent {
		s.updateMu.Unlock()
		return
	}
	s.lastUpdateResult = &result
	s.lastUpdateError = ""
	if err != nil {
		s.lastUpdateError = err.Error()
	}
	if s.lastUpdateCfg.Repository == cfg.Repository {
		if err != nil {
			s.lastFailedVersion = info.LatestVersion
			s.lastFailedAt = finishedAt
		} else if result.Applied || result.Staged || result.UpToDate {
			completed := result.LatestVersion
			if completed == "" {
				completed = info.LatestVersion
			}
			s.lastCompletedVersion = completed
			if s.lastFailedVersion == info.LatestVersion || s.lastFailedVersion == completed {
				s.lastFailedVersion = ""
				s.lastFailedAt = time.Time{}
			}
		}
	}
	s.updateMu.Unlock()
}

// UpdateChecker exposes the update checker so callers (CLI, tests) can read
// the cached result without triggering network traffic.
func (s *Server) UpdateChecker() *version.UpdateChecker {
	return s.updateChecker
}

// CheckForUpdate performs an on-demand update check and returns the result.
// The lookup is bounded by the checker timeout and never blocks longer than
// the configured HTTP timeout.
func (s *Server) CheckForUpdate(ctx context.Context) version.UpdateInfo {
	if s.updateChecker == nil {
		return version.UpdateInfo{CurrentVersion: version.Version}
	}
	return s.updateChecker.Refresh(ctx)
}

func (s *Server) SIWC() *auth.SIWCManager {
	return s.siwc
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) ListenAddr() string {
	cfg := s.store.Get()
	host := cfg.Server.Host
	if host == "" {
		host = config.DefaultListenHost
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	port := cfg.Server.Port
	if port == 0 {
		port = config.DefaultListenPort
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func (s *Server) registerRoutes() {
	// Health check
	s.mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"uptimeSec": int64(time.Since(s.startedAt).Seconds()),
		})
	})

	// Admin REST API (Host + Origin + Sec-Fetch-Site + method-protected)
	s.mux.HandleFunc("/api/v1/overview", s.protectAdminAPI(requireMethod(http.MethodGet, s.handleOverview)))
	s.mux.HandleFunc("/api/v1/presets", s.protectAdminAPI(requireMethod(http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "presets": config.ProviderPresets()})
	})))
	s.mux.HandleFunc("/api/v1/update/check", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleUpdateCheck)))
	s.mux.HandleFunc("/api/v1/update/status", s.protectAdminAPI(requireMethod(http.MethodGet, s.handleUpdateStatus)))
	s.mux.HandleFunc("/api/v1/update/apply", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleUpdateApply)))
	s.mux.HandleFunc("/api/v1/config", s.protectAdminAPI(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			s.handleGetConfig(w, r)
		case http.MethodPut, http.MethodPost:
			s.handleUpdateConfig(w, r)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	}))
	s.mux.HandleFunc("/api/v1/config/export", s.protectAdminAPI(requireMethod(http.MethodGet, s.handleExportConfig)))
	s.mux.HandleFunc("/api/v1/config/import", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleImportConfig)))
	s.mux.HandleFunc("/api/v1/reload", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleReloadConfig)))
	s.mux.HandleFunc("/api/v1/providers/test", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleTestProvider)))
	s.mux.HandleFunc("/api/v1/providers/test-tools", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleTestTools)))
	s.mux.HandleFunc("/api/v1/providers/models", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleDiscoverModels)))
	s.mux.HandleFunc("/api/v1/providers/detect-local", s.protectAdminAPI(requireMethod(http.MethodGet, s.handleDetectLocal)))
	s.mux.HandleFunc("/api/v1/chatgpt/accounts", s.protectAdminAPI(requireMethod(http.MethodGet, s.handleChatGPTAccounts)))
	s.mux.HandleFunc("/api/v1/chatgpt/signin", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleChatGPTSignIn)))
	s.mux.HandleFunc("/api/v1/chatgpt/import-codex", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleChatGPTImportCodex)))
	s.mux.HandleFunc("/api/v1/chatgpt/signin/status", s.protectAdminAPI(requireMethod(http.MethodGet, s.handleChatGPTSignInStatus)))
	s.mux.HandleFunc("/api/v1/chatgpt/cancel", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleChatGPTCancel)))
	s.mux.HandleFunc("/api/v1/chatgpt/activate", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleChatGPTActivate)))
	s.mux.HandleFunc("/api/v1/chatgpt/remove", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleChatGPTRemove)))
	s.mux.HandleFunc("/api/v1/chatgpt/models", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleChatGPTModels)))
	s.mux.HandleFunc("/api/v1/chatgpt/pool", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleChatGPTPool)))
	s.mux.HandleFunc("/api/v1/chatgpt/toggle", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleChatGPTToggle)))
	s.mux.HandleFunc("/api/v1/chatgpt/reorder", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleChatGPTReorder)))
	s.mux.HandleFunc("/api/v1/chatgpt/reset-cooldown", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleChatGPTResetCooldown)))
	s.mux.HandleFunc("/api/v1/chatgpt/usage", s.protectAdminAPI(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodPost:
			s.handleChatGPTUsage(w, r)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	}))
	s.mux.HandleFunc("/api/v1/kiro/signin", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleKiroSignInStart)))
	s.mux.HandleFunc("/api/v1/kiro/signin/status", s.protectAdminAPI(requireMethod(http.MethodGet, s.handleKiroSignInStatus)))
	s.mux.HandleFunc("/api/v1/kiro/signin/cancel", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleKiroSignInCancel)))
	s.mux.HandleFunc("/api/v1/kiro/usage", s.protectAdminAPI(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodPost:
			s.handleKiroUsage(w, r)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	}))
	s.mux.HandleFunc("/api/v1/kiro/signout", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleKiroSignOut)))
	s.mux.HandleFunc("/api/v1/antigravity/sync", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleAntigravitySync)))
	s.mux.HandleFunc("/api/v1/events", s.protectAdminAPI(requireMethod(http.MethodGet, s.handleLiveEvents)))
	s.mux.HandleFunc("/api/v1/metrics/reset", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleResetMetrics)))
	s.mux.HandleFunc("/api/v1/breaker/reset", s.protectAdminAPI(requireMethod(http.MethodPost, s.handleResetBreaker)))

	// Gemini wire proxy endpoints
	s.mux.HandleFunc("/studio", s.protectAdminAPI(s.handleStudioUI))
	s.mux.HandleFunc("/studio/", s.protectAdminAPI(s.handleStudioUI))
	s.mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	s.mux.HandleFunc("/v1beta/", protectGeminiProxy(s.handleGeminiProxy))
	s.mux.HandleFunc("/v1/", protectGeminiProxy(s.handleGeminiProxy))
	s.mux.HandleFunc("/models", protectGeminiProxy(s.handleGeminiProxy))
	s.mux.HandleFunc("/models/", protectGeminiProxy(s.handleGeminiProxy))

	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if isGRPCRequest(r) {
			if ok, reason := browserRequestAllowed(r); !ok {
				writeGeminiError(w, http.StatusForbidden, reason)
				return
			}
			s.handleGRPCUpstreamPassthrough(w, r)
			return
		}
		if isCloudCodePath(r.URL.Path) {
			if ok, reason := browserRequestAllowed(r); !ok {
				writeGeminiError(w, http.StatusForbidden, reason)
				return
			}
			s.handleCloudCode(w, r)
			return
		}
		if isAICodePath(r.URL.Path) {
			if ok, reason := browserRequestAllowed(r); !ok {
				writeGeminiError(w, http.StatusForbidden, reason)
				return
			}
			s.handleAICode(w, r)
			return
		}
		if r.URL.Path == "/" {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":      true,
				"service": "agy-byom",
				"ui":      "Use the BYOM Studio plugin inside Antigravity, or open /studio in a browser",
				"studio":  "/studio",
				"health":  "/healthz",
			})
			return
		}
		http.NotFound(w, r)
	})
}

func requireMethod(method string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		next(w, r)
	}
}

func isLoopbackHostname(hostname string) bool {
	h := strings.ToLower(strings.TrimSpace(hostname))
	if h == "localhost" || h == "127.0.0.1" || h == "::1" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func isPrivateOrLocalHostname(hostname string) bool {
	ip := net.ParseIP(strings.TrimSpace(hostname))
	if ip == nil {
		return false
	}
	return ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

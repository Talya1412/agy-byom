package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"agy-byom/internal/auth"
	"agy-byom/internal/config"
	"agy-byom/internal/protocol"
	"agy-byom/internal/router"
)

func resolveGeminiWebEffort(target router.ResolvedTarget, gReq *protocol.GeminiRequest) (thinkingEnabled bool, extendedThinking bool, effort string) {
	if !target.Model.Reasoning {
		return false, false, ""
	}
	effort = strings.ToLower(strings.TrimSpace(target.EffortOverride))
	if effort == "" && gReq.GenerationConfig != nil && gReq.GenerationConfig.ThinkingConfig != nil {
		effort = strings.ToLower(strings.TrimSpace(gReq.GenerationConfig.ThinkingConfig.ThinkingLevel))
	}
	if effort == "" {
		effort = strings.ToLower(strings.TrimSpace(target.Model.Thinking.DefaultLevel))
	}
	if effort == "" {
		effort = "high"
	}
	switch effort {
	case "off", "none", "minimal":
		return false, false, effort
	case "low":
		return true, false, effort
	default:
		return true, true, effort
	}
}

func (s *Server) executeGeminiWebTarget(
	ctx context.Context,
	w http.ResponseWriter,
	gReq *protocol.GeminiRequest,
	target router.ResolvedTarget,
	isStream bool,
	wantSSE bool,
	actualEffort *string,
	approxTokens ...int,
) (int, int64, protocol.UsageSnapshot, string, error) {
	thinkingEnabled, extendedThinking, effort := resolveGeminiWebEffort(target, gReq)
	if actualEffort != nil {
		*actualEffort = effort
	}
	prep := protocol.BuildGeminiWebPrepared(gReq)
	inTok := prep.InputTokens
	if len(approxTokens) > 0 && approxTokens[0] > inTok {
		inTok = approxTokens[0]
	}

	reqStart := time.Now()
	tried := make(map[string]bool)
	var lastErr error
	lastStatus := http.StatusServiceUnavailable

	for attempt := 0; attempt < 8; attempt++ {
		sess, err := s.geminiWeb.AcquireSession(ctx, tried)
		if err != nil {
			if lastErr != nil {
				return lastStatus, 0, protocol.UsageSnapshot{}, "", lastErr
			}
			return http.StatusServiceUnavailable, 0, protocol.UsageSnapshot{}, "", err
		}
		tried[sess.AccountID] = true

		reqFiles, upErr := protocol.UploadGeminiWebAttachments(ctx, sess, prep.Attachments)
		if upErr != nil {
			st := http.StatusBadGateway
			if ue, ok := upErr.(*protocol.GeminiWebUpstreamError); ok && ue.StatusCode != 0 {
				st = ue.StatusCode
			}
			s.geminiWeb.MarkFailure(sess.AccountID, st, upErr.Error())
			lastStatus, lastErr = st, upErr
			continue
		}

		gwModel := sess.ResolveModel(target.Model.ID)
		res, sendErr := protocol.SendGeminiWebGenerate(ctx, sess, gwModel, prep.Prompt, reqFiles, extendedThinking)
		if sendErr != nil {
			st := http.StatusBadGateway
			if ue, ok := sendErr.(*protocol.GeminiWebUpstreamError); ok && ue.StatusCode != 0 {
				st = ue.StatusCode
			}
			s.geminiWeb.MarkFailure(sess.AccountID, st, sendErr.Error())
			lastStatus, lastErr = st, sendErr
			continue
		}

		if !isStream {
			aResp, parseErr := protocol.GeminiWebStreamToAnthropic(ctx, res.Body, target.Model.ID, thinkingEnabled, prep.HasTools, inTok)
			_ = res.Body.Close()
			if parseErr != nil {
				st := http.StatusBadGateway
				if ue, ok := parseErr.(*protocol.GeminiWebUpstreamError); ok && ue.StatusCode != 0 {
					st = ue.StatusCode
				}
				s.geminiWeb.MarkFailure(sess.AccountID, st, parseErr.Error())
				lastStatus, lastErr = st, parseErr
				if st == http.StatusTooManyRequests || st == http.StatusServiceUnavailable || st == http.StatusUnauthorized {
					continue
				}
				return st, time.Since(reqStart).Milliseconds(), protocol.UsageSnapshot{}, sess.AccountID, parseErr
			}
			s.geminiWeb.MarkSuccess(sess.AccountID)
			ttft := time.Since(reqStart).Milliseconds()
			gResp, usage := protocol.AnthropicUnaryToGemini(aResp, target.Ref, protocol.NewToolResponseContext(gReq))
			w.Header().Set("X-BYOM-Provider", target.Provider.ID)
			w.Header().Set("X-BYOM-Model", target.Model.ID)
			w.Header().Set("X-BYOM-Route", target.Reason)
			w.Header().Set("X-BYOM-Account", sess.AccountID)
			writeJSON(w, http.StatusOK, gResp)
			return http.StatusOK, ttft, usage, sess.AccountID, nil
		}

		// Streaming response: wait for the first non-error chunk before committing HTTP 200
		// so quota (1037) / transient (1013) RPC errors inside HTTP 200 frames still fail over cleanly.
		type gwStreamDone struct {
			usage protocol.UsageSnapshot
			err   error
		}
		chunkCh := make(chan *protocol.GeminiResponse, 8)
		doneCh := make(chan gwStreamDone, 1)

		pr, pw := io.Pipe()
		go func() {
			serr := protocol.GeminiWebStreamToAnthropicSSE(ctx, res.Body, pw, target.Model.ID, thinkingEnabled, prep.HasTools, inTok)
			_ = res.Body.Close()
			_ = pw.CloseWithError(serr)
		}()
		go func() {
			u, serr := protocol.StreamAnthropicToGemini(pr, target.Ref, func(chunk *protocol.GeminiResponse) error {
				select {
				case chunkCh <- chunk:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}, protocol.NewToolResponseContext(gReq))
			_ = pr.Close()
			doneCh <- gwStreamDone{usage: u, err: serr}
		}()

		var (
			firstChunk *protocol.GeminiResponse
			preDone    *gwStreamDone
		)
		select {
		case c := <-chunkCh:
			firstChunk = c
		case d := <-doneCh:
			// Drain one buffered chunk if it raced just before doneCh
			select {
			case c := <-chunkCh:
				firstChunk = c
			default:
				preDone = &d
			}
		}

		if firstChunk == nil {
			var serr error
			if preDone != nil {
				serr = preDone.err
			}
			if serr == nil {
				serr = errors.New("empty stream from Gemini Web")
			}
			st := http.StatusBadGateway
			if ue, ok := serr.(*protocol.GeminiWebUpstreamError); ok && ue.StatusCode != 0 {
				st = ue.StatusCode
			}
			s.geminiWeb.MarkFailure(sess.AccountID, st, serr.Error())
			lastStatus, lastErr = st, serr
			if st == http.StatusTooManyRequests || st == http.StatusServiceUnavailable || st == http.StatusUnauthorized || st == http.StatusBadGateway {
				continue
			}
			return st, time.Since(reqStart).Milliseconds(), protocol.UsageSnapshot{}, sess.AccountID, serr
		}

		flusher, _ := w.(http.Flusher)
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-BYOM-Provider", target.Provider.ID)
		w.Header().Set("X-BYOM-Model", target.Model.ID)
		w.Header().Set("X-BYOM-Route", target.Reason)
		w.Header().Set("X-BYOM-Account", sess.AccountID)
		if wantSSE {
			w.Header().Set("Content-Type", "text/event-stream")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(http.StatusOK)

		ttftMs := time.Since(reqStart).Milliseconds()
		var arrayStarted bool
		if !wantSSE {
			_, _ = io.WriteString(w, "[")
		}
		writeStreamChunk := func(chunk *protocol.GeminiResponse) error {
			b, err := json.Marshal(chunk)
			if err != nil {
				return err
			}
			if wantSSE {
				if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
					return err
				}
			} else {
				if arrayStarted {
					if _, err := io.WriteString(w, ",\n"); err != nil {
						return err
					}
				}
				arrayStarted = true
				if _, err := w.Write(b); err != nil {
					return err
				}
			}
			if flusher != nil {
				flusher.Flush()
			}
			return nil
		}

		writeErr := writeStreamChunk(firstChunk)
		var finalDone gwStreamDone
		if preDone != nil {
			finalDone = *preDone
		} else {
		streamLoop:
			for {
				select {
				case c := <-chunkCh:
					if writeErr == nil {
						writeErr = writeStreamChunk(c)
					}
				case d := <-doneCh:
					finalDone = d
					for {
						select {
						case c := <-chunkCh:
							if writeErr == nil {
								writeErr = writeStreamChunk(c)
							}
						default:
							break streamLoop
						}
					}
				}
			}
		}

		if writeErr != nil {
			s.geminiWeb.MarkFailure(sess.AccountID, http.StatusBadGateway, writeErr.Error())
			return http.StatusOK, ttftMs, finalDone.usage, sess.AccountID, fmt.Errorf("%w: %v", errStreamCommitted, writeErr)
		}
		if finalDone.err != nil {
			s.geminiWeb.MarkFailure(sess.AccountID, http.StatusBadGateway, finalDone.err.Error())
			return http.StatusOK, ttftMs, finalDone.usage, sess.AccountID, fmt.Errorf("%w: %v", errStreamCommitted, finalDone.err)
		}
		if !wantSSE {
			_, _ = io.WriteString(w, "]")
			if flusher != nil {
				flusher.Flush()
			}
		}
		s.geminiWeb.MarkSuccess(sess.AccountID)
		return http.StatusOK, ttftMs, finalDone.usage, sess.AccountID, nil
	}

	if lastErr == nil {
		lastErr = errors.New("no Gemini Web account succeeded")
	}
	return lastStatus, 0, protocol.UsageSnapshot{}, "", lastErr
}

// geminiWebProbe executes one unary round through Gemini Web for provider/tool self-tests.
func (s *Server) geminiWebProbe(ctx context.Context, modelID string, gReq *protocol.GeminiRequest) (*protocol.GeminiResponse, int, int64, protocol.UsageSnapshot, error) {
	start := time.Now()
	prep := protocol.BuildGeminiWebPrepared(gReq)
	tried := make(map[string]bool)
	var lastErr error
	lastStatus := http.StatusServiceUnavailable

	for attempt := 0; attempt < 8; attempt++ {
		sess, err := s.geminiWeb.AcquireSession(ctx, tried)
		if err != nil {
			if lastErr != nil {
				return nil, lastStatus, time.Since(start).Milliseconds(), protocol.UsageSnapshot{}, lastErr
			}
			return nil, http.StatusServiceUnavailable, time.Since(start).Milliseconds(), protocol.UsageSnapshot{}, err
		}
		tried[sess.AccountID] = true

		gwModel := sess.ResolveModel(modelID)
		res, err := protocol.SendGeminiWebGenerate(ctx, sess, gwModel, prep.Prompt, nil, false)
		if err != nil {
			st := http.StatusBadGateway
			if ue, ok := err.(*protocol.GeminiWebUpstreamError); ok && ue.StatusCode != 0 {
				st = ue.StatusCode
			}
			s.geminiWeb.MarkFailure(sess.AccountID, st, err.Error())
			lastStatus, lastErr = st, err
			continue
		}
		aResp, parseErr := protocol.GeminiWebStreamToAnthropic(ctx, res.Body, modelID, false, prep.HasTools, prep.InputTokens)
		_ = res.Body.Close()
		if parseErr != nil {
			st := http.StatusBadGateway
			if ue, ok := parseErr.(*protocol.GeminiWebUpstreamError); ok && ue.StatusCode != 0 {
				st = ue.StatusCode
			}
			s.geminiWeb.MarkFailure(sess.AccountID, st, parseErr.Error())
			lastStatus, lastErr = st, parseErr
			continue
		}
		s.geminiWeb.MarkSuccess(sess.AccountID)
		gResp, usage := protocol.AnthropicUnaryToGemini(aResp, modelID, protocol.NewToolResponseContext(gReq))
		return gResp, http.StatusOK, time.Since(start).Milliseconds(), usage, nil
	}
	if lastErr == nil {
		lastErr = errors.New("all Gemini Web accounts failed")
	}
	return nil, lastStatus, time.Since(start).Milliseconds(), protocol.UsageSnapshot{}, lastErr
}

func (s *Server) handleGeminiWebAccounts(w http.ResponseWriter, _ *http.Request) {
	accounts, err := s.geminiWeb.List()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	pool, _ := s.geminiWeb.PoolConfig()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"accounts": accounts,
		"pool":     pool,
	})
}

func (s *Server) handleGeminiWebImport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Cookies    json.RawMessage `json:"cookies"`
		CookiesStr string          `json:"cookiesText"`
		Label      string          `json:"label"`
		AutoExpand *bool           `json:"autoExpand"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	raw := body.Cookies
	if len(raw) == 0 && strings.TrimSpace(body.CookiesStr) != "" {
		raw = []byte(body.CookiesStr)
	}
	expand := true
	if body.AutoExpand != nil {
		expand = *body.AutoExpand
	}
	ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
	defer cancel()
	accounts, err := s.geminiWeb.ImportCookies(ctx, raw, "json", body.Label, expand)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": accounts})
}

func (s *Server) handleGeminiWebImportFirefox(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Profile string `json:"profile"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body)
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	accounts, err := s.geminiWeb.ImportFirefoxCookies(ctx, strings.TrimSpace(body.Profile))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": accounts})
}

func (s *Server) handleGeminiWebRefresh(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	accounts, err := s.geminiWeb.RefreshAll(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": accounts})
}

func (s *Server) handleGeminiWebPool(w http.ResponseWriter, r *http.Request) {
	var body auth.PoolConfig
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	pool, err := s.geminiWeb.SetPoolConfig(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pool": pool})
}

func (s *Server) handleGeminiWebToggle(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AccountID string `json:"accountId"`
		Enabled   bool   `json:"enabled"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body); err != nil || strings.TrimSpace(body.AccountID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "accountId is required"})
		return
	}
	accounts, err := s.geminiWeb.SetAccountEnabled(strings.TrimSpace(body.AccountID), body.Enabled)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": accounts})
}

func (s *Server) handleGeminiWebRemove(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AccountID string `json:"accountId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body); err != nil || strings.TrimSpace(body.AccountID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "accountId is required"})
		return
	}
	accounts, err := s.geminiWeb.RemoveAccount(strings.TrimSpace(body.AccountID))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": accounts})
}

func (s *Server) handleGeminiWebResetCooldown(w http.ResponseWriter, _ *http.Request) {
	s.geminiWeb.ResetCooldowns()
	accounts, _ := s.geminiWeb.List()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": accounts})
}

func (s *Server) handleGeminiWebModels(w http.ResponseWriter, _ *http.Request) {
	discovered := s.geminiWeb.ListDiscoveredModels()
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
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "models": out})
}

func (s *Server) handleGeminiWebUsage(w http.ResponseWriter, r *http.Request) {
	force := r.Method == http.MethodPost || r.URL.Query().Get("force") == "1"
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	accounts, err := s.geminiWeb.FetchAllUsage(ctx, force)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": accounts})
}

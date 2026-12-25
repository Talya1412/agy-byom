package searchai

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"agy-byom/internal/protocol"
)

func TestResolveBrowserWSURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			_, _ = w.Write([]byte(`{"webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/abc"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	got, err := ResolveBrowserWSURL(context.Background(), srv.URL, "")
	if err != nil {
		t.Fatalf("ResolveBrowserWSURL /json/version: %v", err)
	}
	if got != "ws://127.0.0.1:9222/devtools/browser/abc" {
		t.Fatalf("got %q", got)
	}

	var redirectHits atomic.Int32
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHits.Add(1)
		_, _ = w.Write([]byte(`{"webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/redirected"}`))
	}))
	defer redirectTarget.Close()
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTarget.URL+r.URL.Path, http.StatusFound)
	}))
	defer redirecting.Close()
	if _, err := ResolveBrowserWSURL(context.Background(), redirecting.URL, ""); err == nil {
		t.Fatal("expected redirect rejection")
	}
	if redirectHits.Load() != 0 {
		t.Fatalf("CDP redirect was followed %d time(s)", redirectHits.Load())
	}

	// 404 fallback to DevToolsActivePort
	srv404 := httptest.NewServer(http.NotFoundHandler())
	defer srv404.Close()
	port := strings.Split(srv404.URL, ":")[2]
	activePath := filepath.Join(t.TempDir(), "DevToolsActivePort")
	if err := os.WriteFile(activePath, []byte(port+"\n/devtools/browser/uuid-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	got404, err := ResolveBrowserWSURL(context.Background(), srv404.URL, activePath)
	if err != nil {
		t.Fatalf("ResolveBrowserWSURL 404 fallback: %v", err)
	}
	want := "ws://127.0.0.1:" + port + "/devtools/browser/uuid-123"
	if got404 != want {
		t.Fatalf("got %q, want %q", got404, want)
	}

	// Mismatched port should fail
	if err := os.WriteFile(activePath, []byte("9999\n/devtools/browser/uuid-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveBrowserWSURL(context.Background(), srv404.URL, activePath); err == nil {
		t.Fatal("expected mismatch error")
	}
}

func TestLoopbackWSClientEcho(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" {
			t.Errorf("unexpected websocket Origin header %q", origin)
		}
		key := r.Header.Get("Sec-WebSocket-Key")
		h := sha1.Sum([]byte(key + wsGUID))
		accept := base64.StdEncoding.EncodeToString(h[:])

		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("hijack unsupported")
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept+"\r\n\r\n")
		_ = buf.Flush()

		ws := &wsConn{conn: conn, br: buf.Reader}
		for {
			_, op, data, err := ws.readFrame()
			if err != nil || op == 0x8 {
				return
			}
			// Echo unmasked server frame
			var hdr [4]byte
			hdr[0] = 0x81
			n := len(data)
			if n <= 125 {
				hdr[1] = byte(n)
				_, _ = conn.Write(hdr[:2])
			} else {
				hdr[1] = 126
				binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
				_, _ = conn.Write(hdr[:4])
			}
			_, _ = conn.Write(data)
		}
	}))
	defer srv.Close()

	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://") + "/devtools/browser/test"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ws, err := dialLoopbackWS(ctx, wsURL)
	if err != nil {
		t.Fatalf("dialLoopbackWS: %v", err)
	}
	defer ws.Close()

	for _, msg := range []string{"hello", strings.Repeat("x", 300)} {
		if err := ws.WriteText(ctx, []byte(msg)); err != nil {
			t.Fatalf("WriteText: %v", err)
		}
		got, err := ws.ReadText(ctx)
		if err != nil {
			t.Fatalf("ReadText: %v", err)
		}
		if string(got) != msg {
			t.Fatalf("echo mismatch: len %d vs %d", len(got), len(msg))
		}
	}
}

func TestLoopbackWSReadHonorsCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Sec-WebSocket-Key")
		h := sha1.Sum([]byte(key + wsGUID))
		accept := base64.StdEncoding.EncodeToString(h[:])
		hj := w.(http.Hijacker)
		conn, buf, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept+"\r\n\r\n")
		_ = buf.Flush()
		serverWS := &wsConn{conn: conn, br: buf.Reader}
		for {
			if _, _, _, err := serverWS.readFrame(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://") + "/devtools/browser/test"
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer dialCancel()
	ws, err := dialLoopbackWS(dialCtx, wsURL)
	if err != nil {
		t.Fatalf("dialLoopbackWS: %v", err)
	}
	defer ws.Close()
	if err := ws.WriteText(dialCtx, []byte(`{"id":1}`)); err != nil {
		t.Fatalf("WriteText: %v", err)
	}

	readCtx, cancelRead := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := ws.ReadText(readCtx)
		errCh <- err
	}()
	cancelRead()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected canceled read error")
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("ReadText ignored context cancellation")
	}
}

func TestFormatPrompt(t *testing.T) {
	got := FormatPrompt([]protocol.OpenAIMessage{
		{Role: "system", Content: "Be brief."},
		{Role: "user", Content: "Hi"},
		{Role: "assistant", Content: "Hello!"},
		{Role: "user", Content: "Reply OK"},
	})
	if !strings.Contains(got, "Instructions:\nBe brief.") || !strings.Contains(got, "User: Reply OK") {
		t.Fatalf("unexpected formatted prompt:\n%s", got)
	}
	sysIdx := strings.Index(got, "Instructions:\nBe brief.")
	hiIdx := strings.Index(got, "User: Hi")
	assistantIdx := strings.Index(got, "Assistant: Hello!")
	latestIdx := strings.Index(got, "User: Reply OK")
	if sysIdx < 0 || hiIdx < sysIdx || assistantIdx < hiIdx || latestIdx < assistantIdx {
		t.Fatalf("prompt sections out of order: sys=%d hi=%d assistant=%d latest=%d\n%s", sysIdx, hiIdx, assistantIdx, latestIdx, got)
	}

	single := FormatPrompt([]protocol.OpenAIMessage{{Role: "user", Content: "Reply with exactly: OK"}})
	if single != "Reply with exactly: OK" {
		t.Fatalf("single user prompt = %q", single)
	}

	unicodePrompt := FormatPrompt([]protocol.OpenAIMessage{{Role: "user", Content: strings.Repeat("xin chào", maxPromptChars)}})
	if len(unicodePrompt) > maxPromptChars || !utf8.ValidString(unicodePrompt) {
		t.Fatalf("unicode truncation invalid: len=%d valid=%v", len(unicodePrompt), utf8.ValidString(unicodePrompt))
	}

	longInstructions := FormatPrompt([]protocol.OpenAIMessage{
		{Role: "system", Content: strings.Repeat("x", maxPromptChars+100)},
		{Role: "user", Content: "latest request"},
	})
	if len(longInstructions) > maxPromptChars || !strings.Contains(longInstructions, "User: latest request") || !utf8.ValidString(longInstructions) {
		t.Fatalf("latest request not preserved: len=%d valid=%v", len(longInstructions), utf8.ValidString(longInstructions))
	}

	toolInstructions := `Answer normally or request one tool by returning ONLY this JSON object: {"call":"token","name":"TOOL_NAME","arguments":{}}`
	longUserTurn := FormatPrompt([]protocol.OpenAIMessage{
		{Role: "system", Content: toolInstructions},
		{Role: "user", Content: strings.Repeat("u", maxPromptChars+100)},
	}, len(toolInstructions))
	if len(longUserTurn) > maxPromptChars || !strings.Contains(longUserTurn, toolInstructions) || !strings.Contains(longUserTurn, "User: uuu") {
		t.Fatalf("tool instructions or latest turn not preserved: len=%d", len(longUserTurn))
	}

	latestText := strings.Repeat("u", 2000)
	unprotected := FormatPrompt([]protocol.OpenAIMessage{
		{Role: "system", Content: strings.Repeat("x", maxPromptChars+100)},
		{Role: "user", Content: latestText},
	})
	if len(unprotected) > maxPromptChars || !strings.Contains(unprotected, "User: "+latestText) {
		t.Fatalf("unprotected latest turn was truncated: len=%d", len(unprotected))
	}
}

func TestClientCompleteThroughFakeCDP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			wsURL := "ws://" + r.Host + "/devtools/browser/fake"
			_, _ = w.Write([]byte(`{"webSocketDebuggerUrl":"` + wsURL + `"}`))
			return
		}

		key := r.Header.Get("Sec-WebSocket-Key")
		h := sha1.Sum([]byte(key + wsGUID))
		accept := base64.StdEncoding.EncodeToString(h[:])
		hj := w.(http.Hijacker)
		conn, buf, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept+"\r\n\r\n")
		_ = buf.Flush()

		serverWS := &wsConn{conn: conn, br: buf.Reader}
		for {
			fin, opcode, data, err := serverWS.readFrame()
			_ = fin
			if err != nil || opcode == 0x8 {
				return
			}
			var req struct {
				ID        int64  `json:"id"`
				SessionID string `json:"sessionId"`
				Method    string `json:"method"`
				Params    struct {
					Expression string `json:"expression"`
				} `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil || req.ID == 0 {
				continue
			}
			var result any
			switch req.Method {
			case "Target.createTarget":
				result = map[string]any{"targetId": "target-1"}
			case "Target.attachToTarget":
				result = map[string]any{"sessionId": "session-1"}
			case "Target.closeTarget":
				result = map[string]any{}
			case "Runtime.evaluate":
				value := map[string]any{
					"blocked": false, "text": "4", "complete": true,
					"url": "https://www.google.com/search?udm=50", "title": "Google Search",
					"readyState": "complete", "mainLen": 20, "mediaCount": 0, "mediaBytes": 0, "mediaReady": true,
				}
				switch {
				case strings.Contains(req.Params.Expression, "ready: Boolean(ta)"):
					value = map[string]any{"blocked": false, "ready": true}
				case strings.Contains(req.Params.Expression, "AI Mode model menu not found"):
					value = map[string]any{"ok": true, "selected": "Hydrogen"}
				case strings.Contains(req.Params.Expression, "AI Mode input not found"):
					value = map[string]any{"ok": true, "method": "click"}
				}
				result = map[string]any{"result": map[string]any{"value": value}}
			default:
				result = map[string]any{}
			}
			payload, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
			if err := serverWS.writeFrame(context.Background(), 0x1, payload); err != nil {
				return
			}
		}
	}))

	client := NewClient()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.Complete(ctx, srv.URL, "google-search-ai-mode", VariantHydrogen, []protocol.OpenAIMessage{{Role: "user", Content: "What is 2+2?"}})
	client.mu.Lock()
	client.resetSessionLocked()
	client.mu.Unlock()
	srv.Close()
	if err != nil {
		t.Fatalf("Complete through fake CDP: %v", err)
	}
	if len(resp.Choices) != 1 || resp.Choices[0].Message == nil || resp.Choices[0].Message.Content != "4" {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

func TestClientPersistentCDPSessionReusesAndReconnects(t *testing.T) {
	var connCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			wsURL := "ws://" + r.Host + "/devtools/browser/persistent"
			_, _ = w.Write([]byte(`{"webSocketDebuggerUrl":"` + wsURL + `"}`))
			return
		}
		connCount.Add(1)
		key := r.Header.Get("Sec-WebSocket-Key")
		h := sha1.Sum([]byte(key + wsGUID))
		accept := base64.StdEncoding.EncodeToString(h[:])
		hj := w.(http.Hijacker)
		conn, buf, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept+"\r\n\r\n")
		_ = buf.Flush()
		time.Sleep(300 * time.Millisecond)
	}))
	defer srv.Close()

	client := NewClient()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client.mu.Lock()
	s1, err := client.ensureSessionLocked(ctx, srv.URL)
	if err != nil {
		client.mu.Unlock()
		t.Fatalf("first ensureSessionLocked: %v", err)
	}
	s2, err := client.ensureSessionLocked(ctx, srv.URL)
	if err != nil {
		client.mu.Unlock()
		t.Fatalf("second ensureSessionLocked: %v", err)
	}
	if s1 != s2 || connCount.Load() != 1 {
		client.mu.Unlock()
		t.Fatalf("expected reused session (same=%v, conns=%d)", s1 == s2, connCount.Load())
	}
	client.resetSessionLocked()
	s3, err := client.ensureSessionLocked(ctx, srv.URL)
	client.mu.Unlock()
	if err != nil || s3 == s1 || connCount.Load() != 2 {
		t.Fatalf("expected reconnect after reset (err=%v, conns=%d)", err, connCount.Load())
	}
}

func TestLaunchDedicatedChromeGuardsAndAlreadyRunning(t *testing.T) {
	if _, err := LaunchDedicatedChrome(context.Background(), "http://example.com:9222", true); err == nil {
		t.Fatal("expected error for non-loopback URL")
	}
	newVersionServer := func(browser string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/json/version" {
				encoded, _ := json.Marshal(map[string]string{"Browser": browser})
				_, _ = w.Write(encoded)
				return
			}
			http.NotFound(w, r)
		}))
	}
	visibleSrv := newVersionServer("Chrome/143.0")
	defer visibleSrv.Close()
	headlessSrv := newVersionServer("HeadlessChrome/143.0")
	defer headlessSrv.Close()

	res, err := LaunchDedicatedChrome(context.Background(), visibleSrv.URL, false)
	if err != nil {
		t.Fatalf("visible already-running launch: %v", err)
	}
	if !res.OK || !res.AlreadyRunning || res.Headless {
		t.Fatalf("unexpected visible launch result: %+v", res)
	}
	res, err = LaunchDedicatedChrome(context.Background(), headlessSrv.URL, true)
	if err != nil {
		t.Fatalf("headless already-running launch: %v", err)
	}
	if !res.OK || !res.AlreadyRunning || !res.Headless {
		t.Fatalf("unexpected headless launch result: %+v", res)
	}
	if _, err := LaunchDedicatedChrome(context.Background(), visibleSrv.URL, true); err == nil {
		t.Fatal("expected visible-to-headless mode error")
	}
	if _, err := LaunchDedicatedChrome(context.Background(), headlessSrv.URL, false); err == nil {
		t.Fatal("expected headless-to-visible mode error")
	}
}

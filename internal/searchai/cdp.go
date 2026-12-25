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
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
)

func cdpHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func defaultDevToolsActivePortPath() string {
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "windows":
		localAppData := os.Getenv("LOCALAPPDATA")
		if localAppData == "" {
			localAppData = filepath.Join(home, "AppData", "Local")
		}
		return filepath.Join(localAppData, "Google", "Chrome", "User Data", "DevToolsActivePort")
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "Google", "Chrome", "DevToolsActivePort")
	default:
		return filepath.Join(home, ".config", "google-chrome", "DevToolsActivePort")
	}
}

// ResolveBrowserWSURL resolves the Chrome browser-level WebSocket debugger URL
// from /json/version or, for modern Chrome DevTools for Agents, from
// DevToolsActivePort.
func ResolveBrowserWSURL(ctx context.Context, cdpBaseURL, activePortPath string) (string, error) {
	base, err := NormalizeCDPURL(cdpBaseURL)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("invalid Chrome CDP URL: %w", err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+"/json/version", nil)
	if err != nil {
		return "", err
	}
	client := cdpHTTPClient(2500 * time.Millisecond)
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("cannot reach Chrome Remote Debugging at %s: %w", base, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		var info struct {
			WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
		}
		if json.Unmarshal(body, &info) == nil && strings.HasPrefix(info.WebSocketDebuggerURL, "ws://") {
			return info.WebSocketDebuggerURL, nil
		}
		return "", errors.New("Chrome /json/version did not return webSocketDebuggerUrl")
	}

	if resp.StatusCode != http.StatusNotFound {
		return "", fmt.Errorf("Chrome DevTools HTTP %d", resp.StatusCode)
	}

	if strings.TrimSpace(activePortPath) == "" {
		activePortPath = defaultDevToolsActivePortPath()
	}
	raw, rerr := os.ReadFile(activePortPath)
	if rerr != nil {
		return "", fmt.Errorf("Chrome DevTools HTTP 404 and DevToolsActivePort unreadable (%w)", rerr)
	}
	var lines []string
	for _, line := range strings.Split(string(raw), "\n") {
		if t := strings.TrimSpace(line); t != "" {
			lines = append(lines, t)
		}
	}
	if len(lines) < 2 || lines[0] != u.Port() || !strings.HasPrefix(lines[1], "/devtools/browser/") {
		return "", fmt.Errorf("DevToolsActivePort does not match port %s", u.Port())
	}
	return fmt.Sprintf("ws://127.0.0.1:%s%s", lines[0], lines[1]), nil
}

type cdpSession struct {
	ws     *wsConn
	nextID atomic.Int64
}

func newCDPSession(ctx context.Context, wsURL string) (*cdpSession, error) {
	ws, err := dialLoopbackWS(ctx, wsURL)
	if err != nil {
		return nil, err
	}
	return &cdpSession{ws: ws}, nil
}

func (c *cdpSession) Close() error {
	if c == nil || c.ws == nil {
		return nil
	}
	return c.ws.Close()
}

func (c *cdpSession) call(ctx context.Context, sessionID, method string, params any) (json.RawMessage, error) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	id := c.nextID.Add(1)
	msg := map[string]any{
		"id":     id,
		"method": method,
	}
	if sessionID != "" {
		msg["sessionId"] = sessionID
	}
	if params != nil {
		msg["params"] = params
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	if err := c.ws.WriteText(callCtx, payload); err != nil {
		return nil, fmt.Errorf("cdp send %s: %w", method, err)
	}

	for {
		raw, err := c.ws.ReadText(callCtx)
		if err != nil {
			return nil, fmt.Errorf("cdp recv %s: %w", method, err)
		}
		var resp struct {
			ID     int64           `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &resp) != nil || resp.ID == 0 {
			continue // Ignore unsolicited CDP events
		}
		if resp.ID != id {
			continue
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("cdp %s error %d: %s", method, resp.Error.Code, resp.Error.Message)
		}
		return resp.Result, nil
	}
}

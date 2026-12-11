package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf16"

	"agy-byom/internal/config"
	"agy-byom/internal/telemetry"
)

type gwRTFunc func(*http.Request) (*http.Response, error)

func (f gwRTFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGeminiWebServerImportStreamAndFailover(t *testing.T) {
	store, err := config.NewStore(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := New(store, telemetry.NewStore(""))

	var genCalls atomic.Int32
	srv.geminiWeb.SetTransport(gwRTFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(r.URL.Host, "accounts.google.com") && strings.Contains(r.URL.Path, "ListAccounts"):
			body := `)]}'` + "\n" + `["gaia.l.a.r",[["gaia.l.a",1,"U0","u0@gmail.com","",0,0,0,null,1],["gaia.l.a",1,"U1","u1@gmail.com","",0,0,0,null,1]]]`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil

		case strings.Contains(r.URL.Host, "gemini.google.com") && strings.HasSuffix(r.URL.Path, "/app"):
			html := `<script>"SNlM0e":"AT_SERVER","cfb2h":"boq_srv","FdrFJe":"999","TuX5cc":"en","qKIAYe":"feeds/test"</script>`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(html)), Header: make(http.Header), Request: r}, nil

		case strings.Contains(r.URL.Host, "gemini.google.com") && strings.Contains(r.URL.Path, "batchexecute"):
			arr := make([]any, 18)
			arr[14] = 1000
			arr[15] = []any{
				[]any{"56fdd199312815e2", "Auto", "Auto desc", nil, nil, nil, nil, nil, nil, 1, "Auto", "Gemini Auto", "Desc"},
			}
			arr[16] = []any{8}
			arr[17] = []any{19}
			innerBytes, _ := json.Marshal(arr)
			outerBytes, _ := json.Marshal([]any{[]any{"wrb.fr", "otAQ7b", string(innerBytes)}})
			payload := ")]}'\n" + itoaSrv(len(utf16.Encode([]rune("\n"+string(outerBytes))))) + "\n" + string(outerBytes)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(payload)), Header: make(http.Header), Request: r}, nil

		case strings.Contains(r.URL.Host, "gemini.google.com") && strings.Contains(r.URL.Path, "StreamGenerate"):
			n := genCalls.Add(1)
			if n == 1 {
				// First account returns RPC quota error 1037 inside HTTP 200 frame -> pre-commit failover must switch to account 2 cleanly!
				errFrame := []any{nil, nil, nil, nil, nil, []any{nil, nil, []any{[]any{nil, []any{1037}}}}}
				outer, _ := json.Marshal([]any{errFrame})
				payload := ")]}'\n" + itoaSrv(len(utf16.Encode([]rune("\n"+string(outer))))) + "\n" + string(outer)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(payload)), Header: make(http.Header), Request: r}, nil
			}
			inner, _ := json.Marshal([]any{
				nil, []any{"c1", "r1"}, nil, nil,
				[]any{func() []any {
					c := make([]any, 38)
					c[0] = "rc1"
					c[1] = []any{`<tool_call>{"name":"ping_tool","arguments":{"ok":true}}</tool_call>`}
					c[8] = []any{2}
					c[37] = []any{[]any{"thinking trace"}}
					return c
				}()},
			})
			outer, _ := json.Marshal([]any{[]any{"wrb.fr", nil, string(inner)}})
			payload := ")]}'\n" + itoaSrv(len(utf16.Encode([]rune("\n"+string(outer))))) + "\n" + string(outer)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(payload)), Header: make(http.Header), Request: r}, nil
		}
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("not found")), Header: make(http.Header), Request: r}, nil
	}))

	// 1. Import cookies via Admin HTTP API
	impReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:24180/api/v1/gemini-web/import",
		strings.NewReader(`{"cookies":[{"name":"__Secure-1PSID","value":"S1","domain":".google.com"}]}`))
	impReq.Host = "127.0.0.1:24180"
	impReq.Header.Set("Content-Type", "application/json")
	impRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(impRec, impReq)
	if impRec.Code != http.StatusOK {
		t.Fatalf("import failed (%d): %s", impRec.Code, impRec.Body.String())
	}

	// 2. Register gemini-web provider into vault
	cfg := store.Get()
	cfg.Providers = []config.ProviderConfig{{
		ID:       "gemini-web",
		Name:     "Gemini Web",
		Enabled:  true,
		API:      "gemini-web",
		BaseURL:  "https://gemini.google.com",
		AuthType: "none",
		Models: []config.ModelConfig{{
			ID:            "gemini-auto",
			Alias:         "gemini-auto",
			Name:          "Gemini Auto",
			Enabled:       true,
			Inputs:        []string{"text", "image"},
			Reasoning:     true,
			Thinking:      config.ThinkingConfig{Mode: "enabled", Efforts: []string{"low", "high"}, DefaultLevel: "high"},
			ContextWindow: 1000000,
			MaxTokens:     65536,
			DefaultMaxOut: 16384,
			SupportsTools: true,
		}},
	}}
	if err := store.Save(cfg); err != nil {
		t.Fatal(err)
	}

	// 3. Invoke streamGenerateContent over Gemini wire proxy; expect failover from 429 to account 2 + tool call emitted!
	gPayload, _ := json.Marshal(map[string]any{
		"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "Call ping_tool"}}}},
		"tools": []any{map[string]any{"functionDeclarations": []any{map[string]any{
			"name": "ping_tool", "parameters": map[string]any{"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}},
		}}}},
	})
	genReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:24180/v1beta/models/gemini-auto:streamGenerateContent?alt=sse", bytes.NewReader(gPayload))
	genReq.Header.Set("Content-Type", "application/json")
	genRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(genRec, genReq)
	if genRec.Code != http.StatusOK {
		t.Fatalf("streamGenerateContent failed (%d): %s", genRec.Code, genRec.Body.String())
	}
	if genCalls.Load() != 2 {
		t.Fatalf("expected 429 failover to second account (2 attempts), got %d", genCalls.Load())
	}
	body := genRec.Body.String()
	if !strings.Contains(body, `"functionCall"`) || !strings.Contains(body, `"ping_tool"`) {
		t.Fatalf("expected functionCall ping_tool in SSE body:\n%s", body)
	}
}

func itoaSrv(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

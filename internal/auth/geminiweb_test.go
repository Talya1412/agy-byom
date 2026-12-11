package auth

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestGeminiFrameParserUTF16(t *testing.T) {
	inner := `[["wrb.fr","otAQ7b","[\"🚀xin chào\"]"]]`
	units := len(utf16.Encode([]rune("\n" + inner)))
	raw := ")]}'\n\n" + itoa(units) + "\n" + inner

	var p GeminiFrameParser
	var frames []any
	// Feed byte-by-byte across UTF-8 rune boundaries in chunks to verify incremental framing.
	for i := 0; i < len(raw); i += 5 {
		end := min(i+5, len(raw))
		frames = append(frames, p.Feed(raw[i:end])...)
	}
	frames = append(frames, p.Flush()...)
	if len(frames) != 1 {
		t.Fatalf("expected 1 frame, got %d (%#v)", len(frames), frames)
	}
	if got := JSPBString(frames[0], 1); got != "otAQ7b" {
		t.Fatalf("unexpected rpc id %q", got)
	}
}

func TestParseGeminiWebCookiesVariants(t *testing.T) {
	// Array format
	cookies, err := ParseGeminiWebCookies([]byte(`[{"name":"__Secure-1PSID","value":"v1","domain":".google.com"},{"name":"other","value":"x","domain":".example.com"}]`))
	if err != nil || len(cookies) != 1 {
		t.Fatalf("expected 1 google cookie, got %d err=%v", len(cookies), err)
	}
	// Map format
	cookies, err = ParseGeminiWebCookies([]byte(`{"SID":"s1","__Secure-1PSID":"p1"}`))
	if err != nil || len(cookies) != 2 {
		t.Fatalf("expected 2 cookies from map, got %d err=%v", len(cookies), err)
	}
	// Missing auth cookie error
	if _, err := ParseGeminiWebCookies([]byte(`[{"name":"NID","value":"x","domain":".google.com"}]`)); err == nil {
		t.Fatal("expected error when no session cookie is present")
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGeminiWebMultiAccountExpansionTOSAndPool(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "gemini_web_accounts.json")
	mgr := NewGeminiWebManager(storePath)

	sawOSIDOnU1 := false
	mgr.SetTransport(rtFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(r.URL.Host, "accounts.google.com") && strings.Contains(r.URL.Path, "ListAccounts"):
			body := `)]}'` + "\n" + `["gaia.l.a.r",[["gaia.l.a",1,"User Zero","zero@gmail.com","",0,0,0,null,1],["gaia.l.a",1,"User One","one@gmail.com","",0,0,0,null,1],["gaia.l.a",1,"User Two","two@gmail.com","",0,0,0,null,1]]]`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil

		case strings.Contains(r.URL.Host, "gemini.google.com") && strings.HasSuffix(r.URL.Path, "/app"):
			if strings.HasPrefix(r.URL.Path, "/u/1/") {
				for _, c := range r.Cookies() {
					if c.Name == "OSID" || c.Name == "__Secure-OSID" {
						sawOSIDOnU1 = true
					}
				}
			}
			html := `<script>"SNlM0e":"AT_TOKEN_XYZ","cfb2h":"boq_test","FdrFJe":"12345","TuX5cc":"en","qKIAYe":"feeds/test"</script>`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(html)), Header: make(http.Header), Request: r}, nil

		case strings.Contains(r.URL.Host, "gemini.google.com") && strings.Contains(r.URL.Path, "batchexecute"):
			var statusVal any = 1000
			if strings.HasPrefix(r.URL.Path, "/u/2/") {
				statusVal = 1040 // TOS_PENDING
			}
			partBody, _ := json.Marshal(map[string]any{
				"15": statusVal, // test nested sparse/array below — build proper array
			})
			_ = partBody
			arr := make([]any, 18)
			arr[14] = statusVal
			arr[15] = []any{
				[]any{"56fdd199312815e2", "Nhanh", "Nhanh desc", nil, nil, nil, nil, nil, nil, 1, "Nhanh", "3 Flash", "Desc"},
				[]any{"e6fa609c3fa255c0", "Tư duy", "Tư duy desc", nil, nil, nil, nil, nil, nil, 3, "Tư duy", "3.1 Pro", "Desc"},
			}
			arr[16] = []any{8} // PRO
			arr[17] = []any{19}
			innerBytes, _ := json.Marshal(arr)
			outerBytes, _ := json.Marshal([]any{[]any{"wrb.fr", "otAQ7b", string(innerBytes)}})
			payload := ")]}'\n" + itoa(len(utf16.Encode([]rune("\n"+string(outerBytes))))) + "\n" + string(outerBytes)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(payload)), Header: make(http.Header), Request: r}, nil
		}
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("not found")), Header: make(http.Header), Request: r}, nil
	}))

	input := `[
		{"name":"__Secure-1PSID","value":"SECRET_PSID_VALUE","domain":".google.com"},
		{"name":"OSID","value":"SECRET_OSID_VALUE","domain":"gemini.google.com"}
	]`
	sums, err := mgr.ImportCookies(context.Background(), []byte(input), "firefox", "", true)
	if err != nil {
		t.Fatalf("ImportCookies failed: %v", err)
	}
	if len(sums) != 3 {
		t.Fatalf("expected 3 accounts expanded, got %d", len(sums))
	}
	if sawOSIDOnU1 {
		t.Fatal("OSID must be stripped on authuser > 0")
	}
	if sums[0].Status != "ready" || sums[0].Tier != "PRO" {
		t.Fatalf("u=0 status/tier unexpected: %+v", sums[0])
	}
	if sums[2].Status != "tos_pending" || sums[2].TosURL != "https://gemini.google.com/u/2/app" {
		t.Fatalf("u=2 tos_pending unexpected: %+v", sums[2])
	}

	// Verify serialized summaries contain zero secret cookie values.
	b, _ := json.Marshal(sums)
	if strings.Contains(string(b), "SECRET_PSID_VALUE") || strings.Contains(string(b), "SECRET_OSID_VALUE") {
		t.Fatal("summary JSON leaked secret cookies")
	}

	// Verify pool skips tos_pending (u=2) and rotates between u=0 and u=1.
	s1, err := mgr.AcquireSession(context.Background(), nil)
	if err != nil {
		t.Fatalf("AcquireSession 1: %v", err)
	}
	mgr.MarkSuccess(s1.AccountID)
	s2, err := mgr.AcquireSession(context.Background(), nil)
	if err != nil {
		t.Fatalf("AcquireSession 2: %v", err)
	}
	if s1.AuthUser == s2.AuthUser {
		t.Fatalf("expected round-robin to alternate accounts, both picked u=%d", s1.AuthUser)
	}
	if s1.AuthUser == 2 || s2.AuthUser == 2 {
		t.Fatal("tos_pending account u=2 must never be selected")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

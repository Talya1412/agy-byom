package searchai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"agy-byom/internal/protocol"
)

// Google AI Mode's textarea is limited to 30000 characters. Keep a safety
// margin while preserving enough room for Antigravity instructions and tool signatures.
const maxPromptChars = 24000

// Client drives Google Search AI Mode in a background Chrome tab via a
// persistent browser-level CDP WebSocket session.
type Client struct {
	mu             sync.Mutex
	activePortPath string
	cdp            *cdpSession
	cdpWSURL       string
}

func NewClient() *Client {
	return &Client{}
}

func (c *Client) resetSessionLocked() {
	if c.cdp != nil {
		_ = c.cdp.Close()
		c.cdp = nil
	}
	c.cdpWSURL = ""
}

func (c *Client) ensureSessionLocked(ctx context.Context, cdpBaseURL string) (*cdpSession, error) {
	wsURL, err := ResolveBrowserWSURL(ctx, cdpBaseURL, c.activePortPath)
	if err != nil {
		c.resetSessionLocked()
		return nil, err
	}
	if c.cdp != nil && c.cdpWSURL == wsURL {
		return c.cdp, nil
	}
	c.resetSessionLocked()
	cdp, err := newCDPSession(ctx, wsURL)
	if err != nil {
		return nil, err
	}
	c.cdp = cdp
	c.cdpWSURL = wsURL
	return cdp, nil
}

// CloseBrowser asks the connected Chrome instance to exit and drops the local
// CDP session either way.
func (c *Client) CloseBrowser(ctx context.Context, cdpBaseURL string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cdp, err := c.ensureSessionLocked(ctx, cdpBaseURL)
	if err != nil {
		return err
	}
	_, err = cdp.call(ctx, "", "Browser.close", nil)
	c.resetSessionLocked()
	if err != nil {
		checkCtx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
		_, checkErr := ResolveBrowserWSURL(checkCtx, cdpBaseURL, c.activePortPath)
		cancel()
		if checkErr != nil || (strings.Contains(err.Error(), "Browser.close") && strings.Contains(strings.ToLower(err.Error()), "eof")) {
			return nil
		}
	}
	return err
}

// FormatPrompt converts OpenAI messages into a compact prompt string bounded by
// maxPromptChars, keeping system instructions and the latest user message.
func FormatPrompt(messages []protocol.OpenAIMessage, protectedSystemBytes ...int) string {
	var sysParts []string
	var turns []string

	for _, m := range messages {
		text := extractOpenAIMessageText(m.Content)
		if strings.TrimSpace(text) == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(m.Role)) {
		case "system":
			sysParts = append(sysParts, text)
		case "assistant":
			turns = append(turns, "Assistant: "+text)
		default:
			turns = append(turns, "User: "+text)
		}
	}

	if len(turns) == 1 && len(sysParts) == 0 {
		out := strings.TrimPrefix(turns[0], "User: ")
		if len(out) > maxPromptChars {
			return truncatePromptBytes(out, maxPromptChars)
		}
		return out
	}

	sysText := ""
	if len(sysParts) > 0 {
		sysText = "Instructions:\n" + strings.Join(sysParts, "\n\n")
	}
	if len(turns) == 0 {
		return strings.TrimSpace(truncatePromptBytes(sysText, maxPromptChars))
	}

	// Keep system instructions before the transcript. The protected prefix is
	// required for text-tool decoding; otherwise the latest turn wins the budget
	// over non-critical system/context text, because it is the actual request.
	latest := turns[len(turns)-1]
	sysPart := ""
	if sysText != "" {
		sepLen := 2
		protectedLen := 0
		if len(protectedSystemBytes) > 0 {
			protectedLen = protectedSystemBytes[0]
		}
		if protectedLen > 0 {
			protectedLen += len("Instructions:\n")
		}
		if protectedLen > len(sysText) {
			protectedLen = len(sysText)
		}
		switch {
		case len(sysText)+len(latest)+sepLen <= maxPromptChars:
			sysPart = sysText
		case protectedLen+len(latest)+sepLen <= maxPromptChars:
			sysPart = truncatePromptBytes(sysText, maxPromptChars-len(latest)-sepLen)
		default:
			systemBudget := protectedLen
			if systemBudget > maxPromptChars-sepLen-1 {
				systemBudget = maxPromptChars - sepLen - 1
			}
			if systemBudget < 0 {
				systemBudget = 0
			}
			sysPart = truncatePromptBytes(sysText, systemBudget)
		}
	}

	sepLen := 0
	if strings.TrimSpace(sysPart) != "" {
		sepLen = 2
	}
	latestBudget := maxPromptChars - len(sysPart) - sepLen
	if latestBudget < 0 {
		latestBudget = 0
	}
	latestPart := truncatePromptBytes(latest, latestBudget)

	currentParts := make([]string, 0, 2)
	if strings.TrimSpace(sysPart) != "" {
		currentParts = append(currentParts, sysPart)
	}
	currentParts = append(currentParts, latestPart)
	currentLen := joinedPromptLen(currentParts)

	contextParts := make([]string, 0, len(turns)-1)
	for i := len(turns) - 2; i >= 0; i-- {
		turn := turns[i]
		cost := len(turn) + 2
		if currentLen+cost > maxPromptChars {
			break
		}
		contextParts = append([]string{turn}, contextParts...)
		currentLen += cost
	}

	outParts := make([]string, 0, len(contextParts)+2)
	if strings.TrimSpace(sysPart) != "" {
		outParts = append(outParts, sysPart)
	}
	outParts = append(outParts, contextParts...)
	outParts = append(outParts, latestPart)
	return strings.TrimSpace(strings.Join(outParts, "\n\n"))
}

func joinedPromptLen(parts []string) int {
	total := 0
	for i, part := range parts {
		if i > 0 {
			total += 2
		}
		total += len(part)
	}
	return total
}

func truncatePromptBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && (s[maxBytes]&0xC0) == 0x80 {
		maxBytes--
	}
	return s[:maxBytes]
}

// ExtractOpenAIMessageText flattens the text portions of an OpenAI message.
func ExtractOpenAIMessageText(content any) string {
	return extractOpenAIMessageText(content)
}

func extractOpenAIMessageText(content any) string {
	switch v := content.(type) {
	case string:
		return strings.TrimSpace(v)
	case []protocol.OpenAIContentPart:
		var parts []string
		for _, p := range v {
			if p.Type == "text" && strings.TrimSpace(p.Text) != "" {
				parts = append(parts, p.Text)
			}
		}
		return strings.Join(parts, "\n")
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		var arr []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &arr) == nil {
			var parts []string
			for _, item := range arr {
				if item.Type == "text" && strings.TrimSpace(item.Text) != "" {
					parts = append(parts, item.Text)
				}
			}
			return strings.Join(parts, "\n")
		}
		return ""
	}
}

func (c *Client) Complete(ctx context.Context, cdpBaseURL, modelID, variant string, messages []protocol.OpenAIMessage, protectedSystemBytes ...int) (*protocol.OpenAIResponse, error) {
	variant = NormalizeVariant(variant)
	prompt := FormatPrompt(messages, protectedSystemBytes...)
	if strings.TrimSpace(prompt) == "" {
		return nil, errors.New("empty prompt for Google Search AI Mode")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	cdp, err := c.ensureSessionLocked(ctx, cdpBaseURL)
	if err != nil && strings.Contains(err.Error(), "cannot reach Chrome Remote Debugging") {
		// Selecting this model in Antigravity is an explicit request to use the
		// browser bridge. Start the dedicated signed-in profile instead of failing
		// every turn merely because Chrome was closed or the machine rebooted.
		if _, launchErr := LaunchDedicatedChrome(ctx, cdpBaseURL, false); launchErr == nil {
			cdp, err = c.ensureSessionLocked(ctx, cdpBaseURL)
		}
	}
	if err != nil {
		return nil, err
	}

	// Never use a query-string submission: the model variant must be selected
	// before the prompt is submitted, and pre-filling q= would race that choice.
	targetURL := "https://www.google.com/search?udm=50"

	createRes, err := cdp.call(ctx, "", "Target.createTarget", map[string]any{
		"url":        targetURL,
		"background": true,
	})
	if err != nil {
		// Stale/dropped WebSocket session: reconnect once and retry.
		c.resetSessionLocked()
		cdp, err = c.ensureSessionLocked(ctx, cdpBaseURL)
		if err != nil {
			return nil, err
		}
		createRes, err = cdp.call(ctx, "", "Target.createTarget", map[string]any{
			"url":        targetURL,
			"background": true,
		})
		if err != nil {
			c.resetSessionLocked()
			return nil, fmt.Errorf("open background tab: %w", err)
		}
	}
	var targetOut struct {
		TargetID string `json:"targetId"`
	}
	if err := json.Unmarshal(createRes, &targetOut); err != nil || targetOut.TargetID == "" {
		return nil, errors.New("missing targetId from Chrome")
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if c.cdp != nil {
			_, _ = c.cdp.call(closeCtx, "", "Target.closeTarget", map[string]any{"targetId": targetOut.TargetID})
		}
	}()

	attachRes, err := cdp.call(ctx, "", "Target.attachToTarget", map[string]any{
		"targetId": targetOut.TargetID,
		"flatten":  true,
	})
	if err != nil {
		if strings.Contains(err.Error(), "cdp recv") || strings.Contains(err.Error(), "cdp send") {
			c.resetSessionLocked()
		}
		return nil, fmt.Errorf("attach to tab: %w", err)
	}
	var attachOut struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(attachRes, &attachOut); err != nil || attachOut.SessionID == "" {
		return nil, errors.New("missing sessionId from Chrome")
	}
	sid := attachOut.SessionID

	// Wait up to 12s for AI Mode textarea to be ready (or detect CAPTCHA/gate).
	if err := c.waitForInput(ctx, cdp, sid); err != nil {
		if strings.Contains(err.Error(), "cdp recv") || strings.Contains(err.Error(), "cdp send") {
			c.resetSessionLocked()
		}
		return nil, err
	}
	if err := c.selectVariant(ctx, cdp, sid, variant); err != nil {
		if strings.Contains(err.Error(), "cdp recv") || strings.Contains(err.Error(), "cdp send") {
			c.resetSessionLocked()
		}
		return nil, err
	}
	if err := c.submitPrompt(ctx, cdp, sid, prompt); err != nil {
		if strings.Contains(err.Error(), "cdp recv") || strings.Contains(err.Error(), "cdp send") {
			c.resetSessionLocked()
		}
		return nil, err
	}

	replyText, media, err := c.waitForResponse(ctx, cdp, sid)
	if err != nil {
		if strings.Contains(err.Error(), "cdp recv") || strings.Contains(err.Error(), "cdp send") {
			c.resetSessionLocked()
		}
		return nil, err
	}

	return &protocol.OpenAIResponse{
		ID:    fmt.Sprintf("searchai-%d", time.Now().UnixMilli()),
		Model: modelID,
		Choices: []protocol.OpenAIChoice{{
			Index:        0,
			FinishReason: "stop",
			Message: &protocol.OpenAIRespMsg{
				Role:    "assistant",
				Content: replyText,
				Media:   media,
			},
		}},
	}, nil
}

func (c *Client) evalJSON(ctx context.Context, cdp *cdpSession, sid, expr string, dst any) error {
	raw, err := cdp.call(ctx, sid, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  true,
	})
	if err != nil {
		return err
	}
	var env struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return err
	}
	if env.ExceptionDetails != nil {
		return fmt.Errorf("page script error: %s", env.ExceptionDetails.Text)
	}
	if dst != nil && len(env.Result.Value) > 0 {
		return json.Unmarshal(env.Result.Value, dst)
	}
	return nil
}

func (c *Client) waitForInput(ctx context.Context, cdp *cdpSession, sid string) error {
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		var state struct {
			Blocked bool   `json:"blocked"`
			Reason  string `json:"reason"`
			Ready   bool   `json:"ready"`
		}
		err := c.evalJSON(ctx, cdp, sid, `(() => {
			const href = location.href || '';
			if (href.includes('/sorry/') || document.querySelector('#captcha-form, iframe[src*="recaptcha"], iframe[title*="reCAPTCHA"]')) {
				return { blocked: true, reason: 'Google Search triggered a CAPTCHA or anti-bot check. Please resolve it manually in Chrome.' };
			}
			const pageText = ((document.querySelector('[role="main"], main, #main, #rcnt') || document.body)?.innerText || '');
			const aiUnavailable = (/AI Mode/i.test(pageText) && /(?:not available|isn['’]t available|currently unavailable|unavailable) on this device or account/i.test(pageText)) || (/Chế độ AI/i.test(pageText) && /hiện chưa dùng được trên thiết bị hoặc tài khoản/i.test(pageText));
			if (aiUnavailable) {
				return { blocked: true, reason: 'Google Search says AI Mode is unavailable on this device or account. If Chrome is headless, stop it and use visible Chrome instead.' };
			}
			const ta = document.querySelector('[role="main"] textarea, main textarea, textarea.ITIRGe, textarea');
			return { blocked: false, ready: Boolean(ta) };
		})()`, &state)
		if err == nil {
			if state.Blocked {
				return errors.New(state.Reason)
			}
			if state.Ready {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(350 * time.Millisecond):
		}
	}
	return errors.New("timed out waiting for Google Search AI Mode input in Chrome")
}

func (c *Client) submitPrompt(ctx context.Context, cdp *cdpSession, sid, prompt string) error {
	encodedPrompt, err := json.Marshal(prompt)
	if err != nil {
		return err
	}
	expr := fmt.Sprintf(`(() => {
		const prompt = %s;
		const ta = document.querySelector('[role="main"] textarea, main textarea, textarea.ITIRGe, textarea');
		if (!ta) return { ok: false, error: 'AI Mode input not found' };
		ta.focus();
		const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
		setter.call(ta, prompt);
		ta.dispatchEvent(new Event('input', { bubbles: true }));
		ta.dispatchEvent(new Event('change', { bubbles: true }));
		const container = ta.closest('form, .usImhc, .Uu3Gac, div');
		const buttons = container ? Array.from(container.querySelectorAll('button')) : [];
		const submitBtn = buttons.find(b => {
			const st = getComputedStyle(b);
			return !b.disabled && st.display !== 'none' && st.visibility !== 'hidden' && b.offsetParent !== null && (b.classList.contains('OEueve') || b.type === 'submit' || /send|gửi/i.test(b.getAttribute('aria-label') || b.innerText || ''));
		});
		if (submitBtn) {
			submitBtn.click();
			return { ok: true, method: 'click' };
		}
		ta.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', code: 'Enter', keyCode: 13, which: 13, bubbles: true }));
		return { ok: true, method: 'enter' };
	})()`, string(encodedPrompt))

	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := c.evalJSON(ctx, cdp, sid, expr, &res); err != nil {
		return err
	}
	if !res.OK {
		return errors.New(res.Error)
	}
	return nil
}

func (c *Client) selectVariant(ctx context.Context, cdp *cdpSession, sid, variant string) error {
	encodedVariant, err := json.Marshal(NormalizeVariant(variant))
	if err != nil {
		return err
	}
	expr := fmt.Sprintf(`(async () => {
		const wanted = %s;
		const sleep = (ms) => new Promise(resolve => setTimeout(resolve, ms));
		const label = (el) => ((el.getAttribute('aria-label') || el.innerText || '').trim());
		const items = () => Array.from(document.querySelectorAll('button[role="menuitemradio"]'));
		const isWanted = (el) => label(el).toLowerCase() === wanted.toLowerCase();
		const selected = () => items().find(el => isWanted(el) && (el.getAttribute('aria-checked') === 'true' || el.className.includes('Jais6b')));
		const openerButton = () => {
			const buttons = Array.from(document.querySelectorAll('button[aria-haspopup="menu"]'));
			return buttons.find(b => /file|tool|model|tệp|công cụ|mô hình/i.test((b.getAttribute('aria-label') || '') + ' ' + (b.innerText || ''))) || buttons[0] || null;
		};
		const openMenu = async () => {
			if (items().length > 0) return true;
			const opener = openerButton();
			if (!opener) return false;
			opener.click();
			await sleep(500);
			return items().length > 0;
		};
		if (!(await openMenu())) return { ok: false, error: 'AI Mode model menu not found' };
		let current = selected();
		if (current) {
			document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', code: 'Escape', keyCode: 27, which: 27, bubbles: true }));
			return { ok: true, selected: wanted, already: true };
		}
		const item = items().find(isWanted);
		if (!item) return { ok: false, error: 'AI Mode model variant not found: ' + wanted };
		item.click();
		await sleep(650);
		if (items().length === 0) {
			const opener = openerButton();
			if (opener) {
				opener.click();
				await sleep(450);
			}
		}
		if (!selected()) return { ok: false, error: 'AI Mode model variant did not become selected: ' + wanted };
		document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', code: 'Escape', keyCode: 27, which: 27, bubbles: true }));
		const ta = document.querySelector('[role="main"] textarea, main textarea, textarea.ITIRGe, textarea');
		if (ta) ta.focus();
		return { ok: true, selected: wanted };
	})()`, string(encodedVariant))

	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := c.evalJSON(ctx, cdp, sid, expr, &res); err != nil {
		return err
	}
	if !res.OK {
		return errors.New(res.Error)
	}
	return nil
}

func (c *Client) waitForResponse(ctx context.Context, cdp *cdpSession, sid string) (string, []protocol.OpenAIMedia, error) {
	deadline := time.Now().Add(30 * time.Second)
	var lastText string
	var lastEvalErr string
	var lastDiag string
	stableCount := 0

	for time.Now().Before(deadline) {
		var poll struct {
			Blocked    bool   `json:"blocked"`
			Reason     string `json:"reason"`
			Text       string `json:"text"`
			Complete   bool   `json:"complete"`
			URL        string `json:"url"`
			Title      string `json:"title"`
			ReadyState string `json:"readyState"`
			MainLen    int    `json:"mainLen"`
			MediaCount int    `json:"mediaCount"`
			MediaBytes int    `json:"mediaBytes"`
			MediaReady bool   `json:"mediaReady"`
		}
		err := c.evalJSON(ctx, cdp, sid, `(() => {
			const href = location.href || '';
			if (href.includes('/sorry/') || document.querySelector('#captcha-form, iframe[src*="recaptcha"], iframe[title*="reCAPTCHA"]')) {
				return { blocked: true, reason: 'Google Search triggered a CAPTCHA or anti-bot check. Please resolve it manually in Chrome.', url: href };
			}
			const main = document.querySelector('[role="main"], main, #main, #rcnt') || document.body;
			const mainLen = main ? (main.innerText || '').trim().length : 0;
			const diag = { url: href, title: document.title || '', readyState: document.readyState || '', mainLen };
			if (!main) return { ...diag, text: '', complete: false };
			const pageText = (main.innerText || '').trim();
			const aiUnavailable = (/AI Mode/i.test(pageText) && /(?:not available|isn['’]t available|currently unavailable|unavailable) on this device or account/i.test(pageText)) || (/Chế độ AI/i.test(pageText) && /hiện chưa dùng được trên thiết bị hoặc tài khoản/i.test(pageText));

			let text = '';
			let complete = false;
			let mediaCount = 0;
			let mediaBytes = 0;
			let mediaReady = true;

			// 1. Primary container (.Zkbeff inside main, excluding sidebar nav)
			const containers = Array.from(main.querySelectorAll('.Zkbeff')).filter(el => !el.closest('nav, [role="navigation"]'));
			if (containers.length > 0) {
				const last = containers[containers.length - 1];
				complete = Boolean(last.querySelector('.zkL70c, button.bKxaof'));
				// Only the answer blocks are authoritative. The surrounding card also
				// contains the echoed prompt and file-sharing UI; cloning it can return
				// before the answer streams in and mistake that chrome for a response.
				const blocks = Array.from(last.querySelectorAll('.n6owBd.awi2gc'));
				if (blocks.length > 0) {
					text = blocks.map(b => (b.innerText || '').trim()).filter(Boolean).join('\n\n');
				}
				for (const img of Array.from(last.querySelectorAll('img'))) {
					const src = img.currentSrc || img.src || '';
					if (!src.startsWith('data:image/')) continue;
					if (!img.complete) {
						mediaCount++;
						mediaBytes += src.length;
						mediaReady = false;
						continue;
					}
					if (img.naturalWidth < 32 || img.naturalHeight < 32) continue;
					mediaCount++;
					mediaBytes += src.length;
				}
			}

			// Only an otherwise-unrecognized page may be classified as the unsupported-device
			// error; a valid extracted answer must win even when it discusses availability.
			if (!text && aiUnavailable) {
				return { ...diag, blocked: true, reason: 'Google Search says AI Mode is unavailable on this device or account. If Chrome is headless, stop it and use visible Chrome instead.' };
			}

			// No broad page-text fallback: ordinary Google result or error page copy must
			// fail closed instead of being mistaken for an AI Mode answer.
			return { ...diag, blocked: false, text: text.trim(), complete, mediaCount, mediaBytes, mediaReady };
		})()`, &poll)
		if err != nil {
			lastEvalErr = err.Error()
		} else {
			lastEvalErr = ""
			lastDiag = fmt.Sprintf("url=%q ready=%s mainLen=%d title=%q", poll.URL, poll.ReadyState, poll.MainLen, poll.Title)
			if poll.Blocked {
				return "", nil, errors.New(poll.Reason)
			}
			if (poll.Text != "" || poll.MediaCount > 0) && poll.MediaReady {
				fingerprint := fmt.Sprintf("%s\x00%d:%d", poll.Text, poll.MediaCount, poll.MediaBytes)
				if fingerprint == lastText {
					stableCount++
				} else {
					lastText = fingerprint
					stableCount = 0
				}
				if (poll.Complete && stableCount >= 1) || stableCount >= 4 {
					var media []protocol.OpenAIMedia
					if poll.MediaCount > 0 {
						var err error
						media, err = c.extractGeneratedMedia(ctx, cdp, sid)
						if err != nil {
							return "", nil, fmt.Errorf("extract generated media: %w", err)
						}
					}
					return poll.Text, media, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", nil, fmt.Errorf("google search ai mode canceled (%s; evalErr=%s): %w", lastDiag, lastEvalErr, ctx.Err())
		case <-time.After(400 * time.Millisecond):
		}
	}

	return "", nil, fmt.Errorf("timed out waiting for Google Search AI Mode response (%s; evalErr=%s)", lastDiag, lastEvalErr)
}

const generatedImageScanPrelude = `
function scanGeneratedImages() {
	const main = document.querySelector('[role="main"], main, #main, #rcnt') || document.body;
	if (!main) return [];
	const containers = Array.from(main.querySelectorAll('.Zkbeff')).filter(el => !el.closest('nav, [role="navigation"]'));
	const last = containers[containers.length - 1];
	if (!last) return [];
	const out = [];
	const seen = new Set();
	for (const img of Array.from(last.querySelectorAll('img'))) {
		const src = img.currentSrc || img.src || '';
		if (!src.startsWith('data:image/') || img.naturalWidth < 32 || img.naturalHeight < 32) continue;
		const comma = src.indexOf(',');
		if (comma < 0) continue;
		const mimeType = src.slice('data:'.length, comma).split(';')[0];
		const data = src.slice(comma + 1);
		if (!mimeType || !data) continue;
		const key = data.length + ':' + data.slice(0, 128) + ':' + data.slice(-64);
		if (seen.has(key)) continue;
		seen.add(key);
		out.push({ mimeType, data, key, length: data.length });
	}
	return out;
}
`

type generatedImageDescriptor struct {
	MimeType string `json:"mimeType"`
	Key      string `json:"key"`
	Length   int    `json:"length"`
}

const generatedImageChunkChars = 1 << 20

func (c *Client) extractGeneratedMedia(ctx context.Context, cdp *cdpSession, sid string) ([]protocol.OpenAIMedia, error) {
	var descriptors []generatedImageDescriptor
	if err := c.evalJSON(ctx, cdp, sid, generatedImageScanPrelude+`(() => scanGeneratedImages().map(item => ({ mimeType: item.mimeType, key: item.key, length: item.length })))()`, &descriptors); err != nil {
		return nil, err
	}
	media := make([]protocol.OpenAIMedia, 0, len(descriptors))
	for _, desc := range descriptors {
		var data strings.Builder
		data.Grow(desc.Length)
		for offset := 0; offset < desc.Length; offset += generatedImageChunkChars {
			end := offset + generatedImageChunkChars
			if end > desc.Length {
				end = desc.Length
			}
			expr := generatedImageScanPrelude + fmt.Sprintf(`(() => {
				const item = scanGeneratedImages().find(candidate => candidate.key === '%s');
				if (!item) return { found: false, chunk: '' };
				return { found: true, chunk: item.data.slice(%d, %d) };
			})()`, desc.Key, offset, end)
			var payload struct {
				Found bool   `json:"found"`
				Chunk string `json:"chunk"`
			}
			if err := c.evalJSON(ctx, cdp, sid, expr, &payload); err != nil {
				return nil, err
			}
			if !payload.Found || payload.Chunk == "" {
				return nil, fmt.Errorf("generated image changed while extracting data at offset %d", offset)
			}
			data.WriteString(payload.Chunk)
		}
		if data.Len() != desc.Length {
			return nil, fmt.Errorf("generated image extraction truncated: got %d of %d bytes", data.Len(), desc.Length)
		}
		media = append(media, protocol.OpenAIMedia{MimeType: desc.MimeType, Data: data.String()})
	}
	return media, nil
}

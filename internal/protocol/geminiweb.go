package protocol

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"agy-byom/internal/auth"
)

const (
	gwPromptCompactThreshold = 120000
	gwKeepRecentToolResults  = 4
	gwUploadEndpoint         = "https://content-push.googleapis.com/upload"
)

var (
	reGWCardContent = regexp.MustCompile(`^https?://googleusercontent\.com/card_content/\d+`)
	reGWArtifact    = regexp.MustCompile(`https?://googleusercontent\.com/(?:\w+/)+\d+\n*`)
	reGWFlickerEsc  = regexp.MustCompile(`\\+[` + "`" + `*_~].*$`)
	reGWToolTag     = regexp.MustCompile(`(?s)<tool_call>\s*(.*?)\s*</tool_call>`)
	reGWBareWinEsc  = regexp.MustCompile(`\\([^"\\/bfnrtu])`)
)

// GeminiWebUpstreamError captures an upstream error code/status from Gemini Web so callers
// can rotate to another pooled account cleanly before committing a stream.
type GeminiWebUpstreamError struct {
	StatusCode int
	ErrorCode  int
	Message    string
}

func (e *GeminiWebUpstreamError) Error() string {
	if e.ErrorCode != 0 {
		return fmt.Sprintf("gemini-web (code %d): %s", e.ErrorCode, e.Message)
	}
	return fmt.Sprintf("gemini-web (HTTP %d): %s", e.StatusCode, e.Message)
}

// GeminiWebAttachment holds decoded image bytes ready to upload via content-push.
type GeminiWebAttachment struct {
	MimeType string
	Data     []byte
	Filename string
}

// GeminiWebPreparedRequest holds the flattened prompt, continuation keys, and optional image attachments.
type GeminiWebPreparedRequest struct {
	Prompt              string
	LastTurnPrompt      string
	TranscriptBase      string
	SessionKey          string
	PrefixKey           string
	PrefixTokens        int
	CanContinue         bool
	HasTools            bool
	ToolNames           []string
	Attachments         []GeminiWebAttachment
	LastTurnAttachments []GeminiWebAttachment
	InputTokens         int
}

// GeminiWebErrToolRefusal is returned before committing output when the model
// ignores available tools and responds with a "no local filesystem access" refusal.
const GeminiWebErrToolRefusal = 4090

// GeminiWebStreamMeta captures stateful continuation metadata and normalized output
// so subsequent turns can reuse cached conversation prefixes cleanly.
type GeminiWebStreamMeta struct {
	RejectToolRefusal bool
	Metadata          []any
	AssistantText     string
	ToolCalls         []gwToolCall
}

// GeminiWebStreamChunk is one parsed delta emitted by Gemini Web StreamGenerate.
type GeminiWebStreamChunk struct {
	ThoughtDelta string
	TextDelta    string
	Final        bool
}

// BuildGeminiWebPrepared converts an incoming Antigravity GeminiRequest into a flat
// prompt (with memoized tool instructions + conversation history), stateful continuation
// prefix hashes, and decoded images.
func BuildGeminiWebPrepared(gReq *GeminiRequest) GeminiWebPreparedRequest {
	var tools []GeminiFunctionDeclaration
	for _, td := range gReq.Tools {
		tools = append(tools, td.FunctionDeclarations...)
	}
	var toolNames []string
	for _, fn := range tools {
		toolNames = append(toolNames, fn.Name)
	}

	var prefixStatic []string
	var sysText string
	sysInst := gReq.SystemInstruction
	if sysInst == nil {
		sysInst = gReq.SystemInstSnake
	}
	if sysInst != nil {
		var sysParts []string
		for _, p := range sysInst.Parts {
			if strings.TrimSpace(p.Text) != "" {
				sysParts = append(sysParts, p.Text)
			}
		}
		if len(sysParts) > 0 {
			sysText = strings.Join(sysParts, "\n")
			prefixStatic = append(prefixStatic, "[System Instruction]\n"+sysText)
		}
	}

	if len(tools) > 0 {
		prefixStatic = append(prefixStatic, buildGeminiWebToolPrompt(tools))
	}

	var (
		sections            = append([]string(nil), prefixStatic...)
		attachments         []GeminiWebAttachment
		lastTurnAttachments []GeminiWebAttachment
		firstUserSection    string
		priorTurns          []string
		lastTurnSection     string
		lastTurnIsUser      bool
	)
	for idx, c := range gReq.Contents {
		isLast := idx == len(gReq.Contents)-1
		rawRole := strings.ToLower(strings.TrimSpace(c.Role))
		role := "User"
		if rawRole == "model" {
			role = "Assistant"
		}
		var turnText []string
		var turnAtts []GeminiWebAttachment
		for _, p := range c.Parts {
			if p.Thought {
				continue
			}
			if p.Text != "" {
				turnText = append(turnText, p.Text)
			}
			if p.FunctionCall != nil {
				argsJSON, _ := json.Marshal(p.FunctionCall.Args)
				turnText = append(turnText, fmt.Sprintf("<tool_call>\n{\"name\":%q,\"arguments\":%s}\n</tool_call>", p.FunctionCall.Name, string(argsJSON)))
			}
			if p.FunctionResponse != nil {
				respJSON, _ := json.Marshal(p.FunctionResponse.Response)
				var partNotes []string
				for _, rp := range p.FunctionResponse.Parts {
					if strings.TrimSpace(rp.Text) != "" {
						partNotes = append(partNotes, rp.Text)
					}
					if rp.InlineData != nil && strings.HasPrefix(strings.ToLower(strings.TrimSpace(rp.InlineData.MimeType)), "image/") {
						if raw, err := base64.StdEncoding.DecodeString(rp.InlineData.Data); err == nil && len(raw) > 0 {
							att := GeminiWebAttachment{
								MimeType: strings.ToLower(strings.TrimSpace(rp.InlineData.MimeType)),
								Data:     raw,
								Filename: fmt.Sprintf("tool_img_%d.png", len(attachments)+len(turnAtts)+1),
							}
							turnAtts = append(turnAtts, att)
						}
					}
				}
				line := fmt.Sprintf("Tool result (%s): %s", p.FunctionResponse.Name, string(respJSON))
				if len(partNotes) > 0 {
					line += "\n" + strings.Join(partNotes, "\n")
				}
				turnText = append(turnText, line)
			}
			if p.InlineData != nil && strings.TrimSpace(p.InlineData.Data) != "" {
				mime := strings.ToLower(strings.TrimSpace(p.InlineData.MimeType))
				if strings.HasPrefix(mime, "image/") {
					if raw, err := base64.StdEncoding.DecodeString(p.InlineData.Data); err == nil && len(raw) > 0 {
						ext := ".png"
						switch mime {
						case "image/jpeg", "image/jpg":
							ext = ".jpg"
						case "image/webp":
							ext = ".webp"
						case "image/gif":
							ext = ".gif"
						}
						turnAtts = append(turnAtts, GeminiWebAttachment{
							MimeType: mime,
							Data:     raw,
							Filename: fmt.Sprintf("image_%d%s", len(attachments)+len(turnAtts)+1, ext),
						})
					}
				} else {
					turnText = append(turnText, fmt.Sprintf("[Omitted unsupported attachment of type %s]", p.InlineData.MimeType))
				}
			}
		}
		attachments = append(attachments, turnAtts...)
		if isLast {
			lastTurnAttachments = append(lastTurnAttachments, turnAtts...)
			lastTurnIsUser = role == "User"
		}
		if len(turnText) > 0 {
			sec := fmt.Sprintf("[%s]\n%s", role, strings.Join(turnText, "\n"))
			if firstUserSection == "" && role == "User" {
				firstUserSection = sec
			}
			if isLast {
				lastTurnSection = sec
			} else {
				priorTurns = append(priorTurns, sec)
			}
			sections = append(sections, sec)
		}
	}

	transcriptBase := compactOldToolSections(strings.Join(sections, "\n\n"))

	var reminder string
	if len(tools) > 0 {
		forceTool := gReq.ToolConfig != nil && gReq.ToolConfig.FunctionCallingConfig != nil && strings.EqualFold(gReq.ToolConfig.FunctionCallingConfig.Mode, "ANY")
		if forceTool {
			allowed := ""
			if len(gReq.ToolConfig.FunctionCallingConfig.AllowedFunctionNames) > 0 {
				allowed = " Allowed tool(s): " + strings.Join(gReq.ToolConfig.FunctionCallingConfig.AllowedFunctionNames, ", ") + "."
			}
			reminder = "[Instructions Reminder]\nYou MUST call a tool now using `<tool_call>{\"name\":\"...\",\"arguments\":{...}}</tool_call>` with valid JSON and every required field (do NOT say you lack local access — output ONLY the JSON action)." + allowed
		} else {
			reminder = "[Instructions Reminder]\nIf the user's request involves inspecting files, running commands, searching, or using any listed tool, DO NOT say you lack access to the local filesystem or IDE — the host orchestrator intercepts and executes `<tool_call>{\"name\":\"...\",\"arguments\":{...}}</tool_call>` on the user's machine and returns `Tool result (...)` next turn. Output ONLY `<tool_call>...</tool_call>` (with every required field), otherwise answer in plain prose."
		}
		sections = append(sections, reminder)
	}

	prompt := compactOldToolSections(strings.Join(sections, "\n\n"))

	// Session key stays stable for an entire conversation (system + tools + first user turn)
	// so pooled accounts maintain sticky affinity even across multi-turn growth.
	sessionKey := sha256HexString(sysText + "\x00" + strings.Join(toolNames, ",") + "\x00" + firstUserSection)

	var (
		prefixKey      string
		prefixTokens   int
		lastTurnPrompt string
		canContinue    bool
	)
	if len(gReq.Contents) >= 2 && lastTurnIsUser && strings.TrimSpace(lastTurnSection) != "" {
		prefixSections := append([]string(nil), prefixStatic...)
		prefixSections = append(prefixSections, priorTurns...)
		prefixRaw := compactOldToolSections(strings.Join(prefixSections, "\n\n"))
		prefixKey = sha256HexString(prefixRaw)
		prefixTokens = max(1, len(prefixRaw)/4)
		lastTurnPrompt = lastTurnSection
		if reminder != "" {
			lastTurnPrompt += "\n\n" + reminder
		}
		canContinue = true
	}

	return GeminiWebPreparedRequest{
		Prompt:              prompt,
		LastTurnPrompt:      lastTurnPrompt,
		TranscriptBase:      transcriptBase,
		SessionKey:          sessionKey,
		PrefixKey:           prefixKey,
		PrefixTokens:        prefixTokens,
		CanContinue:         canContinue,
		HasTools:            len(tools) > 0,
		ToolNames:           toolNames,
		Attachments:         attachments,
		LastTurnAttachments: lastTurnAttachments,
		InputTokens:         max(1, len(prompt)/4),
	}
}

type gwToolPromptEntry struct {
	prompt    string
	expiresAt time.Time
}

var (
	gwToolPromptMu    sync.RWMutex
	gwToolPromptCache = make(map[string]gwToolPromptEntry)
)

func buildGeminiWebToolPrompt(tools []GeminiFunctionDeclaration) string {
	rawKey, _ := json.Marshal(tools)
	key := sha256HexBytes(rawKey)
	now := time.Now()
	gwToolPromptMu.RLock()
	if cached, ok := gwToolPromptCache[key]; ok && now.Before(cached.expiresAt) {
		gwToolPromptMu.RUnlock()
		return cached.prompt
	}
	gwToolPromptMu.RUnlock()

	var sb strings.Builder
	sb.WriteString("[Available Tools — Host JSON Action Format]\nYou are generating structured JSON actions for an external desktop client runner. You do not access local files yourself—whenever a task asks to inspect/edit/search/run something, simply output `<tool_call>{\"name\":\"<tool_name>\",\"arguments\":{...}}</tool_call>` so the external client receives the JSON action, executes it locally, and feeds back `Tool result (...)` next turn. Escape Windows backslashes as `\\\\`.\n\n")
	for _, fn := range tools {
		compacted := compactJSONSchemaMap(fn.EffectiveParameters())
		sb.WriteString("- ")
		sb.WriteString(fn.Name)
		if desc := strings.TrimSpace(fn.Description); desc != "" {
			if len(desc) > 220 {
				desc = desc[:220] + "..."
			}
			sb.WriteString(": ")
			sb.WriteString(desc)
		}
		sb.WriteString("\n  Parameters: ")
		sb.Write(compacted)
		sb.WriteByte('\n')
	}
	res := sb.String()

	gwToolPromptMu.Lock()
	if len(gwToolPromptCache) > 128 {
		for k, v := range gwToolPromptCache {
			if now.After(v.expiresAt) {
				delete(gwToolPromptCache, k)
			}
		}
		if len(gwToolPromptCache) > 128 {
			clear(gwToolPromptCache)
		}
	}
	gwToolPromptCache[key] = gwToolPromptEntry{prompt: res, expiresAt: now.Add(30 * time.Minute)}
	gwToolPromptMu.Unlock()
	return res
}

func compactJSONSchemaMap(schema map[string]any) []byte {
	if len(schema) == 0 {
		return []byte(`{"type":"object","properties":{}}`)
	}
	stripped := stripSchemaNoise(schema)
	b, err := json.Marshal(stripped)
	if err != nil {
		return []byte(`{"type":"object","properties":{}}`)
	}
	return b
}

func stripSchemaNoise(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if k == "$schema" || k == "additionalProperties" || k == "title" {
				continue
			}
			if k == "description" {
				if s, ok := val.(string); ok && len(s) > 160 {
					out[k] = s[:160] + "..."
					continue
				}
			}
			out[k] = stripSchemaNoise(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = stripSchemaNoise(item)
		}
		return out
	default:
		return v
	}
}

func compactOldToolSections(prompt string) string {
	if len(prompt) <= gwPromptCompactThreshold {
		return prompt
	}
	parts := strings.Split(prompt, "\n\n")
	var toolIdxs []int
	for i, part := range parts {
		if strings.Contains(part, "Tool result (") {
			toolIdxs = append(toolIdxs, i)
		}
	}
	if len(toolIdxs) <= gwKeepRecentToolResults {
		return prompt
	}
	compactBefore := toolIdxs[len(toolIdxs)-gwKeepRecentToolResults]
	for _, idx := range toolIdxs {
		if idx >= compactBefore {
			break
		}
		if len(parts[idx]) > 600 {
			parts[idx] = parts[idx][:320] + "\n...[older tool output compacted]...\n" + parts[idx][len(parts[idx])-180:]
		}
	}
	return strings.Join(parts, "\n\n")
}

type gwUploadCacheEntry struct {
	ref       string
	expiresAt time.Time
}

var (
	gwUploadCacheMu sync.Mutex
	gwUploadCache   = make(map[string]gwUploadCacheEntry)
)

// UploadGeminiWebAttachments uploads inline images to Google's push storage for this session,
// deduplicating repeated uploads across multi-turn prompts via an in-memory SHA-256 TTL cache.
func UploadGeminiWebAttachments(ctx context.Context, sess *auth.GeminiWebSession, atts []GeminiWebAttachment) ([]any, error) {
	if len(atts) == 0 {
		return nil, nil
	}
	var out []any
	now := time.Now()
	for _, att := range atts {
		sum := sha256.Sum256(att.Data)
		cacheKey := sess.AccountID + ":" + hex.EncodeToString(sum[:])

		gwUploadCacheMu.Lock()
		if cached, ok := gwUploadCache[cacheKey]; ok && now.Before(cached.expiresAt) {
			gwUploadCacheMu.Unlock()
			out = append(out, []any{[]any{cached.ref}, att.Filename})
			continue
		}
		gwUploadCacheMu.Unlock()

		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, att.Filename))
		h.Set("Content-Type", att.MimeType)
		part, err := mw.CreatePart(h)
		if err != nil {
			return nil, err
		}
		if _, err := part.Write(att.Data); err != nil {
			return nil, err
		}
		if err := mw.Close(); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, gwUploadEndpoint, &body)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Origin", "https://gemini.google.com")
		req.Header.Set("Referer", "https://gemini.google.com/")
		req.Header.Set("X-Tenant-Id", "bard-storage")
		req.Header.Set("Push-ID", sess.PushID)

		resp, err := sess.Client.Do(req)
		if err != nil {
			return nil, err
		}
		refBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			return nil, &GeminiWebUpstreamError{StatusCode: resp.StatusCode, Message: "image upload failed"}
		}
		ref := strings.TrimSpace(string(refBytes))
		if ref != "" {
			gwUploadCacheMu.Lock()
			if len(gwUploadCache) > 256 {
				for k, v := range gwUploadCache {
					if now.After(v.expiresAt) {
						delete(gwUploadCache, k)
					}
				}
				if len(gwUploadCache) > 256 {
					clear(gwUploadCache)
				}
			}
			gwUploadCache[cacheKey] = gwUploadCacheEntry{ref: ref, expiresAt: now.Add(15 * time.Minute)}
			gwUploadCacheMu.Unlock()
			out = append(out, []any{[]any{ref}, att.Filename})
		}
	}
	return out, nil
}

// SendGeminiWebGenerate opens a stateless temporary StreamGenerate request against gemini.google.com.
func SendGeminiWebGenerate(
	ctx context.Context,
	sess *auth.GeminiWebSession,
	model auth.GeminiWebModel,
	prompt string,
	reqFiles []any,
	extendedThinking bool,
) (*http.Response, error) {
	return SendGeminiWebGenerateWithMeta(ctx, sess, model, prompt, reqFiles, extendedThinking, nil)
}

// SendGeminiWebGenerateWithMeta opens a StreamGenerate request, passing optional cached
// conversation metadata (`partJSON[1]` or `[nil*9, partJSON[25]]`) to resume server context.
func SendGeminiWebGenerateWithMeta(
	ctx context.Context,
	sess *auth.GeminiWebSession,
	model auth.GeminiWebModel,
	prompt string,
	reqFiles []any,
	extendedThinking bool,
	chatMetadata []any,
) (*http.Response, error) {
	uuidVal := newGWRandomUUID()

	meta := []any{"", "", "", nil, nil, nil, nil, nil, nil, ""}
	if len(chatMetadata) >= 10 {
		meta = chatMetadata
	} else if len(chatMetadata) >= 3 {
		meta[0] = chatMetadata[0]
		meta[1] = chatMetadata[1]
		meta[2] = chatMetadata[2]
	}

	msgContent := []any{prompt, 0, nil, reqFiles, nil, nil, 0}
	inner := make([]any, 81)
	inner[0] = msgContent
	inner[1] = []string{sess.Language}
	inner[2] = meta
	inner[6] = []int{1}
	inner[7] = 1
	inner[10] = 1
	inner[11] = 0
	inner[17] = [][]int{{0}}
	inner[18] = 0
	inner[27] = 1
	inner[30] = []int{4}
	inner[41] = []int{1}
	inner[45] = 1 // temporary chat
	inner[53] = 0
	inner[59] = uuidVal
	inner[61] = []any{}
	inner[68] = 1
	inner[79] = model.ModelNumber
	if extendedThinking {
		inner[80] = 2
	} else {
		inner[80] = 1
	}

	innerJSON, _ := json.Marshal(inner)
	fReq, _ := json.Marshal([]any{nil, string(innerJSON)})

	u, _ := url.Parse(sess.BaseURL() + "/_/BardChatUi/data/assistant.lamda.BardFrontendService/StreamGenerate")
	q := u.Query()
	q.Set("hl", sess.Language)
	q.Set("_reqid", strconv.Itoa(sess.NextReqID()))
	q.Set("rt", "c")
	if sess.BuildLabel != "" {
		q.Set("bl", sess.BuildLabel)
	}
	if sess.SessionID != "" {
		q.Set("f.sid", sess.SessionID)
	}
	u.RawQuery = q.Encode()

	form := url.Values{}
	form.Set("at", sess.AccessToken)
	form.Set("f.req", string(fReq))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=utf-8")
	req.Header.Set("Origin", "https://gemini.google.com")
	req.Header.Set("Referer", "https://gemini.google.com/")
	req.Header.Set("X-Same-Domain", "1")
	req.Header.Set("x-goog-ext-525005358-jspb", fmt.Sprintf(`["%s",1]`, uuidVal))
	req.Header.Set("x-goog-ext-73010989-jspb", "[0]")
	req.Header.Set("x-goog-ext-73010990-jspb", "[0,0,0]")
	if model.ModelID != "" {
		req.Header.Set("x-goog-ext-525001261-jspb", model.HeaderValue(extendedThinking, sess.HeaderSessionID))
	}

	resp, err := sess.Client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.Request != nil && resp.Request.URL != nil && strings.Contains(resp.Request.URL.Host, "accounts.google.com") {
		resp.Body.Close()
		return nil, &GeminiWebUpstreamError{StatusCode: http.StatusUnauthorized, Message: "session redirected to Google Sign-In"}
	}
	ctype := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ctype, "text/html") {
		resp.Body.Close()
		return nil, &GeminiWebUpstreamError{StatusCode: http.StatusForbidden, Message: "upstream returned unexpected HTML / verification challenge; check account session in browser"}
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		status := resp.StatusCode
		return nil, &GeminiWebUpstreamError{StatusCode: status, Message: strings.TrimSpace(string(b))}
	}
	return resp, nil
}

// GeminiWebStreamToAnthropicSSE reads a StreamGenerate HTTP body, extracts thinking + text
// deltas, buffers potential <tool_call> tags when tools are enabled, and writes Anthropic
// Messages SSE events to pw (compatible with StreamAnthropicToGemini).
func GeminiWebStreamToAnthropicSSE(
	ctx context.Context,
	body io.Reader,
	pw io.Writer,
	modelID string,
	thinkingEnabled bool,
	hasTools bool,
	inputTokens int,
) error {
	return GeminiWebStreamToAnthropicSSEWithMeta(ctx, body, pw, modelID, thinkingEnabled, hasTools, inputTokens, nil)
}

// GeminiWebStreamToAnthropicSSEWithMeta streams Anthropic SSE events and records stateful
// continuation metadata in meta if non-nil.
func GeminiWebStreamToAnthropicSSEWithMeta(
	ctx context.Context,
	body io.Reader,
	pw io.Writer,
	modelID string,
	thinkingEnabled bool,
	hasTools bool,
	inputTokens int,
	meta *GeminiWebStreamMeta,
) error {
	var (
		parser          auth.GeminiFrameParser
		lastText        string
		lastThought     string
		started         bool
		thinkingOpen    bool
		textOpen        bool
		blockIdx        int
		accumText       strings.Builder
		sentText        strings.Builder
		pendingTextTail strings.Builder
		bufferedThought strings.Builder
		gateReleased    = !(hasTools && meta != nil && meta.RejectToolRefusal)
	)

	msgID := fmt.Sprintf("msg_gw_%d", time.Now().UnixNano())
	writeEvent := func(ev string, payload any) error {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(pw, "event: %s\ndata: %s\n\n", ev, b)
		return err
	}
	ensureStart := func() error {
		if started {
			return nil
		}
		started = true
		return writeEvent("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":      msgID,
				"type":    "message",
				"role":    "assistant",
				"model":   modelID,
				"content": []any{},
				"usage":   map[string]any{"input_tokens": inputTokens, "output_tokens": 0},
			},
		})
	}
	emitThought := func(delta string) error {
		if !thinkingEnabled || delta == "" {
			return nil
		}
		if err := ensureStart(); err != nil {
			return err
		}
		if !thinkingOpen {
			thinkingOpen = true
			if err := writeEvent("content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         blockIdx,
				"content_block": map[string]any{"type": "thinking", "thinking": ""},
			}); err != nil {
				return err
			}
		}
		return writeEvent("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": blockIdx,
			"delta": map[string]any{"type": "thinking_delta", "thinking": delta},
		})
	}
	closeThinking := func() error {
		if !thinkingOpen {
			return nil
		}
		thinkingOpen = false
		err := writeEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": blockIdx})
		blockIdx++
		return err
	}
	emitTextChunk := func(chunk string) error {
		if chunk == "" {
			return nil
		}
		if err := ensureStart(); err != nil {
			return err
		}
		if err := closeThinking(); err != nil {
			return err
		}
		if !textOpen {
			textOpen = true
			if err := writeEvent("content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         blockIdx,
				"content_block": map[string]any{"type": "text", "text": ""},
			}); err != nil {
				return err
			}
		}
		sentText.WriteString(chunk)
		return writeEvent("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": blockIdx,
			"delta": map[string]any{"type": "text_delta", "text": chunk},
		})
	}

	buf := make([]byte, 16*1024)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n, readErr := body.Read(buf)
		if n > 0 {
			frames := parser.Feed(string(buf[:n]))
			if readErr == io.EOF {
				frames = append(frames, parser.Flush()...)
			}
			for _, fr := range frames {
				if upErr := checkGeminiWebFrameError(fr); upErr != nil {
					return upErr
				}
				innerStr := auth.JSPBString(fr, 2)
				if innerStr == "" {
					continue
				}
				var partJSON []any
				if json.Unmarshal([]byte(innerStr), &partJSON) != nil {
					continue
				}
				if meta != nil {
					if nextMeta := extractGeminiWebResponseMeta(partJSON); len(nextMeta) > 0 {
						meta.Metadata = nextMeta
					}
				}
				cands, _ := auth.JSPBNested(partJSON, 4).([]any)
				if len(cands) == 0 {
					continue
				}
				cand := cands[0]
				ind, _ := auth.JSPBInt(cand, 8, 0)
				isFinal := ind == 2
				rawText, rawThought := extractGeminiWebCandidate(cand)

				var thDelta string
				if rawThought != "" {
					thDelta, lastThought = gwTextDelta(rawThought, lastThought, isFinal)
				}
				txDelta, nextText := gwTextDelta(rawText, lastText, isFinal)
				lastText = nextText

				if thDelta != "" {
					if !gateReleased {
						bufferedThought.WriteString(thDelta)
					} else if err := emitThought(thDelta); err != nil {
						return err
					}
				}
				if txDelta != "" {
					accumText.WriteString(txDelta)
					if !hasTools {
						if err := emitTextChunk(txDelta); err != nil {
							return err
						}
					} else {
						pendingTextTail.WriteString(txDelta)
						if !gateReleased {
							curAccum := accumText.String()
							if strings.Contains(curAccum, "<tool_call") || strings.Contains(curAccum, `{"name"`) || (len(curAccum) >= 260 && !IsGeminiWebToolAccessRefusal(curAccum)) {
								gateReleased = true
								if bufferedThought.Len() > 0 {
									if err := emitThought(bufferedThought.String()); err != nil {
										return err
									}
									bufferedThought.Reset()
								}
							}
						}
						if gateReleased {
							safe, hold := splitSafeToolPrefix(pendingTextTail.String())
							pendingTextTail.Reset()
							pendingTextTail.WriteString(hold)
							if safe != "" {
								if err := emitTextChunk(safe); err != nil {
									return err
								}
							}
						}
					}
				}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}

	fullText := accumText.String()
	var parsedCalls []gwToolCall
	cleanTail := pendingTextTail.String()
	cleanAssistantText := fullText
	if hasTools {
		cleaned, calls := ParseGeminiWebToolCalls(fullText)
		if len(calls) > 0 {
			parsedCalls = calls
			cleanAssistantText = cleaned
			// Compute whatever leading clean prose wasn't already streamed out.
			if strings.HasPrefix(cleaned, sentText.String()) {
				cleanTail = cleaned[len(sentText.String()):]
			} else {
				cleanTail = ""
			}
		}
	}
	if meta != nil {
		meta.AssistantText = cleanAssistantText
		meta.ToolCalls = parsedCalls
	}
	if hasTools && len(parsedCalls) == 0 && meta != nil && meta.RejectToolRefusal && IsGeminiWebToolAccessRefusal(cleanAssistantText) {
		return &GeminiWebUpstreamError{StatusCode: http.StatusConflict, ErrorCode: GeminiWebErrToolRefusal, Message: "model claimed lack of local tool access instead of emitting tool_call"}
	}
	if !gateReleased && bufferedThought.Len() > 0 {
		if err := emitThought(bufferedThought.String()); err != nil {
			return err
		}
		bufferedThought.Reset()
	}
	if cleanTail != "" {
		if err := emitTextChunk(cleanTail); err != nil {
			return err
		}
	}

	if fullText == "" && lastThought == "" {
		return &GeminiWebUpstreamError{StatusCode: http.StatusBadGateway, Message: "empty stream from Gemini Web"}
	}
	if err := ensureStart(); err != nil {
		return err
	}
	if err := closeThinking(); err != nil {
		return err
	}
	if textOpen {
		textOpen = false
		if err := writeEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": blockIdx}); err != nil {
			return err
		}
		blockIdx++
	}

	stopReason := "end_turn"
	if len(parsedCalls) > 0 {
		stopReason = "tool_use"
		for i, tc := range parsedCalls {
			tcID := fmt.Sprintf("call_gw_%d_%d", time.Now().UnixNano(), i)
			if err := writeEvent("content_block_start", map[string]any{
				"type":  "content_block_start",
				"index": blockIdx,
				"content_block": map[string]any{
					"type":  "tool_use",
					"id":    tcID,
					"name":  tc.Name,
					"input": map[string]any{},
				},
			}); err != nil {
				return err
			}
			argsJSON, _ := json.Marshal(tc.Arguments)
			if err := writeEvent("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": blockIdx,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": string(argsJSON)},
			}); err != nil {
				return err
			}
			if err := writeEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": blockIdx}); err != nil {
				return err
			}
			blockIdx++
		}
	}

	outTokens := max(1, (len(lastThought)+len(fullText))/4)
	if err := writeEvent("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stopReason},
		"usage": map[string]any{"output_tokens": outTokens},
	}); err != nil {
		return err
	}
	return writeEvent("message_stop", map[string]any{"type": "message_stop"})
}

// GeminiWebStreamToAnthropic reads the full StreamGenerate response into an AnthropicResponse
// for unary responses and probes.
func GeminiWebStreamToAnthropic(
	ctx context.Context,
	body io.Reader,
	modelID string,
	thinkingEnabled bool,
	hasTools bool,
	inputTokens int,
) (*AnthropicResponse, error) {
	return GeminiWebStreamToAnthropicWithMeta(ctx, body, modelID, thinkingEnabled, hasTools, inputTokens, nil)
}

// GeminiWebStreamToAnthropicWithMeta decodes the full StreamGenerate response into an
// AnthropicResponse and records stateful continuation metadata in meta if non-nil.
func GeminiWebStreamToAnthropicWithMeta(
	ctx context.Context,
	body io.Reader,
	modelID string,
	thinkingEnabled bool,
	hasTools bool,
	inputTokens int,
	meta *GeminiWebStreamMeta,
) (*AnthropicResponse, error) {
	var (
		parser      auth.GeminiFrameParser
		lastText    string
		lastThought string
	)
	buf := make([]byte, 16*1024)
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		n, readErr := body.Read(buf)
		if n > 0 {
			frames := parser.Feed(string(buf[:n]))
			if readErr == io.EOF {
				frames = append(frames, parser.Flush()...)
			}
			for _, fr := range frames {
				if upErr := checkGeminiWebFrameError(fr); upErr != nil {
					return nil, upErr
				}
				innerStr := auth.JSPBString(fr, 2)
				if innerStr == "" {
					continue
				}
				var partJSON []any
				if json.Unmarshal([]byte(innerStr), &partJSON) != nil {
					continue
				}
				if meta != nil {
					if nextMeta := extractGeminiWebResponseMeta(partJSON); len(nextMeta) > 0 {
						meta.Metadata = nextMeta
					}
				}
				cands, _ := auth.JSPBNested(partJSON, 4).([]any)
				if len(cands) == 0 {
					continue
				}
				rawText, rawThought := extractGeminiWebCandidate(cands[0])
				if rawThought != "" {
					lastThought = rawThought
				}
				if rawText != "" {
					lastText = rawText
				}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}

	if lastText == "" && lastThought == "" {
		return nil, &GeminiWebUpstreamError{StatusCode: http.StatusBadGateway, Message: "empty response from Gemini Web"}
	}

	var blocks []AnthropicContentBlock
	if thinkingEnabled && lastThought != "" {
		blocks = append(blocks, AnthropicContentBlock{Type: "thinking", Thinking: lastThought})
	}
	cleanText := lastText
	stopReason := "end_turn"
	var parsedCalls []gwToolCall
	if hasTools {
		cleaned, calls := ParseGeminiWebToolCalls(lastText)
		if len(calls) > 0 {
			parsedCalls = calls
			cleanText = cleaned
			stopReason = "tool_use"
			if cleanText != "" {
				blocks = append(blocks, AnthropicContentBlock{Type: "text", Text: cleanText})
			}
			for i, tc := range calls {
				blocks = append(blocks, AnthropicContentBlock{
					Type:  "tool_use",
					ID:    fmt.Sprintf("call_gw_%d_%d", time.Now().UnixNano(), i),
					Name:  tc.Name,
					Input: tc.Arguments,
				})
			}
		}
	}
	if len(blocks) == 0 || (stopReason == "end_turn" && cleanText != "") {
		blocks = append(blocks, AnthropicContentBlock{Type: "text", Text: cleanText})
	}
	if meta != nil {
		meta.AssistantText = cleanText
		meta.ToolCalls = parsedCalls
	}
	if hasTools && len(parsedCalls) == 0 && meta != nil && meta.RejectToolRefusal && IsGeminiWebToolAccessRefusal(cleanText) {
		return nil, &GeminiWebUpstreamError{StatusCode: http.StatusConflict, ErrorCode: GeminiWebErrToolRefusal, Message: "model claimed lack of local tool access instead of emitting tool_call"}
	}

	return &AnthropicResponse{
		ID:         fmt.Sprintf("msg_gw_%d", time.Now().UnixNano()),
		Type:       "message",
		Role:       "assistant",
		Model:      modelID,
		Content:    blocks,
		StopReason: stopReason,
		Usage: AnthropicUsage{
			InputTokens:  inputTokens,
			OutputTokens: max(1, (len(lastThought)+len(lastText))/4),
		},
	}, nil
}

func checkGeminiWebFrameError(fr any) error {
	code, ok := auth.JSPBInt(fr, 5, 2, 0, 1, 0)
	if !ok || code == 0 {
		return nil
	}
	switch code {
	case 1037:
		return &GeminiWebUpstreamError{StatusCode: http.StatusTooManyRequests, ErrorCode: code, Message: "usage limit exceeded"}
	case 1060:
		return &GeminiWebUpstreamError{StatusCode: http.StatusTooManyRequests, ErrorCode: code, Message: "temporarily blocked by Google"}
	case 1013:
		return &GeminiWebUpstreamError{StatusCode: http.StatusServiceUnavailable, ErrorCode: code, Message: "temporary Google error 1013"}
	case 1050, 1052:
		return &GeminiWebUpstreamError{StatusCode: http.StatusBadRequest, ErrorCode: code, Message: "model unavailable or invalid header"}
	default:
		return &GeminiWebUpstreamError{StatusCode: http.StatusBadGateway, ErrorCode: code, Message: "upstream generation failed"}
	}
}

func extractGeminiWebCandidate(cand any) (string, string) {
	text := auth.JSPBString(cand, 1, 0)
	if reGWCardContent.MatchString(text) {
		if alt := auth.JSPBString(cand, 22, 0); alt != "" {
			text = alt
		}
	}
	text = reGWArtifact.ReplaceAllString(text, "")
	thoughts := auth.JSPBString(cand, 37, 0, 0)
	return text, thoughts
}

func gwTextDelta(newRaw, lastClean string, isFinal bool) (string, string) {
	newClean := newRaw
	if !isFinal {
		newClean = strings.TrimSuffix(newClean, "\n```")
		newClean = reGWFlickerEsc.ReplaceAllString(newClean, "")
	}
	if strings.HasPrefix(newClean, lastClean) {
		return newClean[len(lastClean):], newClean
	}
	if lastClean == "" {
		return newClean, newClean
	}
	// When Google alters temporary markdown escapes mid-stream (e.g. dropping a backslash),
	// locate the trailing anchor of lastClean inside newClean so already-streamed prose is not duplicated.
	tail := lastClean
	if len(tail) > 96 {
		tail = tail[len(tail)-96:]
	}
	for anchorLen := min(len(tail), 48); anchorLen >= 6; anchorLen-- {
		anchor := tail[len(tail)-anchorLen:]
		if idx := strings.LastIndex(newClean, anchor); idx >= 0 {
			return newClean[idx+anchorLen:], newClean
		}
	}
	return newClean, newClean
}

type gwToolCall struct {
	Name      string
	Arguments map[string]any
}

// ParseGeminiWebToolCalls extracts `<tool_call>{...}</tool_call>` blocks (including arrays
// and alias arg keys like args/parameters/input or stringified JSON args) and repairs
// trailing bare JSON tool calls or unescaped Windows backslashes inside JSON strings.
func ParseGeminiWebToolCalls(text string) (string, []gwToolCall) {
	var calls []gwToolCall
	matches := reGWToolTag.FindAllStringSubmatch(text, -1)
	for _, m := range matches {
		calls = append(calls, parseManyToolJSON(m[1])...)
	}
	cleaned := strings.TrimSpace(reGWToolTag.ReplaceAllString(text, ""))
	if len(calls) > 0 {
		return cleaned, calls
	}

	// Fallback 1: unclosed `<tool_call>{...}` at EOF if model omitted closing tag.
	if openIdx := strings.Index(text, "<tool_call>"); openIdx >= 0 {
		rest := text[openIdx+len("<tool_call>"):]
		if parsed := parseManyToolJSON(rest); len(parsed) > 0 {
			return strings.TrimSpace(text[:openIdx]), parsed
		}
	}

	// Fallback 2: trailing bare or markdown-fenced JSON tool object `{"name":"...","arguments":{...}}`.
	trimmed := strings.TrimSpace(text)
	fenceCleaned := trimmed
	if strings.HasSuffix(fenceCleaned, "```") {
		fenceCleaned = strings.TrimSpace(strings.TrimSuffix(fenceCleaned, "```"))
	}
	if strings.HasSuffix(fenceCleaned, "}") {
		if idx := strings.LastIndex(fenceCleaned, `{"name"`); idx >= 0 {
			if parsed := parseManyToolJSON(fenceCleaned[idx:]); len(parsed) > 0 {
				prefix := strings.TrimSpace(fenceCleaned[:idx])
				prefix = strings.TrimSpace(strings.TrimSuffix(prefix, "```json"))
				prefix = strings.TrimSpace(strings.TrimSuffix(prefix, "```"))
				return prefix, parsed
			}
		}
	}
	return text, nil
}

func parseManyToolJSON(raw string) []gwToolCall {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	extractArgs := func(m map[string]any) map[string]any {
		for _, k := range []string{"arguments", "args", "parameters", "input"} {
			v, exists := m[k]
			if !exists || v == nil {
				continue
			}
			if mm, ok := v.(map[string]any); ok {
				return mm
			}
			if str, ok := v.(string); ok {
				var parsed map[string]any
				if json.Unmarshal([]byte(str), &parsed) == nil && parsed != nil {
					return parsed
				}
			}
		}
		return map[string]any{}
	}
	tryParse := func(in string) []gwToolCall {
		if strings.HasPrefix(in, "[") {
			var arr []map[string]any
			if json.Unmarshal([]byte(in), &arr) != nil {
				return nil
			}
			var out []gwToolCall
			for _, item := range arr {
				name, _ := item["name"].(string)
				if strings.TrimSpace(name) != "" {
					out = append(out, gwToolCall{Name: strings.TrimSpace(name), Arguments: extractArgs(item)})
				}
			}
			return out
		}
		var obj map[string]any
		if json.Unmarshal([]byte(in), &obj) == nil {
			name, _ := obj["name"].(string)
			if strings.TrimSpace(name) != "" {
				return []gwToolCall{{Name: strings.TrimSpace(name), Arguments: extractArgs(obj)}}
			}
		}
		return nil
	}
	if calls := tryParse(s); len(calls) > 0 {
		return calls
	}
	repaired := reGWBareWinEsc.ReplaceAllString(s, `\\$1`)
	return tryParse(repaired)
}

func splitSafeToolPrefix(buf string) (safe string, hold string) {
	if buf == "" {
		return "", ""
	}
	for _, marker := range []string{"<tool_call", `{"name"`, "```json\n{\"name\""} {
		if idx := strings.LastIndex(buf, marker); idx >= 0 {
			return buf[:idx], buf[idx:]
		}
	}
	for l := min(len(buf), 16); l > 0; l-- {
		tail := buf[len(buf)-l:]
		if strings.HasPrefix("<tool_call>", tail) || strings.HasPrefix(`{"name"`, tail) || strings.HasPrefix("```json\n{\"name\"", tail) {
			return buf[:len(buf)-l], tail
		}
	}
	return buf, ""
}

func newGWRandomUUID() string {
	return strings.ToUpper(fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		time.Now().UnixNano()&0xffffffff,
		uint16(time.Now().UnixNano()>>16),
		0x4000|uint16(time.Now().UnixNano()&0x0fff),
		0x8000|uint16(time.Now().UnixNano()&0x3fff),
		uint64(time.Now().UnixNano()&0xffffffffffff),
	))
}

func sha256HexString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// extractGeminiWebResponseMeta extracts temporary-chat context tokens (`partJSON[25]`) and/or
// conversation IDs (`partJSON[1]` = [cid, rid, rcid]) from a StreamGenerate frame payload.
func extractGeminiWebResponseMeta(partJSON []any) []any {
	ctxStr := auth.JSPBString(partJSON, 25)
	cid := auth.JSPBString(partJSON, 1, 0)
	rid := auth.JSPBString(partJSON, 1, 1)
	var rcid string
	if cands, ok := auth.JSPBNested(partJSON, 4).([]any); ok && len(cands) > 0 {
		rcid = auth.JSPBString(cands[0], 0)
	}
	if ctxStr == "" && cid == "" && rid == "" {
		return nil
	}
	return []any{cid, rid, rcid, nil, nil, nil, nil, nil, nil, ctxStr}
}

// GeminiWebPrefixEntry stores server-side Gemini Web conversation continuation metadata
// keyed by (accountID, modelID, canonical prefix SHA-256).
type GeminiWebPrefixEntry struct {
	Metadata     []any
	PrefixTokens int
	ExpiresAt    time.Time
}

var (
	gwPrefixCacheMu sync.RWMutex
	gwPrefixCache   = make(map[string]GeminiWebPrefixEntry)
)

const gwPrefixCacheTTL = 25 * time.Minute

func gwPrefixCacheKey(accountID, modelID, prefixKey string) string {
	return accountID + "|" + modelID + "|" + prefixKey
}

// LookupGeminiWebPrefix returns cached server-side continuation metadata if still valid.
func LookupGeminiWebPrefix(accountID, modelID, prefixKey string) (GeminiWebPrefixEntry, bool) {
	if accountID == "" || modelID == "" || prefixKey == "" {
		return GeminiWebPrefixEntry{}, false
	}
	now := time.Now()
	gwPrefixCacheMu.RLock()
	entry, ok := gwPrefixCache[gwPrefixCacheKey(accountID, modelID, prefixKey)]
	gwPrefixCacheMu.RUnlock()
	if !ok || !now.Before(entry.ExpiresAt) || len(entry.Metadata) == 0 {
		return GeminiWebPrefixEntry{}, false
	}
	return entry, true
}

// DeleteGeminiWebPrefix evicts an entry after an upstream continuation error.
func DeleteGeminiWebPrefix(accountID, modelID, prefixKey string) {
	if accountID == "" || modelID == "" || prefixKey == "" {
		return
	}
	gwPrefixCacheMu.Lock()
	delete(gwPrefixCache, gwPrefixCacheKey(accountID, modelID, prefixKey))
	gwPrefixCacheMu.Unlock()
}

// StoreGeminiWebPrefix saves continuation metadata for the next turn's extended prefix.
func StoreGeminiWebPrefix(accountID, modelID string, prep GeminiWebPreparedRequest, meta *GeminiWebStreamMeta) {
	if accountID == "" || modelID == "" || meta == nil || len(meta.Metadata) == 0 || prep.TranscriptBase == "" {
		return
	}
	var turnParts []string
	if strings.TrimSpace(meta.AssistantText) != "" {
		turnParts = append(turnParts, meta.AssistantText)
	}
	for _, tc := range meta.ToolCalls {
		argsJSON, _ := json.Marshal(tc.Arguments)
		turnParts = append(turnParts, fmt.Sprintf("<tool_call>\n{\"name\":%q,\"arguments\":%s}\n</tool_call>", tc.Name, string(argsJSON)))
	}
	if len(turnParts) == 0 {
		return
	}
	nextRaw := compactOldToolSections(prep.TranscriptBase + "\n\n[Assistant]\n" + strings.Join(turnParts, "\n"))
	nextKey := sha256HexString(nextRaw)
	nextTokens := max(1, len(nextRaw)/4)

	now := time.Now()
	gwPrefixCacheMu.Lock()
	if len(gwPrefixCache) > 512 {
		for k, v := range gwPrefixCache {
			if now.After(v.ExpiresAt) {
				delete(gwPrefixCache, k)
			}
		}
		if len(gwPrefixCache) > 512 {
			clear(gwPrefixCache)
		}
	}
	gwPrefixCache[gwPrefixCacheKey(accountID, modelID, nextKey)] = GeminiWebPrefixEntry{
		Metadata:     append([]any(nil), meta.Metadata...),
		PrefixTokens: nextTokens,
		ExpiresAt:    now.Add(gwPrefixCacheTTL),
	}
	gwPrefixCacheMu.Unlock()
}

// IsGeminiWebRefusal reports whether a reply returned HTTP 200 but contains a generic
// Google capability/experiment refusal rather than answering the probe.
func IsGeminiWebRefusal(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return true
	}
	for _, phrase := range []string{
		"i'm unable to help with that",
		"i am unable to help with that",
		"i can't help with that",
		"i cannot help with that",
		"as a language model",
		"unable to assist with that",
		"not supported on this model",
		"this experiment is not available",
		"seem to be encountering an error",
		"encountered an error doing what you asked",
		"tôi chỉ là một mô hình ngôn ngữ",
		"nằm ngoài khả năng tôi được lập trình",
		"không thể trợ giúp",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// IsGeminiWebToolAccessRefusal detects responses where Gemini Web falsely claims it cannot
// access local files/IDE tools instead of emitting a host-bridged <tool_call>.
func IsGeminiWebToolAccessRefusal(text string) bool {
	head := strings.TrimSpace(text)
	if head == "" {
		return false
	}
	if len(head) > 360 {
		head = head[:360]
	}
	lower := strings.ToLower(head)
	for _, phrase := range []string{
		"i don't have access to your local",
		"i do not have access to your local",
		"i don't have access to local",
		"i do not have access to local",
		"i don't have direct access to",
		"i do not have direct access to",
		"don't have access to the `",
		"do not have access to the `",
		"cannot access your local",
		"cannot access local",
		"can't access your local",
		"can't access local",
		"unable to access your local",
		"unable to access local",
		"cannot read file",
		"can't read file",
		"don't have access to file",
		"do not have access to file",
		"tôi không có quyền truy cập",
		"không thể truy cập trực tiếp",
		"không có quyền truy cập trực tiếp",
		"không thể đọc trực tiếp",
		"công cụ đọc file cục bộ",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	if (strings.Contains(lower, "cannot access") || strings.Contains(lower, "can't access") ||
		strings.Contains(lower, "don't have access") || strings.Contains(lower, "do not have access") ||
		strings.Contains(lower, "cannot read") || strings.Contains(lower, "can't read")) &&
		(strings.Contains(lower, "directly") || strings.Contains(lower, "filesystem") || strings.Contains(lower, "local") || strings.Contains(lower, "paste")) {
		return true
	}
	return false
}

// Unused import guard for errors if expanded later.
var _ = errors.New

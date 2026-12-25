package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTextToolsInstructionsStayFirst(t *testing.T) {
	req := OpenAIRequest{
		Tools: []OpenAITool{{Function: OpenAIFunction{Name: "read_file", Parameters: map[string]any{
			"required":   []string{"path"},
			"properties": map[string]any{"path": map[string]any{"type": "string"}},
		}}}},
		Messages: []OpenAIMessage{{Role: "system", Content: "original instructions"}, {Role: "user", Content: "read it"}},
	}
	bridge := PrepareTextTools(&req, &GeminiRequest{}, []string{"read_file"})
	if bridge.ProtectedSystemBytes() != len(bridge.instruction) || bridge.ProtectedSystemBytes() == 0 {
		t.Fatalf("unexpected protected instruction length: %d", bridge.ProtectedSystemBytes())
	}
	if len(req.Messages) != 2 || req.Messages[0].Role != "system" {
		t.Fatalf("unexpected messages after text-tool preparation: %+v", req.Messages)
	}
	got, _ := req.Messages[0].Content.(string)
	if !strings.HasPrefix(got, "Answer normally or request one tool") || !strings.Contains(got, "\n\noriginal instructions") {
		t.Fatalf("tool instructions were not prepended: %+v", req.Messages)
	}
}

func TestTextToolsDecodeValidCall(t *testing.T) {
	req := OpenAIRequest{Tools: []OpenAITool{{Function: OpenAIFunction{Name: "read_file", Parameters: map[string]any{
		"required":   []string{"path"},
		"properties": map[string]any{"path": map[string]any{"type": "string"}},
	}}}}, Messages: []OpenAIMessage{{Role: "user", Content: "read it"}}}
	b := PrepareTextTools(&req, &GeminiRequest{}, []string{"read_file"})
	b.marker = "token"
	m := &OpenAIRespMsg{Content: `{"call":"token","name":"read_file","arguments":{"path":"README.md"}}`}
	if err := b.Decode(&OpenAIResponse{Choices: []OpenAIChoice{{FinishReason: "stop", Message: m}}}); err != nil {
		t.Fatalf("Decode valid call: %v", err)
	}
	if len(m.ToolCalls) != 1 || m.ToolCalls[0].Function.Name != "read_file" || m.ToolCalls[0].Function.Arguments != `{"path":"README.md"}` {
		t.Fatalf("unexpected tool call: %+v", m.ToolCalls)
	}
}

func TestTextToolsWildcardNestedSchemaAndCodeFence(t *testing.T) {
	req := OpenAIRequest{
		Tools: []OpenAITool{
			{Function: OpenAIFunction{Name: "read_file", Description: "Read a file.", Parameters: map[string]any{
				"required":   []any{"path"},
				"properties": map[string]any{"path": map[string]any{"type": "STRING"}},
			}}},
			{Function: OpenAIFunction{Name: "write_file", Description: "Write a file.", Parameters: map[string]any{
				"required": []any{"path", "edit"},
				"properties": map[string]any{
					"path": map[string]any{"type": "string"},
					"edit": map[string]any{"type": "object", "required": []any{"content"}, "properties": map[string]any{"content": map[string]any{"type": "string"}, "append": map[string]any{"type": "boolean"}}},
				},
			}}},
		},
		Messages: []OpenAIMessage{{Role: "user", Content: "write it"}},
	}
	b := PrepareTextTools(&req, &GeminiRequest{}, []string{"*"})
	b.marker = "token"
	if !strings.Contains(b.instruction, "- write_file(") || !strings.Contains(b.instruction, "edit:{append:boolean,content:string}") {
		t.Fatalf("compact nested tool schema missing: %s", b.instruction)
	}
	m := &OpenAIRespMsg{Content: "```json\n{\"call\":\"token\",\"name\":\"write_file\",\"arguments\":{\"path\":\"a.txt\",\"edit\":{\"content\":\"hello\",\"append\":false}}}\n```"}
	if err := b.Decode(&OpenAIResponse{Choices: []OpenAIChoice{{FinishReason: "stop", Message: m}}}); err != nil {
		t.Fatalf("Decode nested fenced call: %v", err)
	}
	if len(m.ToolCalls) != 1 || m.ToolCalls[0].Function.Name != "write_file" {
		t.Fatalf("unexpected nested tool call: %+v", m.ToolCalls)
	}
}

func TestTextToolsRepairsWindowsCommandJSON(t *testing.T) {
	req := OpenAIRequest{Tools: []OpenAITool{{Function: OpenAIFunction{Name: "run_command", Parameters: map[string]any{
		"required": []string{"CommandLine"},
		"properties": map[string]any{
			"CommandLine":       map[string]any{"type": "string"},
			"WaitMsBeforeAsync": map[string]any{"type": "number"},
			"toolSummary":       map[string]any{"type": "string"},
		},
	}}}}, Messages: []OpenAIMessage{{Role: "user", Content: "list downloads"}}}
	b := PrepareTextTools(&req, &GeminiRequest{}, []string{"*"})
	b.marker = "token"
	m := &OpenAIRespMsg{Content: `{"call":"token","name":"run_command","arguments":{"CommandLine":"Get-ChildItem -Path "$env:USERPROFILE\.gemini\antigravity\brain" -Recurse; Get-ChildItem 'C:\Users\new\hoang\Downloads'","WaitMsBeforeAsync":5000,"toolSummary":"Tìm ảnh"}}`}
	if err := b.Decode(&OpenAIResponse{Choices: []OpenAIChoice{{FinishReason: "stop", Message: m}}}); err != nil {
		t.Fatalf("Decode repaired Windows command: %v", err)
	}
	if len(m.ToolCalls) != 1 {
		t.Fatalf("missing repaired tool call: %+v", m)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(m.ToolCalls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("unmarshal repaired arguments: %v", err)
	}
	want := `Get-ChildItem -Path "$env:USERPROFILE\.gemini\antigravity\brain" -Recurse; Get-ChildItem 'C:\Users\new\hoang\Downloads'`
	if args["CommandLine"] != want {
		t.Fatalf("unexpected command:\nwant %q\ngot  %q", want, args["CommandLine"])
	}
}

func TestTextToolsValidJSONEscapesStayUnchanged(t *testing.T) {
	req := OpenAIRequest{Tools: []OpenAITool{{Function: OpenAIFunction{Name: "write_file", Parameters: map[string]any{
		"required":   []string{"content"},
		"properties": map[string]any{"content": map[string]any{"type": "string"}},
	}}}}, Messages: []OpenAIMessage{{Role: "user", Content: "write it"}}}
	b := PrepareTextTools(&req, &GeminiRequest{}, []string{"*"})
	b.marker = "token"
	m := &OpenAIRespMsg{Content: `{"call":"token","name":"write_file","arguments":{"content":"line1\nline2"}}`}
	if err := b.Decode(&OpenAIResponse{Choices: []OpenAIChoice{{FinishReason: "stop", Message: m}}}); err != nil {
		t.Fatalf("Decode valid escaped content: %v", err)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(m.ToolCalls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("unmarshal valid arguments: %v", err)
	}
	if args["content"] != "line1\nline2" {
		t.Fatalf("valid JSON escape was corrupted: %q", args["content"])
	}
}

func TestTextToolsHumanReadableToolHistory(t *testing.T) {
	req := OpenAIRequest{
		Tools: []OpenAITool{{Function: OpenAIFunction{Name: "run_command", Parameters: map[string]any{"properties": map[string]any{}}}}},
		Messages: []OpenAIMessage{
			{Role: "assistant", ToolCalls: []OpenAIToolCall{{ID: "call_1", Function: OpenAIFunctionCall{Name: "run_command", Arguments: `{"CommandLine":"hostname"}`}}}},
			{Role: "tool", Name: "run_command", ToolCallID: "call_1", Content: "Command output: TALYA"},
			{Role: "user", Content: "summarize it"},
		},
	}
	PrepareTextTools(&req, &GeminiRequest{}, []string{"*"})
	assistantHistory, _ := req.Messages[1].Content.(string)
	toolHistory, _ := req.Messages[2].Content.(string)
	if !strings.Contains(assistantHistory, "Historical assistant tool request") || !strings.Contains(assistantHistory, "tool_call_id: call_1") || !strings.Contains(toolHistory, "Historical tool result from run_command") || !strings.Contains(toolHistory, "tool_call_id: call_1") || !strings.Contains(toolHistory, "Command output: TALYA") {
		t.Fatalf("tool history not human-readable: %+v", req.Messages)
	}
	if strings.Contains(toolHistory, `"role":"tool"`) {
		t.Fatalf("tool history still uses nested transport JSON: %s", toolHistory)
	}
}

func TestTextToolsRestrictions(t *testing.T) {
	for _, tc := range []struct {
		text   string
		reject bool
	}{
		{`Example: {"call":"token","name":"read","arguments":{}}`, false},
		{`{"call":"old","name":"read","arguments":{}}`, false},
		{`{"call":"token","name":"shell","arguments":{}}`, true},
		{`{"call":"token","name":"read","arguments":{}}`, true},
		{`{"call":"token","name":"read","arguments":{"path":42}}`, true},
	} {
		req := OpenAIRequest{Tools: []OpenAITool{{Function: OpenAIFunction{Name: "read", Parameters: map[string]any{"required": []string{"path"}, "properties": map[string]any{"path": map[string]any{"type": "string"}}}}}, {Function: OpenAIFunction{Name: "shell"}}}, Messages: []OpenAIMessage{{Role: "tool", Content: "result"}}}
		b := PrepareTextTools(&req, &GeminiRequest{}, []string{"read"})
		b.marker = "token"
		if req.Messages[1].Role != "user" {
			t.Fatal("tool result not converted")
		}
		m := &OpenAIRespMsg{Content: tc.text}
		err := b.Decode(&OpenAIResponse{Choices: []OpenAIChoice{{FinishReason: "stop", Message: m}}})
		if (err != nil) != tc.reject || len(m.ToolCalls) != 0 {
			t.Errorf("%s: %v", tc.text, err)
		}
	}
}

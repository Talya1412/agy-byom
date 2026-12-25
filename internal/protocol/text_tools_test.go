package protocol

import (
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

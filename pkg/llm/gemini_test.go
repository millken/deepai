package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/millken/deepai/pkg/models"
	"google.golang.org/genai"
)

func TestNewGeminiProvider_NoAPIKey(t *testing.T) {
	if _, err := NewGeminiProvider("", "", nil); err == nil {
		t.Fatal("expected error for missing api key")
	}
}

func TestNewProvider_GeminiKind(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "test-key")
	p := NewProvider("gemini")
	if _, ok := p.(*GeminiProvider); !ok {
		t.Fatalf("NewProvider(gemini) = %T, want *GeminiProvider", p)
	}
}

func TestMapThinkingLevel(t *testing.T) {
	tests := []struct {
		effort string
		want   genai.ThinkingLevel
	}{
		{"low", genai.ThinkingLevelLow},
		{"medium", genai.ThinkingLevelMedium},
		{"high", genai.ThinkingLevelHigh},
		{"minimal", genai.ThinkingLevelMinimal},
		{"HIGH", genai.ThinkingLevelHigh}, // case-insensitive
		{"disabled", ""},                  // "off" semantics: no ThinkingConfig
		{"", ""},
		{"bogus", ""},
	}
	for _, tt := range tests {
		if got := mapThinkingLevel(tt.effort); got != tt.want {
			t.Errorf("mapThinkingLevel(%q) = %q, want %q", tt.effort, got, tt.want)
		}
	}
}

func TestBuildConfig_Gemini(t *testing.T) {
	p := &GeminiProvider{}
	maxTok := 4096
	temp := 0.7
	req := ChatRequest{
		Model:           "gemini-3-pro",
		MaxTokens:       &maxTok,
		Temperature:     &temp,
		SystemPrompt:    "be terse",
		ReasoningEffort: "high",
		Tools:           []models.Tool{{Name: "bash", Description: "run", InputSchema: map[string]any{"type": "object", "properties": map[string]any{}}}},
	}
	cfg := p.buildConfig(req)
	if cfg.MaxOutputTokens != 4096 {
		t.Errorf("MaxOutputTokens = %d, want 4096", cfg.MaxOutputTokens)
	}
	if cfg.Temperature == nil || *cfg.Temperature != 0.7 {
		t.Errorf("Temperature = %v, want 0.7", cfg.Temperature)
	}
	if cfg.SystemInstruction == nil || len(cfg.SystemInstruction.Parts) != 1 || cfg.SystemInstruction.Parts[0].Text != "be terse" {
		t.Errorf("SystemInstruction = %+v, want one text part", cfg.SystemInstruction)
	}
	if cfg.ThinkingConfig == nil || cfg.ThinkingConfig.ThinkingLevel != genai.ThinkingLevelHigh {
		t.Errorf("ThinkingConfig = %+v, want ThinkingLevelHigh", cfg.ThinkingConfig)
	}
	if cfg.AutomaticContinuation == nil || *cfg.AutomaticContinuation {
		t.Error("AutomaticContinuation must be explicitly false: SDK auto-continuation swallows MAX_TOKENS")
	}
	if len(cfg.Tools) != 1 || len(cfg.Tools[0].FunctionDeclarations) != 1 {
		t.Errorf("Tools = %+v, want one function declaration", cfg.Tools)
	}
}

// The 2.5 generation (setup.go's defaults) only accepts thinkingBudget — a
// thinkingLevel request 400s — so effort must map to a budget there.
func TestBuildConfig_Gemini25ThinkingBudget(t *testing.T) {
	p := &GeminiProvider{}
	tests := []struct {
		effort string
		budget int32
	}{
		{"minimal", 1024},
		{"low", 1024},
		{"medium", 8192},
		{"high", 24576},
	}
	for _, tt := range tests {
		cfg := p.buildConfig(ChatRequest{Model: "gemini-2.5-pro", ReasoningEffort: tt.effort})
		if cfg.ThinkingConfig == nil || cfg.ThinkingConfig.ThinkingBudget == nil || *cfg.ThinkingConfig.ThinkingBudget != tt.budget {
			t.Errorf("buildConfig(gemini-2.5-pro, %q) = %+v, want budget %d", tt.effort, cfg.ThinkingConfig, tt.budget)
		}
		if cfg.ThinkingConfig != nil && cfg.ThinkingConfig.ThinkingLevel != "" {
			t.Errorf("2.5 must not set ThinkingLevel (API rejects it), got %q", cfg.ThinkingConfig.ThinkingLevel)
		}
	}
	cfg := p.buildConfig(ChatRequest{Model: "gemini-2.5-flash", ReasoningEffort: "high"})
	if cfg.ThinkingConfig == nil || cfg.ThinkingConfig.ThinkingBudget == nil {
		t.Errorf("gemini-2.5-flash must also map to budget, got %+v", cfg.ThinkingConfig)
	}
}

// 2.5 counts thinking tokens INSIDE maxOutputTokens, and the agent sends
// DefaultMaxOutputTokens (16384) on every request. The clamp must split the
// cap rather than pin the budget just under it: 15360 of thinking would
// leave 1024 for the visible answer — tighter than the 8192 floor the
// default was raised from, reintroducing mid-JSON truncation of large
// tool-call arguments. Half of 16384 (8192) still satisfies
// thinkingBudget < maxOutputTokens.
func TestBuildConfig_Gemini25ThinkingBudgetClamped(t *testing.T) {
	p := &GeminiProvider{}
	maxTok := 16384
	cfg := p.buildConfig(ChatRequest{Model: "gemini-2.5-pro", ReasoningEffort: "high", MaxTokens: &maxTok})
	if cfg.ThinkingConfig == nil || cfg.ThinkingConfig.ThinkingBudget == nil || *cfg.ThinkingConfig.ThinkingBudget != 16384/2 {
		t.Errorf("high effort must clamp to half the cap (8192), got %+v", cfg.ThinkingConfig)
	}
	// Budgets already at or below half the cap are untouched.
	cfg = p.buildConfig(ChatRequest{Model: "gemini-2.5-pro", ReasoningEffort: "medium", MaxTokens: &maxTok})
	if cfg.ThinkingConfig == nil || *cfg.ThinkingConfig.ThinkingBudget != 8192 {
		t.Errorf("medium budget must not be clamped, got %+v", cfg.ThinkingConfig)
	}
	// A maxTokens too small for the 128-token budget minimum falls back to
	// dynamic thinking rather than sending an invalid budget.
	tiny := 200
	cfg = p.buildConfig(ChatRequest{Model: "gemini-2.5-pro", ReasoningEffort: "high", MaxTokens: &tiny})
	if cfg.ThinkingConfig != nil {
		t.Errorf("tiny maxTokens must drop ThinkingConfig entirely, got %+v", cfg.ThinkingConfig)
	}
	// Half-split scales down with the cap.
	tight := 4096
	cfg = p.buildConfig(ChatRequest{Model: "gemini-2.5-pro", ReasoningEffort: "high", MaxTokens: &tight})
	if cfg.ThinkingConfig == nil || *cfg.ThinkingConfig.ThinkingBudget != 4096/2 {
		t.Errorf("tight maxTokens must clamp to half the cap, got %+v", cfg.ThinkingConfig)
	}
}

func TestBuildConfig_GeminiDefaults(t *testing.T) {
	p := &GeminiProvider{}
	cfg := p.buildConfig(ChatRequest{})
	if cfg.Temperature != nil {
		t.Error("Temperature should be unset when not requested")
	}
	if cfg.ThinkingConfig != nil {
		t.Error("ThinkingConfig should be unset for empty effort")
	}
	if cfg.SystemInstruction != nil {
		t.Error("SystemInstruction should be unset for empty prompt")
	}
	if cfg.AutomaticContinuation == nil || *cfg.AutomaticContinuation {
		t.Error("AutomaticContinuation must be explicitly false even with no other fields")
	}
}

func TestMapMessagesToGemini_ToolResultMerged(t *testing.T) {
	msgs := []models.Message{
		{Role: models.RoleAI, ToolCalls: []models.ToolCall{{ID: "call_1", Name: "bash"}}},
		{Role: models.RoleTool, Content: "result text", ToolResult: &models.ToolResult{
			CallID: "call_1", ToolName: "bash", Status: models.CallStatusCompleted,
		}},
		{Role: models.RoleHuman, Content: "hint after tool"},
	}
	contents, err := mapMessagesToGemini(msgs)
	if err != nil {
		t.Fatalf("mapMessagesToGemini: %v", err)
	}
	if len(contents) != 2 {
		t.Fatalf("len(contents) = %d, want 2 (model + merged user)", len(contents))
	}
	if contents[0].Role != genai.RoleModel {
		t.Errorf("contents[0].Role = %q, want model", contents[0].Role)
	}
	merged := contents[1]
	if merged.Role != genai.RoleUser {
		t.Errorf("contents[1].Role = %q, want user", merged.Role)
	}
	if len(merged.Parts) != 2 {
		t.Fatalf("len(merged.Parts) = %d, want 2 (functionResponse + text)", len(merged.Parts))
	}
	fr := merged.Parts[0].FunctionResponse
	if fr == nil {
		t.Fatal("first merged part must be a FunctionResponse")
	}
	if fr.ID != "call_1" || fr.Name != "bash" {
		t.Errorf("FunctionResponse = id %q name %q, want call_1/bash", fr.ID, fr.Name)
	}
	if out, _ := fr.Response["output"].(string); out != "result text" {
		t.Errorf("FunctionResponse output = %v, want result text", fr.Response)
	}
	if merged.Parts[1].Text != "hint after tool" {
		t.Errorf("merged.Parts[1].Text = %q, want trailing hint", merged.Parts[1].Text)
	}
}

func TestMapMessagesToGemini_FailedToolResultUsesErrorKey(t *testing.T) {
	msgs := []models.Message{
		{Role: models.RoleTool, Content: "boom", ToolResult: &models.ToolResult{
			CallID: "call_2", ToolName: "grep", Status: models.CallStatusFailed,
		}},
	}
	contents, err := mapMessagesToGemini(msgs)
	if err != nil {
		t.Fatalf("mapMessagesToGemini: %v", err)
	}
	fr := contents[0].Parts[0].FunctionResponse
	if fr == nil {
		t.Fatal("expected FunctionResponse part")
	}
	if _, ok := fr.Response["error"]; !ok {
		t.Errorf("failed result must key payload as error, got %v", fr.Response)
	}
	if _, ok := fr.Response["output"]; ok {
		t.Error("failed result must not use the output key")
	}
}

func TestMapMessagesToGemini_Images(t *testing.T) {
	imgB64 := base64.StdEncoding.EncodeToString([]byte("fakepng"))
	msgs := []models.Message{{
		Role:    models.RoleHuman,
		Content: "look",
		Images:  []models.MessageImage{{MimeType: "image/png", Base64: imgB64}},
	}}
	contents, err := mapMessagesToGemini(msgs)
	if err != nil {
		t.Fatalf("mapMessagesToGemini: %v", err)
	}
	if len(contents) != 1 || len(contents[0].Parts) != 2 {
		t.Fatalf("want 1 content with 2 parts, got %d/%d", len(contents), len(contents[0].Parts))
	}
	if contents[0].Parts[0].Text != "look" {
		t.Errorf("first part should be text, got %+v", contents[0].Parts[0])
	}
	blob := contents[0].Parts[1].InlineData
	if blob == nil || blob.MIMEType != "image/png" || string(blob.Data) != "fakepng" {
		t.Errorf("image part = %+v, want decoded inline png", blob)
	}
}

func TestMapMessagesToGemini_UndecodableImageFails(t *testing.T) {
	msgs := []models.Message{{
		Role:   models.RoleHuman,
		Images: []models.MessageImage{{MimeType: "image/png", Base64: "!!not base64!!"}},
	}}
	_, err := mapMessagesToGemini(msgs)
	if err == nil {
		t.Fatal("undecodable image must fail the request, not be silently dropped")
	}
}

func TestMapMessagesToGemini_AssistantWithToolCalls(t *testing.T) {
	msgs := []models.Message{{
		Role:      models.RoleAI,
		ToolCalls: []models.ToolCall{{ID: "c1", Name: "bash", Arguments: map[string]any{"cmd": "ls"}}},
	}}
	contents, err := mapMessagesToGemini(msgs)
	if err != nil {
		t.Fatalf("mapMessagesToGemini: %v", err)
	}
	if len(contents) != 1 || contents[0].Role != genai.RoleModel {
		t.Fatalf("want single model content, got %d", len(contents))
	}
	fc := contents[0].Parts[0].FunctionCall
	if fc == nil || fc.ID != "c1" || fc.Name != "bash" || fc.Args["cmd"] != "ls" {
		t.Errorf("FunctionCall = %+v, want c1/bash/ls", fc)
	}
}

func TestMapMessagesToGemini_NilArgumentsEmptyMap(t *testing.T) {
	msgs := []models.Message{{
		Role:      models.RoleAI,
		ToolCalls: []models.ToolCall{{ID: "c1", Name: "noop"}},
	}}
	contents, err := mapMessagesToGemini(msgs)
	if err != nil {
		t.Fatalf("mapMessagesToGemini: %v", err)
	}
	fc := contents[0].Parts[0].FunctionCall
	if fc.Args == nil {
		t.Error("nil Arguments must become an empty map (wire never marshals null args)")
	}
}

func TestMapMessagesToGemini_EmptyAssistantPlaceholder(t *testing.T) {
	contents, err := mapMessagesToGemini([]models.Message{{Role: models.RoleAI}})
	if err != nil {
		t.Fatalf("mapMessagesToGemini: %v", err)
	}
	parts := contents[0].Parts
	if len(parts) != 1 || parts[0].Text != "(no response text)" {
		t.Errorf("empty assistant must carry placeholder, got %+v", parts)
	}
}

func TestMapToolsToGemini(t *testing.T) {
	tools := []models.Tool{{
		Name:        "grep",
		Description: "search files",
		InputSchema: map[string]any{
			"type":     "object",
			"required": []any{"pattern"},
			"properties": map[string]any{
				"pattern": map[string]any{"type": "string", "description": "regex"},
				"glob":    map[string]any{"type": "string", "enum": []any{"*.go", "*.md"}},
				"limit":   map[string]any{"type": "integer"},
				"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
		},
	}}
	got := mapToolsToGemini(tools)
	if len(got) != 1 || len(got[0].FunctionDeclarations) != 1 {
		t.Fatalf("want one tool with one declaration, got %+v", got)
	}
	d := got[0].FunctionDeclarations[0]
	if d.Name != "grep" || d.Description != "search files" {
		t.Errorf("declaration = %q/%q", d.Name, d.Description)
	}
	s := d.Parameters
	if s.Type != genai.TypeObject {
		t.Errorf("root type = %q, want OBJECT", s.Type)
	}
	if len(s.Required) != 1 || s.Required[0] != "pattern" {
		t.Errorf("required = %v", s.Required)
	}
	pat := s.Properties["pattern"]
	if pat.Type != genai.TypeString || pat.Description != "regex" {
		t.Errorf("pattern prop = %+v", pat)
	}
	if glob := s.Properties["glob"]; len(glob.Enum) != 2 {
		t.Errorf("glob enum = %v", glob.Enum)
	}
	if s.Properties["limit"].Type != genai.TypeInteger {
		t.Errorf("limit type = %q, want INTEGER", s.Properties["limit"].Type)
	}
	if arr := s.Properties["tags"]; arr.Type != genai.TypeArray || arr.Items.Type != genai.TypeString {
		t.Errorf("tags prop = %+v, want ARRAY of STRING", arr)
	}
}

func TestIsRetryableGeminiStreamErr(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"400 not retryable", genai.APIError{Code: 400, Message: "bad"}, false},
		{"429 retryable", genai.APIError{Code: 429, Message: "quota"}, true},
		{"500 retryable", genai.APIError{Code: 500, Message: "oops"}, true},
		{"503 retryable", genai.APIError{Code: 503, Message: "unavailable"}, true},
		{"wrapped 429 retryable", fmt.Errorf("doRequest: error sending request: %w", genai.APIError{Code: 429}), true},
		{"transient text", fmt.Errorf("connection reset by peer"), true},
		{"context cancelled not retryable", context.Canceled, false},
	}
	for _, tt := range tests {
		if got := isRetryableGeminiStreamErr(tt.err); got != tt.want {
			t.Errorf("%s: isRetryableGeminiStreamErr = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestIsGeminiThinkingError(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{genai.APIError{Code: 400, Message: "thinking_level is not supported"}, true},
		{genai.APIError{Code: 400, Message: "Invalid value for thinking budget"}, true},
		{genai.APIError{Code: 400, Message: "unsupported field thinkingConfig"}, true},
		{genai.APIError{Code: 400, Message: "api key not valid"}, false},
		{nil, false},
	}
	for _, tt := range tests {
		if got := isGeminiThinkingError(tt.err); got != tt.want {
			t.Errorf("isGeminiThinkingError(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

// --- wire tests over httptest ---

// newGeminiTestProvider wires a GeminiProvider to a replaying httptest server.
func newGeminiTestProvider(t *testing.T, handler http.HandlerFunc) *GeminiProvider {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	p, err := NewGeminiProvider("test-key", server.URL, nil)
	if err != nil {
		t.Fatalf("NewGeminiProvider: %v", err)
	}
	return p
}

// geminiFrame marshals one GenerateContentResponse payload as an SSE data frame.
func geminiFrame(t *testing.T, w http.ResponseWriter, payload map[string]any) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Errorf("marshal frame: %v", err)
		return
	}
	fmt.Fprintf(w, "data: %s\n\n", data)
}

func drainChunks(ch <-chan StreamChunk) []StreamChunk {
	var out []StreamChunk
	for {
		select {
		case c := <-ch:
			out = append(out, c)
		default:
			return out
		}
	}
}

func geminiTextFrame(text, finish string) map[string]any {
	return map[string]any{
		"candidates": []any{map[string]any{
			"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": text}}},
			"finishReason": finish,
		}},
	}
}

func TestGeminiChat_TextAndUsage(t *testing.T) {
	var gotAuth, gotPath string
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("x-goog-api-key")
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"candidates": [{"content": {"role": "model", "parts": [{"text": "hello world"}]}, "finishReason": "STOP"}],
			"usageMetadata": {"promptTokenCount": 10, "candidatesTokenCount": 5, "totalTokenCount": 15},
			"modelVersion": "gemini-2.5-pro-001"
		}`)
	})
	resp, err := p.Chat(context.Background(), ChatRequest{
		Model:    "gemini-2.5-pro",
		Messages: []models.Message{{Role: models.RoleHuman, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if gotAuth != "test-key" {
		t.Errorf("api key header = %q", gotAuth)
	}
	if gotPath != "/v1/models/gemini-2.5-pro:generateContent" {
		t.Errorf("path = %q", gotPath)
	}
	if resp.Message.Content != "hello world" {
		t.Errorf("content = %q", resp.Message.Content)
	}
	if resp.Model != "gemini-2.5-pro-001" {
		t.Errorf("model = %q, want server-reported version", resp.Model)
	}
	if resp.Usage.InputTokens != 10 || resp.Usage.OutputTokens != 5 || resp.Usage.TotalTokens != 15 {
		t.Errorf("usage = %+v", resp.Usage)
	}
	if resp.Stop != "stop" {
		t.Errorf("stop = %q, want lowercased stop", resp.Stop)
	}
}

func TestGeminiChat_ToolCall(t *testing.T) {
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"candidates": [{"content": {"role": "model", "parts": [
				{"functionCall": {"id": "call_9", "name": "bash", "args": {"cmd": "ls"}}}
			]}, "finishReason": "STOP"}]
		}`)
	})
	resp, err := p.Chat(context.Background(), ChatRequest{
		Model:    "gemini-2.5-pro",
		Messages: []models.Message{{Role: models.RoleHuman, Content: "run ls"}},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if len(resp.Message.ToolCalls) != 1 {
		t.Fatalf("toolCalls = %d, want 1", len(resp.Message.ToolCalls))
	}
	tc := resp.Message.ToolCalls[0]
	if tc.ID != "call_9" || tc.Name != "bash" || tc.Arguments["cmd"] != "ls" {
		t.Errorf("toolCall = %+v", tc)
	}
}

func TestGeminiConsumeStream_TextDeltas(t *testing.T) {
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models/gemini-2.5-pro:streamGenerateContent" {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		geminiFrame(t, w, geminiTextFrame("hel", ""))
		geminiFrame(t, w, geminiTextFrame("lo", ""))
		last := geminiTextFrame("", "STOP")
		last["usageMetadata"] = map[string]any{"promptTokenCount": 3, "candidatesTokenCount": 2, "totalTokenCount": 5}
		geminiFrame(t, w, last)
	})
	ch := make(chan StreamChunk, 128)
	retry, strip := p.consumeStream(context.Background(), ch, "gemini-2.5-pro", nil, &genai.GenerateContentConfig{}, true)
	if retry || strip {
		t.Fatalf("retry=%v strip=%v, want false/false", retry, strip)
	}
	chunks := drainChunks(ch)
	var text string
	var doneChunk *StreamChunk
	for i := range chunks {
		if chunks[i].Done {
			doneChunk = &chunks[i]
		}
		text += chunks[i].Delta
	}
	if text != "hello" {
		t.Errorf("streamed text = %q, want hello", text)
	}
	if doneChunk == nil {
		t.Fatal("no Done chunk")
	}
	if doneChunk.Message == nil || doneChunk.Message.Content != "hello" {
		t.Errorf("final message = %+v", doneChunk.Message)
	}
	if doneChunk.Stop != "stop" {
		t.Errorf("stop = %q, want lowercased stop", doneChunk.Stop)
	}
	if doneChunk.Usage == nil || doneChunk.Usage.InputTokens != 3 {
		t.Errorf("usage = %+v", doneChunk.Usage)
	}
}

func TestGeminiConsumeStream_ThoughtSendsProgressNotDelta(t *testing.T) {
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		thought := map[string]any{
			"candidates": []any{map[string]any{
				"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": "pondering...", "thought": true}}},
			}},
		}
		geminiFrame(t, w, thought)
		geminiFrame(t, w, geminiTextFrame("answer", "STOP"))
	})
	ch := make(chan StreamChunk, 128)
	p.consumeStream(context.Background(), ch, "gemini-2.5-pro", nil, &genai.GenerateContentConfig{}, true)
	chunks := drainChunks(ch)
	var progress, textChunks int
	for _, c := range chunks {
		if c.Progress {
			progress++
			if c.Delta != "" {
				t.Error("Progress chunk must carry no payload")
			}
		}
		if c.Delta != "" {
			textChunks++
		}
	}
	if progress != 1 {
		t.Errorf("progress chunks = %d, want 1", progress)
	}
	if textChunks != 1 {
		t.Errorf("text chunks = %d, want 1 (thought text must not be a Delta)", textChunks)
	}
}

func TestGeminiConsumeStream_FunctionCallWithIDEmitted(t *testing.T) {
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		frame := map[string]any{
			"candidates": []any{map[string]any{
				"content": map[string]any{"role": "model", "parts": []any{map[string]any{
					"functionCall": map[string]any{"id": "call_1", "name": "bash", "args": map[string]any{"cmd": "ls"}},
				}}},
			}},
		}
		geminiFrame(t, w, frame)
		geminiFrame(t, w, geminiTextFrame("", "STOP"))
	})
	ch := make(chan StreamChunk, 128)
	p.consumeStream(context.Background(), ch, "gemini-2.5-pro", nil, &genai.GenerateContentConfig{}, true)
	chunks := drainChunks(ch)
	var intermediate int
	for _, c := range chunks {
		if !c.Done && len(c.ToolCalls) == 1 {
			intermediate++
		}
	}
	if intermediate != 1 {
		t.Errorf("intermediate tool-call chunks = %d, want 1", intermediate)
	}
}

// TestGeminiConsumeStream_FunctionCallEmptyIDNotDuplicated pins the empty-ID
// contract: with no ID the intermediate emission is a Progress-only chunk and
// the Done chunk is the call's single carrier, because downstream
// merge-by-ID cannot dedup empty IDs (agent would execute the call twice).
func TestGeminiConsumeStream_FunctionCallEmptyIDNotDuplicated(t *testing.T) {
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		frame := map[string]any{
			"candidates": []any{map[string]any{
				"content": map[string]any{"role": "model", "parts": []any{map[string]any{
					"functionCall": map[string]any{"name": "bash", "args": map[string]any{"cmd": "ls"}},
				}}},
			}},
		}
		geminiFrame(t, w, frame)
		geminiFrame(t, w, geminiTextFrame("", "STOP"))
	})
	ch := make(chan StreamChunk, 128)
	p.consumeStream(context.Background(), ch, "gemini-2.5-pro", nil, &genai.GenerateContentConfig{}, true)
	chunks := drainChunks(ch)
	var toolCallChunks int
	for _, c := range chunks {
		if len(c.ToolCalls) > 0 {
			toolCallChunks++
		}
	}
	if toolCallChunks != 1 {
		t.Errorf("chunks carrying tool calls = %d, want exactly 1 (the Done chunk)", toolCallChunks)
	}
}

func TestGeminiConsumeStream_MaxTokensStopLowercased(t *testing.T) {
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		geminiFrame(t, w, geminiTextFrame("partial", "MAX_TOKENS"))
	})
	ch := make(chan StreamChunk, 128)
	p.consumeStream(context.Background(), ch, "gemini-2.5-pro", nil, &genai.GenerateContentConfig{}, true)
	chunks := drainChunks(ch)
	if len(chunks) == 0 || !chunks[len(chunks)-1].Done {
		t.Fatal("no Done chunk")
	}
	if got := chunks[len(chunks)-1].Stop; got != "max_tokens" {
		t.Errorf("stop = %q, want max_tokens (agent matches openai-style)", got)
	}
}

func TestGeminiConsumeStream_RetriesOn500(t *testing.T) {
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"error": {"code": 500, "message": "internal", "status": "INTERNAL"}}`)
	})
	ch := make(chan StreamChunk, 128)
	// Production Stream disables the client-level SDK retry per-request; a
	// direct consumeStream test must do the same, or the 500 below is retried
	// in HTTP with multi-second backoff before this provider's own loop ever
	// sees it.
	cfg := &genai.GenerateContentConfig{HTTPOptions: &genai.HTTPOptions{
		RetryOptions: &genai.HTTPRetryOptions{Attempts: genai.Ptr(int32(1))},
	}}
	retry, strip := p.consumeStream(context.Background(), ch, "gemini-2.5-pro", nil, cfg, true)
	if !retry || strip {
		t.Fatalf("retry=%v strip=%v, want true/false for 500 before any emission", retry, strip)
	}
}

func TestGeminiConsumeStream_ThinkingErrorSignalsStrip(t *testing.T) {
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error": {"code": 400, "message": "Field thinking_level is not supported for this model", "status": "INVALID_ARGUMENT"}}`)
	})
	ch := make(chan StreamChunk, 128)
	cfg := &genai.GenerateContentConfig{ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelHigh}}
	retry, strip := p.consumeStream(context.Background(), ch, "gemini-2.5-pro", nil, cfg, true)
	if !retry || !strip {
		t.Fatalf("retry=%v strip=%v, want true/true for thinking 400", retry, strip)
	}
}

func TestGeminiConsumeStream_NonRetryable400SurfacesError(t *testing.T) {
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error": {"code": 401, "message": "API key not valid", "status": "UNAUTHENTICATED"}}`)
	})
	ch := make(chan StreamChunk, 128)
	retry, _ := p.consumeStream(context.Background(), ch, "gemini-2.5-pro", nil, &genai.GenerateContentConfig{}, true)
	if retry {
		t.Fatal("401 must not be retried")
	}
	chunks := drainChunks(ch)
	if len(chunks) != 1 || chunks[0].Err == nil || !chunks[0].Done {
		t.Fatalf("want single Done chunk with Err, got %+v", chunks)
	}
}

func TestGeminiStream_EndToEnd(t *testing.T) {
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		geminiFrame(t, w, geminiTextFrame("hi", "STOP"))
	})
	ch, err := p.Stream(context.Background(), ChatRequest{
		Model:    "gemini-2.5-pro",
		Messages: []models.Message{{Role: models.RoleHuman, Content: "hello"}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	var text string
	var done bool
	for chunk := range ch {
		if chunk.Err != nil {
			t.Fatalf("chunk err: %v", chunk.Err)
		}
		if chunk.Done {
			done = true
		}
		text += chunk.Delta
	}
	if !done {
		t.Error("stream never completed")
	}
	if text != "hi" {
		t.Errorf("text = %q, want hi", text)
	}
}

func TestGeminiChat_ThinkingErrorRetriesWithoutConfig(t *testing.T) {
	var calls int
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error": {"code": 400, "message": "thinking_level not supported", "status": "INVALID_ARGUMENT"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"candidates": [{"content": {"role": "model", "parts": [{"text": "ok"}]}, "finishReason": "STOP"}]}`)
	})
	resp, err := p.Chat(context.Background(), ChatRequest{
		Model:           "gemini-2.0-flash",
		ReasoningEffort: "high",
		Messages:        []models.Message{{Role: models.RoleHuman, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if calls != 2 {
		t.Errorf("calls = %d, want 2 (stripped ThinkingConfig retry)", calls)
	}
	if resp.Message.Content != "ok" {
		t.Errorf("content = %q", resp.Message.Content)
	}
}

// --- thought signature (must be echoed back or the next tool turn 400s) ---

func TestMapMessagesToGemini_ThoughtSignatureEchoed(t *testing.T) {
	msgs := []models.Message{{
		Role: models.RoleAI,
		ToolCalls: []models.ToolCall{{
			ID: "c1", Name: "bash", Arguments: map[string]any{"cmd": "ls"},
			ThoughtSignature: []byte("opaque-sig"),
		}},
	}}
	contents, err := mapMessagesToGemini(msgs)
	if err != nil {
		t.Fatalf("mapMessagesToGemini: %v", err)
	}
	if got := string(contents[0].Parts[0].ThoughtSignature); got != "opaque-sig" {
		t.Errorf("ThoughtSignature = %q, want opaque-sig echoed verbatim", got)
	}
}

func TestGeminiConsumeStream_ThoughtSignatureCaptured(t *testing.T) {
	sig := base64.StdEncoding.EncodeToString([]byte("sig-bytes"))
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		frame := map[string]any{
			"candidates": []any{map[string]any{
				"content": map[string]any{"role": "model", "parts": []any{map[string]any{
					"functionCall":     map[string]any{"id": "call_1", "name": "bash", "args": map[string]any{"cmd": "ls"}},
					"thoughtSignature": sig,
				}}},
			}},
		}
		geminiFrame(t, w, frame)
		geminiFrame(t, w, geminiTextFrame("", "STOP"))
	})
	ch := make(chan StreamChunk, 128)
	p.consumeStream(context.Background(), ch, "gemini-2.5-pro", nil, &genai.GenerateContentConfig{}, true)
	var gotSig string
	for _, c := range drainChunks(ch) {
		for _, tc := range c.ToolCalls {
			if string(tc.ThoughtSignature) != "" {
				gotSig = string(tc.ThoughtSignature)
			}
		}
	}
	if gotSig != "sig-bytes" {
		t.Errorf("ThoughtSignature = %q, want sig-bytes captured from wire", gotSig)
	}
}

func TestGeminiChat_ThoughtSignatureCaptured(t *testing.T) {
	sig := base64.StdEncoding.EncodeToString([]byte("chat-sig"))
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"candidates": [{"content": {"role": "model", "parts": [{"functionCall": {"id": "c1", "name": "bash", "args": {"cmd": "ls"}}, "thoughtSignature": %q}]}, "finishReason": "STOP"}]}`, sig)
	})
	resp, err := p.Chat(context.Background(), ChatRequest{
		Model:    "gemini-2.5-pro",
		Messages: []models.Message{{Role: models.RoleHuman, Content: "run ls"}},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if got := string(resp.Message.ToolCalls[0].ThoughtSignature); got != "chat-sig" {
		t.Errorf("ThoughtSignature = %q, want chat-sig", got)
	}
}

// TestGeminiChat_EchoesThoughtSignatureOnWire pins the exact hop the review
// called missing: the tool-round REQUEST carrying the prior assistant
// function call must include its thoughtSignature on the wire (the API 400s
// the turn otherwise). The signed call arrives as stored history, mirroring
// what the agent persists after capturing a signed function call.
func TestGeminiChat_EchoesThoughtSignatureOnWire(t *testing.T) {
	wantSig := base64.StdEncoding.EncodeToString([]byte("wire-sig"))
	var gotSig string
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		var payload struct {
			Contents []struct {
				Role  string `json:"role"`
				Parts []struct {
					ThoughtSignature string `json:"thoughtSignature"`
				} `json:"parts"`
			} `json:"contents"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		for _, c := range payload.Contents {
			if c.Role == "model" {
				for _, part := range c.Parts {
					if part.ThoughtSignature != "" {
						gotSig = part.ThoughtSignature
					}
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"candidates": [{"content": {"role": "model", "parts": [{"text": "done"}]}, "finishReason": "STOP"}]}`)
	})
	_, err := p.Chat(context.Background(), ChatRequest{
		Model: "gemini-2.5-pro",
		Messages: []models.Message{
			{Role: models.RoleHuman, Content: "run ls"},
			{Role: models.RoleAI, ToolCalls: []models.ToolCall{{
				ID: "c1", Name: "bash", Arguments: map[string]any{"cmd": "ls"},
				ThoughtSignature: []byte("wire-sig"),
			}}},
			{Role: models.RoleTool, Content: "ok", ToolResult: &models.ToolResult{
				CallID: "c1", ToolName: "bash", Status: models.CallStatusCompleted,
			}},
		},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if gotSig != wantSig {
		t.Errorf("wire thoughtSignature = %q, want %q — signature must survive onto the tool-round request", gotSig, wantSig)
	}
}

// --- safety / prompt blocking must surface as errors, not empty success ---

func TestGeminiConsumeStream_PromptBlockedSurfacesError(t *testing.T) {
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		geminiFrame(t, w, map[string]any{
			"promptFeedback": map[string]any{"blockReason": "SAFETY"},
		})
	})
	ch := make(chan StreamChunk, 128)
	retry, _ := p.consumeStream(context.Background(), ch, "gemini-2.5-pro", nil, &genai.GenerateContentConfig{}, true)
	if retry {
		t.Fatal("prompt block must not be retried")
	}
	chunks := drainChunks(ch)
	if len(chunks) != 1 || chunks[0].Err == nil || !chunks[0].Done {
		t.Fatalf("want single Done chunk with Err, got %+v", chunks)
	}
}

func TestGeminiConsumeStream_SafetyStopNoOutputIsError(t *testing.T) {
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		geminiFrame(t, w, geminiTextFrame("", "SAFETY"))
	})
	ch := make(chan StreamChunk, 128)
	p.consumeStream(context.Background(), ch, "gemini-2.5-pro", nil, &genai.GenerateContentConfig{}, true)
	chunks := drainChunks(ch)
	if len(chunks) != 1 || chunks[0].Err == nil {
		t.Fatalf("safety stop with no output must be an error, got %+v", chunks)
	}
}

func TestGeminiConsumeStream_SafetyStopWithPartialOutputIsDone(t *testing.T) {
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		geminiFrame(t, w, geminiTextFrame("partial answer", "SAFETY"))
	})
	ch := make(chan StreamChunk, 128)
	p.consumeStream(context.Background(), ch, "gemini-2.5-pro", nil, &genai.GenerateContentConfig{}, true)
	chunks := drainChunks(ch)
	last := chunks[len(chunks)-1]
	if last.Err != nil || !last.Done || last.Stop != "safety" {
		t.Fatalf("partial output + SAFETY must stay a normal Done with Stop set, got %+v", last)
	}
	if last.Message == nil || last.Message.Content != "partial answer" {
		t.Errorf("partial content must be preserved, got %+v", last.Message)
	}
}

func TestGeminiChat_PromptBlockedError(t *testing.T) {
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"promptFeedback": {"blockReason": "PROHIBITED_CONTENT"}}`)
	})
	_, err := p.Chat(context.Background(), ChatRequest{
		Model:    "gemini-2.5-pro",
		Messages: []models.Message{{Role: models.RoleHuman, Content: "hi"}},
	})
	if err == nil {
		t.Fatal("prompt block must be an error, not an empty success")
	}
}

func TestGeminiChat_NoCandidatesError(t *testing.T) {
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{}`)
	})
	_, err := p.Chat(context.Background(), ChatRequest{
		Model:    "gemini-2.5-pro",
		Messages: []models.Message{{Role: models.RoleHuman, Content: "hi"}},
	})
	if err == nil {
		t.Fatal("candidate-less response must be an error, not an empty success")
	}
}

func TestGeminiChat_SafetyBlockedNoOutputError(t *testing.T) {
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"candidates": [{"content": {"role": "model", "parts": []}, "finishReason": "SAFETY"}]}`)
	})
	_, err := p.Chat(context.Background(), ChatRequest{
		Model:    "gemini-2.5-pro",
		Messages: []models.Message{{Role: models.RoleHuman, Content: "hi"}},
	})
	if err == nil {
		t.Fatal("safety block with no output must be an error")
	}
}

// --- Chat retries transient failures via the client-level SDK retry ---

func TestGeminiChat_RetriesOn429(t *testing.T) {
	var calls atomic.Int32
	p := newGeminiTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error": {"code": 429, "message": "quota exceeded", "status": "RESOURCE_EXHAUSTED"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"candidates": [{"content": {"role": "model", "parts": [{"text": "ok"}]}, "finishReason": "STOP"}]}`)
	})
	resp, err := p.Chat(context.Background(), ChatRequest{
		Model:    "gemini-2.5-pro",
		Messages: []models.Message{{Role: models.RoleHuman, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Chat: %v (calls=%d)", err, calls.Load())
	}
	if got := calls.Load(); got < 2 {
		t.Fatalf("calls = %d, want >= 2 (SDK retry on 429)", got)
	}
	if resp.Message.Content != "ok" {
		t.Errorf("content = %q", resp.Message.Content)
	}
}

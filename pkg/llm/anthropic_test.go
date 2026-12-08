package llm

import (
	"errors"
	"net/http"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/millken/deepai/pkg/models"
)

func TestMapMessagesToAnthropic_SystemSkipped(t *testing.T) {
	msgs := []models.Message{
		{Role: models.RoleSystem, Content: "system prompt"},
		{Role: models.RoleHuman, Content: "hello"},
	}
	result := mapMessagesToAnthropic(msgs)
	if len(result) != 1 {
		t.Fatalf("expected 1 message, got %d", len(result))
	}
	if result[0].Role != anthropic.MessageParamRoleUser {
		t.Errorf("expected user role, got %s", result[0].Role)
	}
}

func TestMapMessagesToAnthropic_ToolResultMerged(t *testing.T) {
	msgs := []models.Message{
		{Role: models.RoleHuman, Content: "do it"},
		{Role: models.RoleAI, ToolCalls: []models.ToolCall{{ID: "c1", Name: "read_file"}}, Content: ""},
		{Role: models.RoleTool, Content: "file content", ToolResult: &models.ToolResult{CallID: "c1", ToolName: "read_file"}},
	}
	result := mapMessagesToAnthropic(msgs)
	// Expect: user("do it"), assistant(tool_use), user(tool_result)
	if len(result) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(result))
	}
	if result[0].Role != anthropic.MessageParamRoleUser {
		t.Errorf("msg[0]: expected user, got %s", result[0].Role)
	}
	if result[1].Role != anthropic.MessageParamRoleAssistant {
		t.Errorf("msg[1]: expected assistant, got %s", result[1].Role)
	}
	if result[2].Role != anthropic.MessageParamRoleUser {
		t.Errorf("msg[2]: expected user (tool_result), got %s", result[2].Role)
	}
	// Check tool_result block has OfToolResult set.
	hasToolResult := false
	for _, block := range result[2].Content {
		if block.OfToolResult != nil {
			hasToolResult = true
			if block.OfToolResult.ToolUseID != "c1" {
				t.Errorf("tool_use_id: got %q, want %q", block.OfToolResult.ToolUseID, "c1")
			}
		}
	}
	if !hasToolResult {
		t.Error("expected tool_result block in user message")
	}
}

func TestMapMessagesToAnthropic_ConsecutiveToolResults(t *testing.T) {
	msgs := []models.Message{
		{Role: models.RoleAI, ToolCalls: []models.ToolCall{{ID: "c1", Name: "a"}, {ID: "c2", Name: "b"}}, Content: ""},
		{Role: models.RoleTool, Content: "r1", ToolResult: &models.ToolResult{CallID: "c1", ToolName: "a"}},
		{Role: models.RoleTool, Content: "r2", ToolResult: &models.ToolResult{CallID: "c2", ToolName: "b"}},
	}
	result := mapMessagesToAnthropic(msgs)
	// Two consecutive tool results should be merged into one user message.
	mergedCount := 0
	for _, m := range result {
		if m.Role == anthropic.MessageParamRoleUser {
			mergedCount++
			if len(m.Content) != 2 {
				t.Errorf("expected 2 content blocks in merged user message, got %d", len(m.Content))
			}
		}
	}
	if mergedCount != 1 {
		t.Errorf("expected 1 merged user message, got %d", mergedCount)
	}
}

// TestMapMessagesToAnthropic_TrailingHumanHintMergesIntoToolResultUser
// pins the M1-7 fix: a RoleHuman breaker-hint message immediately following
// tool results must merge into the SAME user message as the tool_result
// blocks (appended after them), not start a new user message. A trailing
// standalone user message after tool_result blocks leaves a tool_use id
// without an immediately-following tool_result, which the Anthropic API
// rejects.
func TestMapMessagesToAnthropic_TrailingHumanHintMergesIntoToolResultUser(t *testing.T) {
	msgs := []models.Message{
		{Role: models.RoleAI, ToolCalls: []models.ToolCall{{ID: "c1", Name: "a"}, {ID: "c2", Name: "b"}}, Content: ""},
		{Role: models.RoleTool, Content: "r1", ToolResult: &models.ToolResult{CallID: "c1", ToolName: "a"}},
		{Role: models.RoleTool, Content: "r2", ToolResult: &models.ToolResult{CallID: "c2", ToolName: "b"}},
		{Role: models.RoleHuman, Content: "hint"},
	}
	result := mapMessagesToAnthropic(msgs)
	if len(result) != 2 {
		t.Fatalf("expected 2 messages ([assistant, user]), got %d", len(result))
	}
	if result[0].Role != anthropic.MessageParamRoleAssistant {
		t.Errorf("msg[0]: expected assistant, got %s", result[0].Role)
	}
	if result[1].Role != anthropic.MessageParamRoleUser {
		t.Errorf("msg[1]: expected user, got %s", result[1].Role)
	}
	blocks := result[1].Content
	if len(blocks) != 3 {
		t.Fatalf("expected 3 content blocks in merged user message, got %d", len(blocks))
	}
	if blocks[0].OfToolResult == nil {
		t.Errorf("block[0]: expected tool_result, got %+v", blocks[0])
	}
	if blocks[1].OfToolResult == nil {
		t.Errorf("block[1]: expected tool_result, got %+v", blocks[1])
	}
	if blocks[2].OfText == nil {
		t.Errorf("block[2]: expected text (the human hint), got %+v", blocks[2])
	}
}

// TestMapMessagesToAnthropic_TrailingHumanHintWithImagesMergesIntoToolResultUser
// covers the images variant of the same M1-7 fix: a RoleHuman message that
// carries Images (e.g. a vision-tool hint) must ALSO merge into the same
// user message as preceding tool_result blocks — image and text blocks
// appended after the tool_result blocks, tool_result-first ordering
// preserved.
func TestMapMessagesToAnthropic_TrailingHumanHintWithImagesMergesIntoToolResultUser(t *testing.T) {
	msgs := []models.Message{
		{Role: models.RoleAI, ToolCalls: []models.ToolCall{{ID: "c1", Name: "a"}, {ID: "c2", Name: "b"}}, Content: ""},
		{Role: models.RoleTool, Content: "r1", ToolResult: &models.ToolResult{CallID: "c1", ToolName: "a"}},
		{Role: models.RoleTool, Content: "r2", ToolResult: &models.ToolResult{CallID: "c2", ToolName: "b"}},
		{
			Role:    models.RoleHuman,
			Content: "hint",
			Images:  []models.MessageImage{{MimeType: "image/png", Base64: "AAAA"}},
		},
	}
	result := mapMessagesToAnthropic(msgs)
	if len(result) != 2 {
		t.Fatalf("expected 2 messages ([assistant, user]), got %d", len(result))
	}
	if result[0].Role != anthropic.MessageParamRoleAssistant {
		t.Errorf("msg[0]: expected assistant, got %s", result[0].Role)
	}
	if result[1].Role != anthropic.MessageParamRoleUser {
		t.Errorf("msg[1]: expected user, got %s", result[1].Role)
	}
	blocks := result[1].Content
	if len(blocks) != 4 {
		t.Fatalf("expected 4 content blocks in merged user message ([tool_result, tool_result, image, text]), got %d", len(blocks))
	}
	if blocks[0].OfToolResult == nil {
		t.Errorf("block[0]: expected tool_result, got %+v", blocks[0])
	}
	if blocks[1].OfToolResult == nil {
		t.Errorf("block[1]: expected tool_result, got %+v", blocks[1])
	}
	if blocks[2].OfImage == nil {
		t.Errorf("block[2]: expected image, got %+v", blocks[2])
	}
	if blocks[3].OfText == nil {
		t.Errorf("block[3]: expected text (the human hint), got %+v", blocks[3])
	}
}

func TestMapMessagesToAnthropic_AssistantWithToolCalls(t *testing.T) {
	msgs := []models.Message{
		{Role: models.RoleAI, ToolCalls: []models.ToolCall{
			{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "/test.go"}},
		}, Content: ""},
	}
	result := mapMessagesToAnthropic(msgs)
	if len(result) != 1 {
		t.Fatalf("expected 1 message, got %d", len(result))
	}
	m := result[0]
	if m.Role != anthropic.MessageParamRoleAssistant {
		t.Errorf("expected assistant, got %s", m.Role)
	}
	hasToolUse := false
	for _, block := range m.Content {
		if block.OfToolUse != nil {
			hasToolUse = true
			if block.OfToolUse.Name != "read_file" {
				t.Errorf("tool name: got %q, want %q", block.OfToolUse.Name, "read_file")
			}
			if block.OfToolUse.ID != "c1" {
				t.Errorf("tool id: got %q, want %q", block.OfToolUse.ID, "c1")
			}
		}
	}
	if !hasToolUse {
		t.Error("expected tool_use block in assistant message")
	}
}

func TestMapMessagesToAnthropic_EmptyContent(t *testing.T) {
	msgs := []models.Message{
		{Role: models.RoleHuman, Content: ""},
		{Role: models.RoleTool, Content: "", ToolResult: &models.ToolResult{CallID: "c1", ToolName: "t"}},
	}
	result := mapMessagesToAnthropic(msgs)
	for _, m := range result {
		for _, block := range m.Content {
			if block.OfText != nil && block.OfText.Text == "" {
				t.Error("text block should not be empty")
			}
			if block.OfToolResult != nil {
				for _, c := range block.OfToolResult.Content {
					if c.OfText != nil && c.OfText.Text == "" {
						t.Error("tool result text should not be empty")
					}
				}
			}
		}
	}
}

func TestIsRetryableAnthropicStreamErr(t *testing.T) {
	tests := []struct {
		statusCode int
		want       bool
	}{
		{429, true},
		{529, true},
		{500, true},
		{502, true},
		{503, true},
		{400, false},
		{401, false},
		{403, false},
		{404, false},
	}
	for _, tt := range tests {
		err := &anthropic.Error{StatusCode: tt.statusCode}
		got := isRetryableAnthropicStreamErr(err)
		if got != tt.want {
			t.Errorf("statusCode %d: got %v, want %v", tt.statusCode, got, tt.want)
		}
	}
	// Non-API error should not be retryable.
	if isRetryableAnthropicStreamErr(errors.New("generic")) {
		t.Error("generic error should not be retryable")
	}
}

func TestMapToolsToAnthropic(t *testing.T) {
	tools := []models.Tool{
		{Name: "read_file", Description: "Read a file", InputSchema: map[string]any{"type": "object"}},
	}
	result := mapToolsToAnthropic(tools)
	if len(result) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(result))
	}
	if result[0].OfTool == nil {
		t.Fatal("expected OfTool to be set")
	}
	if result[0].OfTool.Name != "read_file" {
		t.Errorf("tool name: got %q", result[0].OfTool.Name)
	}
}

func TestNewAnthropicProvider_NoAPIKey(t *testing.T) {
	_, err := NewAnthropicProvider("", "", &http.Client{})
	if err == nil {
		t.Error("expected error for empty API key")
	}
}

func TestBuildParams_TemperatureSuppressedForNoSamplingModels(t *testing.T) {
	p := &AnthropicProvider{}
	temp := 0.2

	for _, model := range []string{
		"claude-opus-4-7", "claude-opus-4-8", "claude-opus-4-8-20260101",
		"claude-opus-5", "claude-opus-6", "claude-sonnet-5",
		"claude-fable-5", "claude-mythos-5",
	} {
		params := p.buildParams(ChatRequest{Model: model, Temperature: &temp})
		if params.Temperature.Valid() {
			t.Errorf("%s: temperature should be suppressed, got sent", model)
		}
	}

	for _, model := range []string{
		"claude-opus-4-6", "claude-sonnet-4-6", "claude-haiku-4-5",
		"glm-5.3", "claude-opus-4-1-20250805",
	} {
		params := p.buildParams(ChatRequest{Model: model, Temperature: &temp})
		if !params.Temperature.Valid() {
			t.Errorf("%s: temperature should be sent", model)
		}
	}
}

func TestBuildParams_ThinkingBudgetsAndMaxTokensClamping(t *testing.T) {
	p := &AnthropicProvider{}

	// Unpinned MaxTokens (nil): each enabled tier gets its full budget plus
	// defaultAnthropicMaxTokens (8192) headroom so budget_tokens < max_tokens.
	unpinned := []struct {
		effort     string
		wantBudget int64
		wantMax    int64
		wantOff    bool
		wantOmit   bool
	}{
		{effort: "", wantMax: 8192, wantOmit: true},
		{effort: "default", wantMax: 8192, wantOmit: true},
		{effort: "auto", wantMax: 8192, wantOmit: true},
		{effort: "disabled", wantMax: 8192, wantOff: true},
		{effort: "off", wantMax: 8192, wantOff: true},
		{effort: "minimal", wantBudget: 1024, wantMax: 1024 + 8192},
		{effort: "low", wantBudget: 2048, wantMax: 2048 + 8192},
		{effort: "medium", wantBudget: 8192, wantMax: 8192 + 8192},
		{effort: "high", wantBudget: 24576, wantMax: 24576 + 8192},
	}
	for _, tt := range unpinned {
		params := p.buildParams(ChatRequest{Model: "glm-5.4", ReasoningEffort: tt.effort})
		if params.MaxTokens != tt.wantMax {
			t.Errorf("unpinned effort=%q: MaxTokens=%d, want %d", tt.effort, params.MaxTokens, tt.wantMax)
		}
		switch {
		case tt.wantOmit:
			if params.Thinking.OfEnabled != nil || params.Thinking.OfDisabled != nil || params.Thinking.OfAdaptive != nil {
				t.Errorf("unpinned effort=%q: expected Thinking omitted, got %+v", tt.effort, params.Thinking)
			}
		case tt.wantOff:
			if params.Thinking.OfDisabled == nil {
				t.Errorf("unpinned effort=%q: expected OfDisabled, got %+v", tt.effort, params.Thinking)
			}
		default:
			if params.Thinking.OfEnabled == nil || params.Thinking.OfEnabled.BudgetTokens != tt.wantBudget {
				t.Errorf("unpinned effort=%q: budget=%+v, want %d", tt.effort, params.Thinking.OfEnabled, tt.wantBudget)
			}
			if params.Thinking.OfEnabled != nil && params.Thinking.OfEnabled.BudgetTokens >= params.MaxTokens {
				t.Errorf("unpinned effort=%q: budget %d must be < MaxTokens %d", tt.effort, params.Thinking.OfEnabled.BudgetTokens, params.MaxTokens)
			}
		}
	}

	adaptiveParams := p.buildParams(ChatRequest{Model: "claude-opus-4-7", ReasoningEffort: "adaptive"})
	if adaptiveParams.Thinking.OfAdaptive == nil {
		t.Errorf("effort=adaptive: expected OfAdaptive, got %+v", adaptiveParams.Thinking)
	}

	// Pinned MaxTokens: honored as ceiling, clamping budget to maxTokens/2 so
	// visible output/tool-call JSON keeps >=50% headroom; drops Thinking if <1024.
	pinned := []struct {
		effort     string
		maxTok     int
		wantBudget int64
		wantOmit   bool
	}{
		{effort: "low", maxTok: 16384, wantBudget: 2048},
		{effort: "medium", maxTok: 16384, wantBudget: 8192},
		{effort: "high", maxTok: 16384, wantBudget: 8192},
		{effort: "high", maxTok: 65536, wantBudget: 24576},
		{effort: "medium", maxTok: 4096, wantBudget: 2048},
		{effort: "high", maxTok: 2048, wantBudget: 1024},
		{effort: "high", maxTok: 2047, wantOmit: true},
		{effort: "low", maxTok: 512, wantOmit: true},
	}
	for _, tt := range pinned {
		maxCopy := tt.maxTok
		params := p.buildParams(ChatRequest{Model: "claude-sonnet-4-6", ReasoningEffort: tt.effort, MaxTokens: &maxCopy})
		if params.MaxTokens != int64(tt.maxTok) {
			t.Errorf("pinned effort=%q max=%d: MaxTokens=%d, want %d", tt.effort, tt.maxTok, params.MaxTokens, tt.maxTok)
		}
		if tt.wantOmit {
			if params.Thinking.OfEnabled != nil {
				t.Errorf("pinned effort=%q max=%d: expected Thinking omitted below 1024 floor, got %+v", tt.effort, tt.maxTok, params.Thinking.OfEnabled)
			}
			continue
		}
		if params.Thinking.OfEnabled == nil || params.Thinking.OfEnabled.BudgetTokens != tt.wantBudget {
			t.Errorf("pinned effort=%q max=%d: budget=%+v, want %d", tt.effort, tt.maxTok, params.Thinking.OfEnabled, tt.wantBudget)
		}
	}
}

func TestBuildParams_TemperatureSuppressedWhenThinkingActive(t *testing.T) {
	p := &AnthropicProvider{}
	temp := 0.2

	for _, effort := range []string{"low", "medium", "high", "adaptive"} {
		params := p.buildParams(ChatRequest{Model: "claude-sonnet-4-6", ReasoningEffort: effort, Temperature: &temp})
		if params.Temperature.Valid() {
			t.Errorf("effort=%q: temperature must be suppressed when thinking is enabled", effort)
		}
	}
	for _, effort := range []string{"", "disabled"} {
		params := p.buildParams(ChatRequest{Model: "claude-sonnet-4-6", ReasoningEffort: effort, Temperature: &temp})
		if !params.Temperature.Valid() {
			t.Errorf("effort=%q: temperature should remain enabled when thinking is inactive", effort)
		}
	}
}

func TestMapMessagesToAnthropic_ThinkingPreservedInActiveTurnAndClearedAcrossTurns(t *testing.T) {
	p := &AnthropicProvider{}
	msgs := []models.Message{
		{Role: models.RoleHuman, Content: "turn 1 prompt"},
		{
			Role:    models.RoleAI,
			Content: "turn 1 answer",
			ThinkingBlocks: []models.ThinkingBlock{
				{Thinking: "old turn 1 reasoning", Signature: "sig-old"},
			},
		},
		{Role: models.RoleHuman, Content: "turn 2 review #492"},
		{
			Role:    models.RoleAI,
			Content: "",
			ThinkingBlocks: []models.ThinkingBlock{
				{Thinking: "step 1 audit", Signature: "sig-1"},
				{RedactedData: "redacted-payload"},
			},
			ToolCalls: []models.ToolCall{{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "a.zig"}}},
		},
		{
			Role:       models.RoleTool,
			Content:    "file body",
			ToolResult: &models.ToolResult{CallID: "c1", ToolName: "read_file"},
		},
		// Mid-loop breaker hint + trailing turnInjection (unflagged RoleHuman) must NOT reset activeTurnStart.
		{Role: models.RoleHuman, Content: "breaker hint", Metadata: map[string]string{"agent_injected": "true"}},
		{Role: models.RoleHuman, Content: "Today is 2026-12-07."},
	}

	params := p.buildParams(ChatRequest{Model: "claude-sonnet-4-6", ReasoningEffort: "medium", Messages: msgs})
	if len(params.Messages) != 5 {
		t.Fatalf("expected 5 mapped messages, got %d", len(params.Messages))
	}

	// Historical Turn 1 assistant message (index 1) must have ThinkingBlocks stripped.
	turn1AI := params.Messages[1].Content
	if len(turn1AI) != 1 || turn1AI[0].OfText == nil || turn1AI[0].OfText.Text != "turn 1 answer" {
		t.Fatalf("turn 1 assistant should contain only text block, got %+v", turn1AI)
	}

	// Active Turn 2 assistant tool-call message (index 3) must place thinking blocks first, then tool_use, with no placeholder text.
	turn2AI := params.Messages[3].Content
	if len(turn2AI) != 3 {
		t.Fatalf("turn 2 assistant: want 3 blocks [thinking, redacted_thinking, tool_use], got %d: %+v", len(turn2AI), turn2AI)
	}
	if turn2AI[0].OfThinking == nil || turn2AI[0].OfThinking.Thinking != "step 1 audit" || turn2AI[0].OfThinking.Signature != "sig-1" {
		t.Errorf("block[0]: want thinking block with sig-1, got %+v", turn2AI[0])
	}
	if turn2AI[1].OfRedactedThinking == nil || turn2AI[1].OfRedactedThinking.Data != "redacted-payload" {
		t.Errorf("block[1]: want redacted_thinking block, got %+v", turn2AI[1])
	}
	if turn2AI[2].OfToolUse == nil || turn2AI[2].OfToolUse.ID != "c1" {
		t.Errorf("block[2]: want tool_use c1, got %+v", turn2AI[2])
	}

	// When ReasoningEffort is "disabled", all thinking blocks must be omitted even in the active turn.
	disabledParams := p.buildParams(ChatRequest{Model: "claude-sonnet-4-6", ReasoningEffort: "disabled", Messages: msgs})
	for mi, m := range disabledParams.Messages {
		for bi, b := range m.Content {
			if b.OfThinking != nil || b.OfRedactedThinking != nil {
				t.Errorf("disabled thinking: msg[%d].block[%d] still carries thinking block", mi, bi)
			}
		}
	}
}

func TestMapMessagesToAnthropic_UnsignedThinkingGuardByModelFamily(t *testing.T) {
	p := &AnthropicProvider{}
	msgs := []models.Message{
		{Role: models.RoleHuman, Content: "check"},
		{
			Role:           models.RoleAI,
			ThinkingBlocks: []models.ThinkingBlock{{Thinking: "unsigned glm thought"}},
			ToolCalls:      []models.ToolCall{{ID: "c1", Name: "bash"}},
		},
		{Role: models.RoleTool, Content: "ok", ToolResult: &models.ToolResult{CallID: "c1", ToolName: "bash"}},
	}

	// Anthropic-compat models (e.g. glm-5.4) may omit signature_delta; keep thinking block.
	glmParams := p.buildParams(ChatRequest{Model: "glm-5.4", Messages: msgs})
	if len(glmParams.Messages[1].Content) != 2 || glmParams.Messages[1].Content[0].OfThinking == nil {
		t.Fatalf("glm-5.4 should preserve unsigned thinking block, got %+v", glmParams.Messages[1].Content)
	}

	// Official Claude models reject empty signatures with HTTP 400; drop unsigned block cleanly.
	claudeParams := p.buildParams(ChatRequest{Model: "claude-sonnet-4-6", Messages: msgs})
	if len(claudeParams.Messages[1].Content) != 1 || claudeParams.Messages[1].Content[0].OfToolUse == nil {
		t.Fatalf("claude-sonnet-4-6 must drop unsigned thinking block and keep tool_use, got %+v", claudeParams.Messages[1].Content)
	}
}

func TestAnthropicMapResponse_CapturesThinkingAndRedactedBlocks(t *testing.T) {
	p := &AnthropicProvider{provider: "anthropic"}
	rawJSON := `{
		"id": "msg_1",
		"type": "message",
		"role": "assistant",
		"model": "claude-sonnet-4-6",
		"stop_reason": "tool_use",
		"usage": {"input_tokens": 20, "output_tokens": 45},
		"content": [
			{"type": "thinking", "thinking": "deduction A", "signature": "sig-a"},
			{"type": "redacted_thinking", "data": "enc-blob"},
			{"type": "tool_use", "id": "call_1", "name": "grep", "input": {"pattern": "foo"}}
		]
	}`
	var apiMsg anthropic.Message
	if err := apiMsg.UnmarshalJSON([]byte(rawJSON)); err != nil {
		t.Fatalf("unmarshal anthropic.Message: %v", err)
	}
	resp := p.mapResponse(&apiMsg, "claude-sonnet-4-6")
	if resp.Message.Content != "" {
		t.Errorf("Content = %q, want empty", resp.Message.Content)
	}
	if len(resp.Message.ThinkingBlocks) != 2 {
		t.Fatalf("ThinkingBlocks len = %d, want 2: %+v", len(resp.Message.ThinkingBlocks), resp.Message.ThinkingBlocks)
	}
	if resp.Message.ThinkingBlocks[0].Thinking != "deduction A" || resp.Message.ThinkingBlocks[0].Signature != "sig-a" {
		t.Errorf("ThinkingBlocks[0] = %+v", resp.Message.ThinkingBlocks[0])
	}
	if resp.Message.ThinkingBlocks[1].RedactedData != "enc-blob" {
		t.Errorf("ThinkingBlocks[1] = %+v", resp.Message.ThinkingBlocks[1])
	}
	if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].Name != "grep" {
		t.Errorf("ToolCalls = %+v", resp.Message.ToolCalls)
	}
}

package llm

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/millken/deepai/pkg/models"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"
)

// Reasoning models reached over an OpenAI-compatible endpoint (DeepSeek, Qwen,
// GLM — all three route to OpenAICompatProvider, see registry.go) stream their
// whole thinking phase as `delta.reasoning_content`, which the openai-go SDK
// does not model as a typed field. Before this fix consumeStream inspected only
// Content and ToolCalls, so a model that reasoned for longer than the agent's
// 2-minute idle window produced total channel silence and the watchdog in
// pkg/agent/streaming.go cancelled a perfectly healthy request with
// "stream idle timeout: no data received after 2m0s". The Anthropic provider
// already solves the identical problem for thinking_delta (anthropic.go).

// reasoningDeltaEvents models a reasoning stream: N thinking fragments carrying
// no content, then the real answer, then finish_reason.
func reasoningDeltaEvents(t *testing.T, field string, fragments []string, answer string) []ssestream.Event {
	t.Helper()
	var events []ssestream.Event
	for _, frag := range fragments {
		events = append(events, openAIChunkEvent(t, map[string]any{
			"id": "chatcmpl_1", "object": "chat.completion.chunk", "created": 1, "model": "test-model",
			"choices": []any{map[string]any{
				"index":         0,
				"delta":         map[string]any{field: frag, "content": ""},
				"finish_reason": "",
			}},
		}))
	}
	events = append(events, openAIChunkEvent(t, map[string]any{
		"id": "chatcmpl_1", "object": "chat.completion.chunk", "created": 1, "model": "test-model",
		"choices": []any{map[string]any{
			"index": 0, "delta": map[string]any{"content": answer}, "finish_reason": "",
		}},
	}))
	events = append(events, openAIChunkEvent(t, map[string]any{
		"id": "chatcmpl_1", "object": "chat.completion.chunk", "created": 1, "model": "test-model",
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
	}))
	return events
}

func TestOpenAICompatConsumeStream_ReasoningContentSendsProgress(t *testing.T) {
	fragments := []string{"Let me think. ", "The user wants X, ", "so I should Y."}
	decoder := &fakeOpenAIDecoder{events: reasoningDeltaEvents(t, "reasoning_content", fragments, "Answer.")}
	stream := ssestream.NewStream[openai.ChatCompletionChunk](decoder, nil)

	p := &OpenAICompatProvider{provider: "openai-compat"}
	ch := make(chan StreamChunk, 64)
	retry, stripRE := p.consumeStream(context.Background(), ch, stream, "test-model", false)
	close(ch)
	chunks := drainStreamChunks(ch)

	if retry || stripRE {
		t.Fatalf("consumeStream returned (retry=%v, stripReasoningEffort=%v), want (false, false)", retry, stripRE)
	}

	var progressCount int
	for i, c := range chunks {
		if !c.Progress {
			continue
		}
		progressCount++
		// Reasoning is a liveness signal only; it must not leak into the
		// assistant's visible text, matching the Anthropic provider.
		if c.Delta != "" || len(c.ToolCalls) != 0 || c.Usage != nil || c.Done || c.Err != nil || c.Message != nil {
			t.Fatalf("chunk[%d] is a Progress chunk but also carries a payload: %+v", i, c)
		}
	}
	if progressCount != len(fragments) {
		t.Fatalf("progress chunk count = %d, want %d (one per non-empty reasoning fragment)", progressCount, len(fragments))
	}

	final := chunks[len(chunks)-1]
	if !final.Done {
		t.Fatalf("final chunk Done = false, want true; chunks = %+v", chunks)
	}
	if final.Message == nil || final.Message.Content != "Answer." {
		t.Fatalf("final message = %+v, want Content %q — reasoning must not pollute it", final.Message, "Answer.")
	}
	wantThinking := "Let me think. The user wants X, so I should Y."
	if len(final.Message.ThinkingBlocks) != 1 || final.Message.ThinkingBlocks[0].Thinking != wantThinking {
		t.Fatalf("ThinkingBlocks = %+v, want single block %q", final.Message.ThinkingBlocks, wantThinking)
	}
}

func TestOpenAICompatConsumeStream_ReasoningFieldAlias(t *testing.T) {
	// OpenRouter and some gateways name the same field "reasoning".
	decoder := &fakeOpenAIDecoder{events: reasoningDeltaEvents(t, "reasoning", []string{"thinking..."}, "Done.")}
	stream := ssestream.NewStream[openai.ChatCompletionChunk](decoder, nil)

	p := &OpenAICompatProvider{provider: "openai-compat"}
	ch := make(chan StreamChunk, 64)
	p.consumeStream(context.Background(), ch, stream, "test-model", false)
	close(ch)

	var progressCount int
	for _, c := range drainStreamChunks(ch) {
		if c.Progress {
			progressCount++
		}
	}
	if progressCount != 1 {
		t.Fatalf("progress chunk count = %d, want 1 for the \"reasoning\" field alias", progressCount)
	}
}

func TestOpenAICompatConsumeStream_EmptyReasoningSendsNoProgress(t *testing.T) {
	// A keep-alive-shaped empty delta must not manufacture busywork.
	decoder := &fakeOpenAIDecoder{events: reasoningDeltaEvents(t, "reasoning_content", []string{"", ""}, "Answer.")}
	stream := ssestream.NewStream[openai.ChatCompletionChunk](decoder, nil)

	p := &OpenAICompatProvider{provider: "openai-compat"}
	ch := make(chan StreamChunk, 64)
	p.consumeStream(context.Background(), ch, stream, "test-model", false)
	close(ch)

	for _, c := range drainStreamChunks(ch) {
		if c.Progress {
			t.Fatal("empty reasoning fragments must not emit Progress chunks")
		}
	}
}

func TestOpenAICompatConsumeStream_ReasoningOnlyStreamDoesNotRetryAfterError(t *testing.T) {
	// A stream that reasoned for minutes and then dropped has already produced
	// (and billed) output. Re-running it transparently would double the cost and
	// the latency, so emitted must be set by reasoning too — same rule the
	// Anthropic provider applies to thinking_delta.
	events := reasoningDeltaEvents(t, "reasoning_content", []string{"long thought"}, "")
	events = events[:1] // drop the answer and finish_reason chunks
	decoder := &fakeOpenAIDecoder{events: events, err: errors.New("connection reset by peer")}
	stream := ssestream.NewStream[openai.ChatCompletionChunk](decoder, nil)

	p := &OpenAICompatProvider{provider: "openai-compat"}
	ch := make(chan StreamChunk, 64)
	retry, _ := p.consumeStream(context.Background(), ch, stream, "test-model", true /* retryable */)
	close(ch)

	if retry {
		t.Fatal("consumeStream retried a stream that had already streamed reasoning output")
	}
	var sawErr bool
	for _, c := range drainStreamChunks(ch) {
		if c.Err != nil {
			sawErr = true
		}
	}
	if !sawErr {
		t.Fatal("expected the transient error to be surfaced as a chunk")
	}
}

func TestOpenAICompatConsumeStream_ReasoningWithToolCallsCaptured(t *testing.T) {
	events := []ssestream.Event{
		openAIChunkEvent(t, map[string]any{
			"id": "chatcmpl_1", "object": "chat.completion.chunk", "created": 1, "model": "deepseek-reasoner",
			"choices": []any{map[string]any{
				"index": 0, "delta": map[string]any{"reasoning_content": "inspect pool.go; "}, "finish_reason": "",
			}},
		}),
		openAIChunkEvent(t, map[string]any{
			"id": "chatcmpl_1", "object": "chat.completion.chunk", "created": 1, "model": "deepseek-reasoner",
			"choices": []any{map[string]any{
				"index": 0, "delta": map[string]any{"reasoning_content": "then run tests"}, "finish_reason": "",
			}},
		}),
		openAIChunkEvent(t, map[string]any{
			"id": "chatcmpl_1", "object": "chat.completion.chunk", "created": 1, "model": "deepseek-reasoner",
			"choices": []any{map[string]any{
				"index": 0,
				"delta": map[string]any{
					"tool_calls": []any{map[string]any{
						"index": 0, "id": "call_1", "type": "function",
						"function": map[string]any{"name": "read_file", "arguments": `{"path":"pool.go"}`},
					}},
				},
				"finish_reason": "",
			}},
		}),
		openAIChunkEvent(t, map[string]any{
			"id": "chatcmpl_1", "object": "chat.completion.chunk", "created": 1, "model": "deepseek-reasoner",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}},
		}),
	}

	decoder := &fakeOpenAIDecoder{events: events}
	stream := ssestream.NewStream[openai.ChatCompletionChunk](decoder, nil)
	p := &OpenAICompatProvider{provider: "deepseek"}
	ch := make(chan StreamChunk, 32)
	p.consumeStream(context.Background(), ch, stream, "deepseek-reasoner", false)
	close(ch)
	chunks := drainStreamChunks(ch)

	final := chunks[len(chunks)-1]
	if final.Message == nil {
		t.Fatal("final chunk missing Message")
	}
	if len(final.Message.ThinkingBlocks) != 1 || final.Message.ThinkingBlocks[0].Thinking != "inspect pool.go; then run tests" {
		t.Fatalf("ThinkingBlocks = %+v, want assembled reasoning", final.Message.ThinkingBlocks)
	}
	if len(final.Message.ToolCalls) != 1 || final.Message.ToolCalls[0].ID != "call_1" {
		t.Fatalf("ToolCalls = %+v, want call_1", final.Message.ToolCalls)
	}
}

func TestOpenAICompatMapResponse_CapturesReasoningContent(t *testing.T) {
	for _, field := range []string{"reasoning_content", "reasoning"} {
		t.Run(field, func(t *testing.T) {
			raw := map[string]any{
				"id":      "chatcmpl_1",
				"object":  "chat.completion",
				"created": 1,
				"model":   "deepseek-reasoner",
				"choices": []any{map[string]any{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": "fixed it",
						field:     "traced nil deref in handler",
					},
					"finish_reason": "stop",
				}},
			}
			b, err := json.Marshal(raw)
			if err != nil {
				t.Fatalf("marshal fixture: %v", err)
			}
			var comp openai.ChatCompletion
			if err := json.Unmarshal(b, &comp); err != nil {
				t.Fatalf("unmarshal ChatCompletion: %v", err)
			}
			p := &OpenAICompatProvider{provider: "deepseek"}
			got := p.mapResponse(&comp, "deepseek-reasoner")
			if got.Message.Content != "fixed it" {
				t.Fatalf("Content = %q, want %q", got.Message.Content, "fixed it")
			}
			if len(got.Message.ThinkingBlocks) != 1 || got.Message.ThinkingBlocks[0].Thinking != "traced nil deref in handler" {
				t.Fatalf("ThinkingBlocks = %+v, want captured %s", got.Message.ThinkingBlocks, field)
			}
		})
	}
}

func marshalOpenAIMessages(t *testing.T, msgs []openai.ChatCompletionMessageParamUnion) []map[string]any {
	t.Helper()
	b, err := json.Marshal(msgs)
	if err != nil {
		t.Fatalf("marshal OpenAI messages: %v", err)
	}
	var out []map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal OpenAI messages: %v", err)
	}
	return out
}

func TestMapMessagesToOpenAIForRequest_ActiveTurnReasoningPreservedAndPriorTurnStripped(t *testing.T) {
	msgs := []models.Message{
		// Prior completed user turn — its thinking must be stripped.
		{Role: models.RoleHuman, Content: "first task"},
		{
			Role:           models.RoleAI,
			Content:        "first done",
			ThinkingBlocks: []models.ThinkingBlock{{Thinking: "stale reasoning"}},
		},
		// Active user turn with tool loop + injected hints that must not advance activeTurnStart.
		{Role: models.RoleHuman, Content: "fix bug"},
		{
			Role:           models.RoleAI,
			Content:        "",
			ThinkingBlocks: []models.ThinkingBlock{{Thinking: "step 1 deduction"}},
			ToolCalls:      []models.ToolCall{{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "a.go"}}},
		},
		{Role: models.RoleTool, Content: "file body", ToolResult: &models.ToolResult{CallID: "c1", ToolName: "read_file"}},
		{Role: models.RoleHuman, Content: "breaker hint", Metadata: map[string]string{"agent_injected": "true"}},
		{Role: models.RoleHuman, Content: "date/memory turn injection"},
		{
			Role:           models.RoleAI,
			Content:        "patching",
			ThinkingBlocks: []models.ThinkingBlock{{Thinking: "step 2 deduction"}},
			ToolCalls:      []models.ToolCall{{ID: "c2", Name: "edit_file", Arguments: map[string]any{"path": "a.go"}}},
		},
		{Role: models.RoleTool, Content: "ok", ToolResult: &models.ToolResult{CallID: "c2", ToolName: "edit_file"}},
	}

	mapped := mapMessagesToOpenAIForRequest("", msgs, "low", true)
	wire := marshalOpenAIMessages(t, mapped)

	// wire[1] is the prior turn's assistant message.
	if _, has := wire[1]["reasoning_content"]; has {
		t.Fatalf("prior turn assistant unexpectedly carried reasoning_content: %+v", wire[1])
	}
	// wire[3] is step 1 assistant message inside the active turn.
	if got := wire[3]["reasoning_content"]; got != "step 1 deduction" {
		t.Fatalf("active turn step 1 reasoning_content = %v, want %q; msg=%+v", got, "step 1 deduction", wire[3])
	}
	if _, has := wire[3]["tool_calls"]; !has {
		t.Fatalf("active turn step 1 missing tool_calls: %+v", wire[3])
	}
	// wire[6] is step 2 assistant message (wire[5] coalesced the two RoleHuman injections).
	if got := wire[6]["reasoning_content"]; got != "step 2 deduction" {
		t.Fatalf("active turn step 2 reasoning_content = %v, want %q; msg=%+v", got, "step 2 deduction", wire[6])
	}
}

func TestMapMessagesToOpenAIForRequest_SkipsRedactedOnlyBlocks(t *testing.T) {
	msgs := []models.Message{
		{Role: models.RoleHuman, Content: "fix bug"},
		{
			Role:           models.RoleAI,
			Content:        "working",
			ThinkingBlocks: []models.ThinkingBlock{{RedactedData: "opaque-anthropic-blob"}},
		},
	}
	wire := marshalOpenAIMessages(t, mapMessagesToOpenAIForRequest("", msgs, "low", true))
	if _, has := wire[1]["reasoning_content"]; has {
		t.Fatalf("redacted-only block must not serialize as reasoning_content: %+v", wire[1])
	}
}

func TestOpenAICompatBuildParams_ReasoningEchoPolicy(t *testing.T) {
	reqMsgs := []models.Message{
		{Role: models.RoleHuman, Content: "fix bug"},
		{
			Role:           models.RoleAI,
			ThinkingBlocks: []models.ThinkingBlock{{Thinking: "active deduction"}},
			ToolCalls:      []models.ToolCall{{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "a.go"}}},
		},
		{Role: models.RoleTool, Content: "ok", ToolResult: &models.ToolResult{CallID: "c1", ToolName: "read_file"}},
	}

	cases := []struct {
		name     string
		provider string
		baseURL  string
		effort   string
		wantEcho bool
	}{
		{name: "deepseek default", provider: "deepseek", wantEcho: true},
		{name: "glm default", provider: "glm", wantEcho: true},
		{name: "openai-compat default", provider: "openai-compat", baseURL: "https://openrouter.ai/api/v1", wantEcho: true},
		{name: "openai custom baseURL", provider: "openai", baseURL: "https://api.deepseek.com/v1", wantEcho: true},
		{name: "official openai empty baseURL", provider: "openai", baseURL: "", wantEcho: false},
		{name: "official openai api.openai.com", provider: "openai", baseURL: "https://api.openai.com/v1", wantEcho: false},
		{name: "deepseek thinking disabled", provider: "deepseek", effort: "disabled", wantEcho: false},
		{name: "glm thinking off", provider: "glm", effort: "off", wantEcho: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &OpenAICompatProvider{provider: tc.provider, baseURL: tc.baseURL}
			params := p.buildParams(ChatRequest{
				Model:           "test-model",
				Messages:        reqMsgs,
				ReasoningEffort: tc.effort,
			})
			wire := marshalOpenAIMessages(t, params.Messages)
			_, has := wire[1]["reasoning_content"]
			if has != tc.wantEcho {
				t.Fatalf("reasoning_content present = %v, want %v; msg=%+v", has, tc.wantEcho, wire[1])
			}
		})
	}
}

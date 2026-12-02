package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/millken/deepai/pkg/llm"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools"
)

// --- M4-2: system-prompt prefix stabilization -------------------------------
//
// These tests guard the design in task-22-brief.md: the system prompt must
// become session-stable (no date, no memory injections baked into position
// 0), and the volatile content (date + memory) must instead ride a per-Run,
// once-computed TRAILING injection message appended as the final message of
// every request view.

func TestSystemPromptStable_AcrossMemoryChanges(t *testing.T) {
	currentFact := "FIRST_FACT_MARKER content"
	a := New(AgentConfig{
		SystemPrompt: "base",
		MemoryInject: func(context.Context, string, string, string) string {
			return "<memory-context>\n" + currentFact + "\n</memory-context>"
		},
	})

	first := a.BuildSystemPrompt()
	currentFact = "SECOND_FACT_MARKER totally different content"
	second := a.BuildSystemPrompt()

	if first != second {
		t.Fatalf("BuildSystemPrompt not stable across memory changes:\nfirst:\n%s\n\nsecond:\n%s", first, second)
	}
	if strings.Contains(first, "FIRST_FACT_MARKER") || strings.Contains(second, "SECOND_FACT_MARKER") {
		t.Fatalf("memory content leaked into system prompt:\nfirst:\n%s\n\nsecond:\n%s", first, second)
	}
}

// multiTurnCaptureProvider records every Stream request's Messages (not just
// the first), and drives a fixed number of tool-call turns before ending the
// run with a plain AI reply — enough to observe the injection across
// multiple requests within one Run.
type multiTurnCaptureProvider struct {
	mu        sync.Mutex
	requests  [][]models.Message
	toolTurns int
	turnsDone int
	// toolName is the tool called on each of the first toolTurns turns;
	// defaults to "noop_tool" when empty.
	toolName string
}

func (p *multiTurnCaptureProvider) Chat(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, nil
}

func (p *multiTurnCaptureProvider) Stream(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	p.mu.Lock()
	snapshot := make([]models.Message, len(req.Messages))
	copy(snapshot, req.Messages)
	p.requests = append(p.requests, snapshot)
	turn := p.turnsDone
	p.turnsDone++
	p.mu.Unlock()

	ch := make(chan llm.StreamChunk, 1)
	go func() {
		defer close(ch)
		if turn < p.toolTurns {
			name := p.toolName
			if name == "" {
				name = "noop_tool"
			}
			call := models.ToolCall{ID: fmt.Sprintf("call-%d", turn), Name: name, Arguments: map[string]any{"n": turn}}
			ch <- llm.StreamChunk{Message: &models.Message{Role: models.RoleAI, ToolCalls: []models.ToolCall{call}}, Done: true}
			return
		}
		ch <- llm.StreamChunk{Message: &models.Message{Role: models.RoleAI, Content: "done"}, Done: true}
	}()
	return ch, nil
}

func (p *multiTurnCaptureProvider) seenRequests() [][]models.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([][]models.Message, len(p.requests))
	copy(out, p.requests)
	return out
}

const dateNoteMarker = "[System note: Today's date is "

func TestTurnInjection_PresenceAndPosition(t *testing.T) {
	sessionID := "sess-injection-pos"

	reg := tools.NewRegistry()
	_ = reg.Register(models.Tool{
		Name: "noop_tool",
		Handler: func(ctx context.Context, c models.ToolCall) (models.ToolResult, error) {
			return models.ToolResult{Content: "ok"}, nil
		},
	})

	p := &multiTurnCaptureProvider{toolTurns: 2}
	a := New(AgentConfig{
		LLMProvider: p,
		Tools:       reg,
		Model:       "m",
		MemoryInject: func(context.Context, string, string, string) string {
			return "<memory-context>\nMEMFACT_PRESENCE marker text\n</memory-context>"
		},
	})

	result, err := a.Run(context.Background(), sessionID, []models.Message{
		{Role: models.RoleHuman, Content: "please use the tool"},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	requests := p.seenRequests()
	if len(requests) != 3 {
		t.Fatalf("expected 3 requests (2 tool turns + final), got %d", len(requests))
	}
	for i, view := range requests {
		if len(view) == 0 {
			t.Fatalf("request %d: empty view", i)
		}
		last := view[len(view)-1]
		if last.Role != models.RoleHuman {
			t.Fatalf("request %d: last message role = %s, want RoleHuman (the injection)", i, last.Role)
		}
		if !strings.Contains(last.Content, dateNoteMarker) {
			t.Fatalf("request %d: last message missing date note, got: %q", i, last.Content)
		}
		if !strings.Contains(last.Content, "MEMFACT_PRESENCE") {
			t.Fatalf("request %d: last message missing memory content, got: %q", i, last.Content)
		}
	}

	// Persisted history must never contain the injection.
	for i, m := range result.Messages {
		if strings.Contains(m.Content, dateNoteMarker) {
			t.Fatalf("persisted RunResult.Messages[%d] contains the turn injection: %q", i, m.Content)
		}
	}
}

func TestTurnInjection_OncePerRun(t *testing.T) {
	sessionID := "sess-once-per-run"

	reg := tools.NewRegistry()
	_ = reg.Register(models.Tool{
		Name: "noop_tool",
		Handler: func(ctx context.Context, c models.ToolCall) (models.ToolResult, error) {
			return models.ToolResult{Content: "ok"}, nil
		},
	})

	var calls atomic.Int32
	p := &multiTurnCaptureProvider{toolTurns: 4}
	a := New(AgentConfig{
		LLMProvider: p,
		Tools:       reg,
		Model:       "m",
		MemoryInject: func(_ context.Context, gotSess, _, _ string) string {
			if gotSess == sessionID {
				calls.Add(1)
			}
			return "<memory-context>fact</memory-context>"
		},
	})

	if _, err := a.Run(context.Background(), sessionID, []models.Message{
		{Role: models.RoleHuman, Content: "go"},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if requests := len(p.seenRequests()); requests < 3 {
		t.Fatalf("test setup: expected several requests in this Run, got %d", requests)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("MemoryInject called %d times, want exactly 1 (once per Run)", got)
	}
}

func TestTurnInjection_RecomputesFenceOnSkillLoadMidRun(t *testing.T) {
	sessionID := "sess-skill-fence"

	reg := tools.NewRegistry()
	_ = reg.Register(models.Tool{
		Name: "skill",
		Handler: func(ctx context.Context, c models.ToolCall) (models.ToolResult, error) {
			return models.ToolResult{
				Content: "loaded",
				Data: map[string]any{
					"system_prompt": "target skill body",
					"skill_name":    "target",
				},
			}, nil
		},
	})

	p := &multiTurnCaptureProvider{toolTurns: 1, toolName: "skill"}
	a := New(AgentConfig{
		LLMProvider: p,
		Tools:       reg,
		Model:       "m",
		MemoryInject: func(_ context.Context, _, _, activeSource string) string {
			if activeSource == "skill:target" {
				return "<memory-context>TARGET_SKILL_FACT</memory-context>"
			}
			return "<memory-context>OTHER_SKILL_FACT</memory-context>"
		},
	})

	if _, err := a.Run(context.Background(), sessionID, []models.Message{
		{Role: models.RoleHuman, Content: "please continue"},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	requests := p.seenRequests()
	if len(requests) != 2 {
		t.Fatalf("expected 2 requests (skill-load turn + final), got %d", len(requests))
	}

	first := requests[0][len(requests[0])-1].Content
	if !strings.Contains(first, "OTHER_SKILL_FACT") {
		t.Fatalf("pre-skill-load injection should contain the unfenced fact, got: %q", first)
	}

	second := requests[1][len(requests[1])-1].Content
	if !strings.Contains(second, "TARGET_SKILL_FACT") {
		t.Fatalf("post-skill-load injection was not recomputed with activeSource=skill:target, got: %q", second)
	}
	if strings.Contains(second, "OTHER_SKILL_FACT") {
		t.Fatalf("post-skill-load injection should have fenced OUT the other-skill fact, got: %q", second)
	}
}

func TestMetering_EstimateIncludesInjectionBytes(t *testing.T) {
	a := &Agent{tools: tools.NewRegistry()}
	view := []models.Message{{Role: models.RoleHuman, Content: "hi"}}
	sys := "system"

	withoutInjection := a.estimateContextTokens(view, sys)

	injection := models.Message{Role: models.RoleHuman, Content: strings.Repeat("m", 4000)}
	withInjection := a.estimateContextTokens(appendTurnInjection(view, injection), sys)

	if withInjection <= withoutInjection {
		t.Fatalf("estimate did not grow with the injection: without=%d with=%d", withoutInjection, withInjection)
	}
}

func TestEstimateContextTokens_AnchorDoesNotDoubleCountInjection(t *testing.T) {
	a := &Agent{tools: tools.NewRegistry()}
	sys := "sys"
	injection := models.Message{Role: models.RoleHuman, Content: strings.Repeat("i", 4000)}
	a.turnInjection = injection

	oldRunMessages := []models.Message{{Role: models.RoleHuman, Content: "start"}}
	oldView := appendTurnInjection(oldRunMessages, injection)
	a.lastInputTokens = estimateTokens(oldView, sys, 0)
	a.lastTokenCountMsgs = len(oldRunMessages)

	newRunMessages := append(append([]models.Message{}, oldRunMessages...),
		models.Message{Role: models.RoleAI, Content: "reply"},
		models.Message{Role: models.RoleTool, Content: "result"},
	)
	newView := appendTurnInjection(newRunMessages, injection)

	got := a.estimateContextTokens(newView, sys)
	want := estimateTokens(newView, sys, 0)

	const roundingSlack = 50
	if got > want+roundingSlack {
		t.Fatalf("anchor-based estimate double-counts the trailing injection: got=%d, want<=%d (true single-copy estimate=%d)",
			got, want+roundingSlack, want)
	}
}

type bigToolThenDoneProvider struct {
	mu         sync.Mutex
	requests   [][]models.Message
	totalCalls int
	made       int
}

func (p *bigToolThenDoneProvider) Chat(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, nil
}

func (p *bigToolThenDoneProvider) Stream(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	p.mu.Lock()
	snapshot := make([]models.Message, len(req.Messages))
	copy(snapshot, req.Messages)
	p.requests = append(p.requests, snapshot)
	p.made++
	n := p.made
	p.mu.Unlock()

	ch := make(chan llm.StreamChunk, 1)
	go func() {
		defer close(ch)
		if n > p.totalCalls {
			ch <- llm.StreamChunk{Message: &models.Message{Role: models.RoleAI, Content: "done"}, Done: true}
			return
		}
		call := models.ToolCall{ID: fmt.Sprintf("call-%d", n), Name: "big_tool", Arguments: map[string]any{"n": n}}
		ch <- llm.StreamChunk{Message: &models.Message{Role: models.RoleAI, ToolCalls: []models.ToolCall{call}}, Done: true}
	}()
	return ch, nil
}

func (p *bigToolThenDoneProvider) seenRequests() [][]models.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([][]models.Message, len(p.requests))
	copy(out, p.requests)
	return out
}

func TestCompactionInterplay_SentViewEndsWithExactlyOneInjection(t *testing.T) {
	reg := tools.NewRegistry()
	_ = reg.Register(models.Tool{
		Name: "big_tool",
		Handler: func(ctx context.Context, c models.ToolCall) (models.ToolResult, error) {
			return models.ToolResult{Content: strings.Repeat("z", 5000)}, nil
		},
	})

	const totalCalls = 10
	p := &bigToolThenDoneProvider{totalCalls: totalCalls}

	a := New(AgentConfig{
		LLMProvider:   p,
		Tools:         reg,
		Model:         "m",
		ContextWindow: 4000,
	})

	if _, err := a.Run(context.Background(), "sess-compact-injection", []models.Message{
		{Role: models.RoleHuman, Content: "go"},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	requests := p.seenRequests()
	if len(requests) == 0 {
		t.Fatal("test setup: no requests captured")
	}
	for i, view := range requests {
		count := 0
		for _, m := range view {
			if strings.Contains(m.Content, dateNoteMarker) {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("request %d: view contains %d injection message(s), want exactly 1", i, count)
		}
		if last := view[len(view)-1]; !strings.Contains(last.Content, dateNoteMarker) {
			t.Fatalf("request %d: last message is not the injection: %q", i, last.Content)
		}
	}
}

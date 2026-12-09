package agent

import (
	"context"
	"testing"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools"
)

// TestUsageEvent_EmittedPerLLMRoundTrip: metricsProvider makes two LLM
// round-trips (tool call, then final answer); each must publish the cumulative
// Usage so far, as a clone that later accumulation cannot mutate.
func TestUsageEvent_EmittedPerLLMRoundTrip(t *testing.T) {
	reg := tools.NewRegistry()
	if err := reg.Register(models.Tool{
		Name: "echo",
		Handler: func(ctx context.Context, c models.ToolCall) (models.ToolResult, error) {
			return models.ToolResult{CallID: c.ID, ToolName: c.Name, Content: "ok", Status: models.CallStatusCompleted}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	a := New(AgentConfig{LLMProvider: &metricsProvider{}, Tools: reg, Model: "m"})

	var usageEvts []AgentEvent
	done := make(chan struct{})
	go func() {
		defer close(done)
		for evt := range a.Events() {
			if evt.Type == AgentEventUsage {
				usageEvts = append(usageEvts, evt)
			}
		}
	}()

	result, err := a.Run(context.Background(), "sess-usage", []models.Message{{Role: models.RoleHuman, Content: "please echo"}})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	<-done

	want := []Usage{
		{InputTokens: 111, OutputTokens: 22, ContextTokens: 111},
		{InputTokens: 333, OutputTokens: 55, ContextTokens: 222},
	}
	if len(usageEvts) != len(want) {
		t.Fatalf("got %d usage events, want %d", len(usageEvts), len(want))
	}
	for i, evt := range usageEvts {
		if evt.Usage == nil {
			t.Fatalf("event %d has nil Usage", i)
		}
		if *evt.Usage != want[i] {
			t.Errorf("event %d usage = %+v, want %+v", i, *evt.Usage, want[i])
		}
		if evt.SessionID != "sess-usage" || evt.RequestID == "" || evt.MessageID == "" {
			t.Errorf("event %d correlation fields wrong: %+v", i, evt)
		}
	}

	last := usageEvts[len(usageEvts)-1].Usage
	if last == result.Usage {
		t.Fatal("usage event shares pointer with RunResult.Usage — not a clone")
	}
	last.InputTokens = -1
	if result.Usage.InputTokens != 333 {
		t.Errorf("mutating the event's Usage changed RunResult.Usage: %+v", result.Usage)
	}
}

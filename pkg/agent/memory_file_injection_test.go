package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/subagent"
	"github.com/millken/deepai/pkg/tools"
	builtin "github.com/millken/deepai/pkg/tools/builtin"
)

func TestMemoryFile_RebuildsTurnInjectionWithinSameRun(t *testing.T) {
	dir := t.TempDir()
	reg := tools.NewRegistry()
	if err := reg.Register(builtin.MemoryFileTool(dir)); err != nil {
		t.Fatalf("register memory_file: %v", err)
	}

	const marker = "PROJECT_MEMORY_SAME_RUN_MARKER"
	p := &todoCaptureProvider{
		calls: []models.ToolCall{{
			ID:        "m1",
			Name:      "memory_file",
			Arguments: map[string]any{"action": "append", "content": "- " + marker},
		}},
	}
	a := New(AgentConfig{
		LLMProvider:        p,
		Tools:              reg,
		Model:              "m",
		TurnInjectionExtra: func() string { return builtin.LoadProjectMemoryNote(dir) },
	})

	if _, err := a.Run(context.Background(), "sess-mem-inject", []models.Message{
		{Role: models.RoleHuman, Content: "remember this convention"},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	requests := p.seenRequests()
	if len(requests) != 2 {
		t.Fatalf("expected 2 requests (memory_file turn + final), got %d", len(requests))
	}

	before := requests[0][len(requests[0])-1].Content
	if strings.Contains(before, marker) {
		t.Fatalf("pre-write injection should not contain marker, got: %q", before)
	}

	after := requests[1][len(requests[1])-1].Content
	if !strings.Contains(after, marker) || !strings.Contains(after, "<memory-context>") {
		t.Fatalf("post-write injection in SAME Run missing updated project memory, got: %q", after)
	}

	if prompt := a.BuildSystemPrompt(); strings.Contains(prompt, marker) {
		t.Fatalf("project memory leaked into position-0 system prompt: %q", prompt)
	}
}

func TestSubagentExecutor_InjectsProjectMemoryNote(t *testing.T) {
	dir := t.TempDir()
	memTool := builtin.MemoryFileTool(dir)
	if _, err := memTool.Handler(context.Background(), models.ToolCall{
		ID:        "init",
		Name:      "memory_file",
		Arguments: map[string]any{"action": "write", "content": "- SUBAGENT_PROJECT_MEMORY_MARKER"},
	}); err != nil {
		t.Fatalf("seed MEMORY.md: %v", err)
	}

	exec, provider := profileTestExecutor(t)
	exec.WithWorkDir(dir)

	if _, err := exec.Execute(context.Background(), &subagent.Task{
		ID:     "sub-mem-1",
		Prompt: "check the repo",
		Config: subagent.SubagentConfig{AgentType: "general-purpose"},
	}, func(subagent.TaskEvent) {}); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	req := provider.firstRequest()
	if strings.Contains(req.SystemPrompt, "SUBAGENT_PROJECT_MEMORY_MARKER") {
		t.Fatalf("project memory leaked into subagent position-0 SystemPrompt:\n%s", req.SystemPrompt)
	}
	if len(req.Messages) == 0 {
		t.Fatal("expected subagent request messages")
	}
	tail := req.Messages[len(req.Messages)-1].Content
	if !strings.Contains(tail, "SUBAGENT_PROJECT_MEMORY_MARKER") {
		t.Fatalf("subagent trailing turn injection missing .deepai/MEMORY.md content:\n%s", tail)
	}
	if !strings.Contains(req.SystemPrompt, "Working directory: "+dir) {
		t.Fatalf("subagent system prompt missing Working directory %q:\n%s", dir, req.SystemPrompt)
	}
}

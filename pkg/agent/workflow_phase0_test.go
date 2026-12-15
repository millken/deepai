package agent_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/millken/deepai/pkg/agent"
	"github.com/millken/deepai/pkg/llm"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/runcode"
	"github.com/millken/deepai/pkg/subagent"
	"github.com/millken/deepai/pkg/tools"
	"github.com/millken/deepai/pkg/tools/builtin"
)

type scriptedTurn struct {
	content   string
	toolCalls []models.ToolCall
}

type scriptedProvider struct {
	mu      sync.Mutex
	turns   []scriptedTurn
	idx     int
	seenReq []llm.ChatRequest
}

func (p *scriptedProvider) Name() string { return "scripted" }

func (p *scriptedProvider) Chat(_ context.Context, _ llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, fmt.Errorf("unexpected Chat call")
}

func (p *scriptedProvider) Stream(_ context.Context, req llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	p.mu.Lock()
	p.seenReq = append(p.seenReq, req)
	var turn scriptedTurn
	if p.idx < len(p.turns) {
		turn = p.turns[p.idx]
		p.idx++
	} else {
		turn = scriptedTurn{content: "done"}
	}
	p.mu.Unlock()

	ch := make(chan llm.StreamChunk, 1)
	ch <- llm.StreamChunk{
		Delta:     turn.content,
		ToolCalls: turn.toolCalls,
		Usage:     &llm.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
		Done:      true,
	}
	close(ch)
	return ch, nil
}

func newTestToolRegistry(t *testing.T) *tools.Registry {
	t.Helper()
	reg := tools.NewRegistry()
	for _, tl := range builtin.FileTools() {
		if err := reg.Register(tl); err != nil {
			t.Fatalf("register %s: %v", tl.Name, err)
		}
	}
	if err := reg.Register(builtin.BashTool()); err != nil {
		t.Fatalf("register bash: %v", err)
	}
	if err := reg.Register(runcode.RunCodeTool()); err != nil {
		t.Fatalf("register run_code: %v", err)
	}
	return reg
}

func TestSubagent_ConcurrentWorktreeIsolation(t *testing.T) {
	mainRepo := t.TempDir()
	worktrees := []string{t.TempDir(), t.TempDir(), t.TempDir()}

	for i, wt := range worktrees {
		if err := os.MkdirAll(filepath.Join(wt, "pkg"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, "pkg", "val.txt"), []byte(fmt.Sprintf("orig-%d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	toolReg := newTestToolRegistry(t)
	var wg sync.WaitGroup
	errs := make([]error, len(worktrees))

	for i, wt := range worktrees {
		wg.Go(func() {
			reg := llm.NewSingleModelRegistry("test", "test-model", "")
			script := fmt.Sprintf(`
const files = await tools.glob({ root: "pkg", pattern: "**/*.txt" });
const before = await tools.read_file({ path: "pkg/val.txt" });
await tools.edit_file({ path: "pkg/val.txt", old_string: "orig-%d", new_string: "edited-%d" });
await tools.write_file({ path: "nested/created-%d.txt", content: "from-wt-%d\n" });
const pwdRes = await tools.bash({ command: "pwd" });
return { files, before, pwd: pwdRes.stdout.trim() };
`, i, i, i, i)
			provider := &scriptedProvider{
				turns: []scriptedTurn{
					{
						toolCalls: []models.ToolCall{{
							ID:   fmt.Sprintf("rc-%d", i),
							Name: "run_code",
							Arguments: map[string]any{
								"script": script,
							},
						}},
					},
					{content: fmt.Sprintf("wt-%d done", i)},
				},
			}
			reg.InjectProvider("test", "", "", provider)

			exec := agent.NewSubagentExecutor(reg, toolReg, nil).WithWorkDir(mainRepo)
			_, err := exec.Execute(context.Background(), &subagent.Task{
				ID:     fmt.Sprintf("task-%d", i),
				Prompt: "run nested tools in isolated worktree",
				Config: subagent.SubagentConfig{
					AgentType:     "general-purpose",
					WorkDir:       wt,
					ConfineWrites: true,
					Tools:         []string{"read_file", "edit_file", "write_file", "glob", "bash", "run_code"},
				},
			}, func(subagent.TaskEvent) {})
			errs[i] = err
		})
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worktree %d failed: %v", i, err)
		}
	}

	for i, wt := range worktrees {
		gotVal, err := os.ReadFile(filepath.Join(wt, "pkg", "val.txt"))
		if err != nil {
			t.Fatalf("read wt %d val.txt: %v", i, err)
		}
		if strings.TrimSpace(string(gotVal)) != fmt.Sprintf("edited-%d", i) {
			t.Fatalf("wt %d val.txt = %q, want edited-%d", i, string(gotVal), i)
		}
		gotCreated, err := os.ReadFile(filepath.Join(wt, "nested", fmt.Sprintf("created-%d.txt", i)))
		if err != nil {
			t.Fatalf("read wt %d created file: %v", i, err)
		}
		if strings.TrimSpace(string(gotCreated)) != fmt.Sprintf("from-wt-%d", i) {
			t.Fatalf("wt %d created file = %q, want from-wt-%d", i, string(gotCreated), i)
		}
		// Ensure no other worktree's file leaked here.
		for j := range worktrees {
			if j == i {
				continue
			}
			if _, err := os.Stat(filepath.Join(wt, "nested", fmt.Sprintf("created-%d.txt", j))); err == nil {
				t.Fatalf("cross-write detected: created-%d.txt appeared in wt %d", j, i)
			}
		}
	}

	// Ensure mainRepo remained completely untouched.
	if _, err := os.Stat(filepath.Join(mainRepo, "nested")); err == nil {
		t.Fatal("main repo was mutated by worktree subagent")
	}
}

func TestSubagent_CrossTurnReadTracker(t *testing.T) {
	wt := t.TempDir()
	target := filepath.Join(wt, "app.go")
	if err := os.WriteFile(target, []byte("package app\nconst v = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	toolReg := newTestToolRegistry(t)
	tracker := tools.NewReadTracker()
	ctx := tools.WithReadTracker(context.Background(), tracker)

	// Turn 1: read_file only.
	reg1 := llm.NewSingleModelRegistry("test", "test-model", "")
	reg1.InjectProvider("test", "", "", &scriptedProvider{
		turns: []scriptedTurn{
			{toolCalls: []models.ToolCall{{ID: "r1", Name: "read_file", Arguments: map[string]any{"path": "app.go"}}}},
			{content: "read complete"},
		},
	})
	exec1 := agent.NewSubagentExecutor(reg1, toolReg, nil).WithWorkDir(wt)
	res1, err := exec1.Execute(ctx, &subagent.Task{
		ID:     "turn-1",
		Prompt: "read app.go",
		Config: subagent.SubagentConfig{
			AgentType:     "general-purpose",
			WorkDir:       wt,
			ConfineWrites: true,
			Tools:         []string{"read_file", "edit_file"},
		},
	}, func(subagent.TaskEvent) {})
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}

	// Turn 2: edit_file directly using PriorMessages + shared tracker (no re-read needed).
	reg2 := llm.NewSingleModelRegistry("test", "test-model", "")
	reg2.InjectProvider("test", "", "", &scriptedProvider{
		turns: []scriptedTurn{
			{toolCalls: []models.ToolCall{{ID: "e1", Name: "edit_file", Arguments: map[string]any{
				"path":       "app.go",
				"old_string": "const v = 1",
				"new_string": "const v = 2",
			}}}},
			{content: "edited"},
		},
	})
	exec2 := agent.NewSubagentExecutor(reg2, toolReg, nil).WithWorkDir(wt)
	res2, err := exec2.Execute(ctx, &subagent.Task{
		ID:     "turn-2",
		Prompt: "bump v to 2",
		Config: subagent.SubagentConfig{
			AgentType:     "general-purpose",
			WorkDir:       wt,
			ConfineWrites: true,
			PriorMessages: res1.Messages,
			Tools:         []string{"read_file", "edit_file"},
		},
	}, func(subagent.TaskEvent) {})
	if err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "const v = 2") {
		t.Fatalf("turn 2 edit did not apply; file = %q", string(got))
	}

	// External mutation invalidates the tracker entry.
	if err := os.WriteFile(target, []byte("package app\nconst v = 999\n// external\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(target, future, future)

	// Turn 3: edit_file without re-read must receive stale-read error.
	p3 := &scriptedProvider{
		turns: []scriptedTurn{
			{toolCalls: []models.ToolCall{{ID: "e2", Name: "edit_file", Arguments: map[string]any{
				"path":       "app.go",
				"old_string": "const v = 2",
				"new_string": "const v = 3",
			}}}},
			{content: "saw stale error"},
		},
	}
	reg3 := llm.NewSingleModelRegistry("test", "test-model", "")
	reg3.InjectProvider("test", "", "", p3)
	exec3 := agent.NewSubagentExecutor(reg3, toolReg, nil).WithWorkDir(wt)
	res3, err := exec3.Execute(ctx, &subagent.Task{
		ID:     "turn-3",
		Prompt: "bump v to 3",
		Config: subagent.SubagentConfig{
			AgentType:     "general-purpose",
			WorkDir:       wt,
			ConfineWrites: true,
			PriorMessages: res2.Messages,
			Tools:         []string{"read_file", "edit_file"},
		},
	}, func(subagent.TaskEvent) {})
	if err != nil {
		t.Fatalf("turn 3 failed: %v", err)
	}
	sawStale := false
	for _, m := range res3.Messages {
		if m.Role == models.RoleTool && strings.Contains(m.Content, "changed on disk") {
			sawStale = true
			break
		}
	}
	if !sawStale {
		t.Fatalf("expected turn 3 tool result to report stale read error, got messages: %+v", res3.Messages)
	}
}

func TestSubagent_SchemaFromJSON_And_IgnoreProfileSchema(t *testing.T) {
	// SchemaFromJSON rejects non-object top-level types.
	if _, err := agent.SchemaFromJSON([]byte(`{"type":"array"}`)); err == nil {
		t.Fatal("expected SchemaFromJSON to reject non-object top-level type")
	}

	toolReg := newTestToolRegistry(t)
	wt := t.TempDir()

	// Dynamic schema fail-soft populates SchemaErr and RawOutput.
	reg1 := llm.NewSingleModelRegistry("test", "test-model", "")
	reg1.InjectProvider("test", "", "", &scriptedProvider{
		turns: []scriptedTurn{
			{content: "not json at all"},
			{content: "still not json"},
			{content: "final bad output"},
		},
	})
	exec1 := agent.NewSubagentExecutor(reg1, toolReg, nil).WithWorkDir(wt)
	res1, err := exec1.Execute(context.Background(), &subagent.Task{
		ID:     "schema-fail",
		Prompt: "give verdict",
		Config: subagent.SubagentConfig{
			AgentType:        "general-purpose",
			OutputSchemaJSON: []byte(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]}`),
			Tools:            []string{"read_file"},
		},
	}, func(subagent.TaskEvent) {})
	if err != nil {
		t.Fatalf("expected fail-soft nil error, got: %v", err)
	}
	if res1.SchemaErr == "" {
		t.Fatal("expected SchemaErr to be populated on fail-soft exit")
	}
	if res1.RawOutput != "final bad output" {
		t.Fatalf("RawOutput = %q, want %q", res1.RawOutput, "final bad output")
	}

	// IgnoreProfileSchema disables a profile's strict schema while dual-anchor
	// discovers .deepai/agents/ from mainRepo even when task.Config.WorkDir is wt.
	mainRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(mainRepo, ".deepai", "agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, ".deepai", "agents", "custom-reviewer.yaml"),
		[]byte("type: custom-reviewer\noutput_schema: review\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reg2 := llm.NewSingleModelRegistry("test", "test-model", "")
	reg2.InjectProvider("test", "", "", &scriptedProvider{
		turns: []scriptedTurn{
			{content: "plain text review without json"},
		},
	})
	exec2 := agent.NewSubagentExecutor(reg2, toolReg, nil).WithWorkDir(mainRepo)
	res2, err := exec2.Execute(context.Background(), &subagent.Task{
		ID:     "ignore-schema",
		Prompt: "summarize in plain text",
		Config: subagent.SubagentConfig{
			AgentType:           "custom-reviewer",
			WorkDir:             wt,
			IgnoreProfileSchema: true,
			Tools:               []string{"read_file"},
		},
	}, func(subagent.TaskEvent) {})
	if err != nil {
		t.Fatalf("IgnoreProfileSchema execution failed: %v", err)
	}
	if res2.SchemaErr != "" {
		t.Fatalf("expected empty SchemaErr when IgnoreProfileSchema=true, got %q", res2.SchemaErr)
	}
	if res2.Result != "plain text review without json" {
		t.Fatalf("Result = %q, want plain text", res2.Result)
	}
}

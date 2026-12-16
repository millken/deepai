package chat

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/millken/deepai/pkg/llm"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools"
	"github.com/millken/deepai/pkg/tools/builtin"
)

// captureModelProvider records the model and reasoning effort of every
// outbound request so a test can tell which alias a workflow actor ran on.
type captureModelProvider struct {
	mu      sync.Mutex
	models  []string
	efforts []string
}

func (p *captureModelProvider) Chat(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	p.mu.Lock()
	p.models = append(p.models, req.Model)
	p.efforts = append(p.efforts, req.ReasoningEffort)
	p.mu.Unlock()
	return llm.ChatResponse{Message: models.Message{Role: models.RoleAI, Content: "done"}}, nil
}

func (p *captureModelProvider) Stream(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	resp, err := p.Chat(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan llm.StreamChunk, 2)
	ch <- llm.StreamChunk{Delta: resp.Message.Content}
	ch <- llm.StreamChunk{Done: true}
	close(ch)
	return ch, nil
}

// TestWorkflowRun_RolesFollowCurrentModel pins that after a /model switch,
// `/workflow run` actors without an explicit `model:` run on the REPL's
// current alias — the same alias its context window / effort / temperature
// are resolved from — instead of the registry default.
func TestWorkflowRun_RolesFollowCurrentModel(t *testing.T) {
	workDir := t.TempDir()
	wfDir := filepath.Join(workDir, ".deepai", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := `/* deepai-workflow
name: follow
description: actor model follows REPL
*/
const Worker = defineAgent("worker", {});
workflow(async () => {
  await Worker.spawn("w1").ask("hi");
});
`
	if err := os.WriteFile(filepath.Join(wfDir, "follow.dwf.js"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}

	reg, err := llm.NewModelRegistry([]llm.ModelDef{
		{Name: "base", Provider: "openai", Model: "model-a", ContextWindow: 128_000},
		{Name: "big", Provider: "openai", Model: "model-b", ContextWindow: 1_000_000, Effort: "high"},
	}, "base")
	if err != nil {
		t.Fatalf("NewModelRegistry: %v", err)
	}
	prov := &captureModelProvider{}
	reg.InjectProvider("openai", "", "", prov)

	toolReg := tools.NewRegistry()
	if err := toolReg.Register(builtin.ReadFileTool()); err != nil {
		t.Fatal(err)
	}

	ui := &mockUI{}
	r := &ChatRepl{
		cfg:          ReplConfig{WorkDir: workDir, ModelRegistry: reg, ToolRegistry: toolReg},
		ui:           ui,
		currentModel: "big", // as if the user ran `/model big`
	}

	r.handleWorkflowCommand(context.Background(), "run follow")
	if last := ui.infoMsgs[len(ui.infoMsgs)-1]; !strings.Contains(last, "outcome=ok") {
		t.Fatalf("run did not succeed: %s", last)
	}

	prov.mu.Lock()
	defer prov.mu.Unlock()
	if len(prov.models) == 0 {
		t.Fatal("actor never called the provider")
	}
	for i, m := range prov.models {
		if m != "model-b" {
			t.Fatalf("request #%d model = %q, want model-b (current alias), not the registry default", i+1, m)
		}
		if prov.efforts[i] != "high" {
			t.Fatalf("request #%d effort = %q, want %q from the current alias", i+1, prov.efforts[i], "high")
		}
	}
}

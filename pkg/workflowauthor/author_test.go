package workflowauthor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/millken/deepai/pkg/agent"
	"github.com/millken/deepai/pkg/llm"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/workflow"
)

func TestMain(m *testing.M) {
	os.Unsetenv("DEEPAI_TOKEN_METRICS")
	os.Unsetenv("DEEPAI_TOKEN_AGING")
	os.Unsetenv(agent.EnvMaxOutputTokens)
	os.Unsetenv(agent.EnvStreamIdleTimeout)
	os.Exit(m.Run())
}

func TestResolveAuthorOutputPath_BoundsAndSuffix(t *testing.T) {
	workDir := t.TempDir()
	wfDir := workflow.WorkflowDir(workDir)
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realWfDir, err := filepath.EvalSymlinks(wfDir)
	if err != nil {
		realWfDir = wfDir
	}

	got, err := resolveAuthorOutputPath(workDir, wfDir, realWfDir, "bug-hunt.dwf.js")
	if err != nil {
		t.Fatalf("relative filename failed: %v", err)
	}
	if want := filepath.Join(wfDir, "bug-hunt.dwf.js"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	got2, err := resolveAuthorOutputPath(workDir, wfDir, realWfDir, ".deepai/workflows/bug-hunt.dwf.js")
	if err != nil || got2 != filepath.Join(wfDir, "bug-hunt.dwf.js") {
		t.Fatalf("repo-relative path = %q, err=%v", got2, err)
	}

	for _, bad := range []string{"../escape.dwf.js", "/tmp/evil.dwf.js", "not-a-workflow.js"} {
		if p, err := resolveAuthorOutputPath(workDir, wfDir, realWfDir, bad); err == nil {
			t.Errorf("expected error for %q, got %q", bad, p)
		}
	}
}

func TestLocateAuthoredWorkflow_IgnoresStaleFiles(t *testing.T) {
	workDir := t.TempDir()
	wfDir := workflow.WorkflowDir(workDir)
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(wfDir, "old.dwf.js")
	if err := os.WriteFile(stale, []byte("workflow(async () => {});\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(stale, past, past)

	snap := snapshotWorkflowFiles(wfDir)
	start := time.Now()

	if p, err := locateAuthoredWorkflow(wfDir, "", snap, start); err == nil {
		t.Fatalf("expected error when no new file written, got %q", p)
	}
	if p, err := locateAuthoredWorkflow(wfDir, stale, snap, start); err == nil {
		t.Fatalf("expected error when target file was not updated, got %q", p)
	}

	fresh := filepath.Join(wfDir, "new.dwf.js")
	if err := os.WriteFile(fresh, []byte("workflow(async () => {});\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := locateAuthoredWorkflow(wfDir, "", snap, start)
	if err != nil || got != fresh {
		t.Fatalf("locateAuthoredWorkflow = %q, err=%v, want %q", got, err, fresh)
	}
}

type captureMaxTokensProvider struct {
	gotMaxTokens []*int
	writeTarget  string
	called       int
}

func (p *captureMaxTokensProvider) Chat(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	p.called++
	p.gotMaxTokens = append(p.gotMaxTokens, req.MaxTokens)
	if p.called == 1 && p.writeTarget != "" {
		_ = os.WriteFile(p.writeTarget, []byte("workflow(async () => {});\n"), 0o644)
	}
	return llm.ChatResponse{
		Message: models.Message{Role: models.RoleAI, Content: "done"},
	}, nil
}

func (p *captureMaxTokensProvider) Stream(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamChunk, error) {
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

func TestAuthor_ForwardsResolvedMaxOutputTokens(t *testing.T) {
	t.Setenv(agent.EnvMaxOutputTokens, "32768")
	workDir := t.TempDir()
	outPath := filepath.Join(workflow.WorkflowDir(workDir), "smoke.dwf.js")

	prov := &captureMaxTokensProvider{writeTarget: outPath}
	reg := llm.NewSingleModelRegistry("mock", "mock-model", "")
	reg.InjectProvider("mock", "", "", prov)

	res, err := Author(context.Background(), AuthorConfig{
		WorkDir:       workDir,
		ModelRegistry: reg,
		OutputPath:    "smoke.dwf.js",
		Goal:          "create a smoke workflow",
	})
	if err != nil {
		t.Fatalf("Author failed: %v", err)
	}
	if res.OutputPath != outPath {
		t.Fatalf("OutputPath = %q, want %q", res.OutputPath, outPath)
	}
	if len(prov.gotMaxTokens) == 0 {
		t.Fatal("provider was never called")
	}
	for i, got := range prov.gotMaxTokens {
		if got == nil || *got != 32768 {
			t.Fatalf("request #%d MaxTokens = %v, want 32768", i+1, got)
		}
	}
}

func TestAuthor_RejectsInvalidDefineAgent(t *testing.T) {
	workDir := t.TempDir()
	outPath := filepath.Join(workflow.WorkflowDir(workDir), "bad.dwf.js")

	badProv := &writeScriptProvider{
		target: outPath,
		script: "defineAgent(\"x\", { type: \"nonexistent-agent-type\" });\nworkflow(async () => {});\n",
	}
	reg := llm.NewSingleModelRegistry("mock", "mock-model", "")
	reg.InjectProvider("mock", "", "", badProv)

	_, err := Author(context.Background(), AuthorConfig{
		WorkDir:       workDir,
		ModelRegistry: reg,
		OutputPath:    "bad.dwf.js",
		Goal:          "create an invalid workflow",
	})
	if err == nil || !strings.Contains(err.Error(), "unknown agent_type") {
		t.Fatalf("expected unknown agent_type validation error, got: %v", err)
	}
}

type writeScriptProvider struct {
	target string
	script string
	called int
}

func (p *writeScriptProvider) Chat(_ context.Context, _ llm.ChatRequest) (llm.ChatResponse, error) {
	p.called++
	if p.called == 1 {
		_ = os.WriteFile(p.target, []byte(p.script), 0o644)
	}
	return llm.ChatResponse{
		Message: models.Message{Role: models.RoleAI, Content: "done"},
	}, nil
}

func (p *writeScriptProvider) Stream(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamChunk, error) {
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

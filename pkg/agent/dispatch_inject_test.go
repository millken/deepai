package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/runcode"
	"github.com/millken/deepai/pkg/tools"
	builtin "github.com/millken/deepai/pkg/tools/builtin"
)

func probeRegistry(seen **tools.Dispatch) *tools.Registry {
	reg := tools.NewRegistry()
	_ = reg.Register(models.Tool{
		Name:         "probe",
		ParallelSafe: true,
		Handler: func(ctx context.Context, c models.ToolCall) (models.ToolResult, error) {
			*seen = tools.DispatchFromContext(ctx)
			return models.ToolResult{CallID: c.ID, ToolName: c.Name, Status: models.CallStatusCompleted, Content: "ok"}, nil
		},
	})
	return reg
}

// Criterion 8: runOneTool must inject the agent's CURRENT tool registry so a
// nested executor (run_code) mirrors the live capability set at call time.
func TestRunOneToolInjectsDispatch(t *testing.T) {
	var seen *tools.Dispatch
	reg := probeRegistry(&seen)
	a := &Agent{tools: reg, maxToolConcurrency: 7}

	res := a.runOneTool(context.Background(), "s1", models.ToolCall{ID: "c1", Name: "probe"})
	if res.Status != models.CallStatusCompleted {
		t.Fatalf("probe status = %s, want completed", res.Status)
	}
	if seen == nil {
		t.Fatal("DispatchFromContext inside nested handler: nil, want non-nil")
	}
	if seen.Registry != reg {
		t.Error("Dispatch.Registry is not the agent's a.tools pointer")
	}
	if seen.MaxConcurrency != 7 {
		t.Errorf("Dispatch.MaxConcurrency = %d, want 7 (a.maxToolConcurrency)", seen.MaxConcurrency)
	}
}

// Criterion 8, plan-mode half: after a.tools is swapped for a restricted set
// (what enterPlanMode does via RestrictTo, plan.go), the dispatch seen by a
// nested handler is the RESTRICTED registry — the injection reads a.tools at
// call time, not a closure captured at registration.
func TestRunOneToolDispatchMirrorsRestrictedRegistry(t *testing.T) {
	var seen *tools.Dispatch
	full := probeRegistry(&seen)
	_ = full.Register(models.Tool{
		Name: "edit_file",
		Handler: func(ctx context.Context, c models.ToolCall) (models.ToolResult, error) {
			return models.ToolResult{CallID: c.ID, ToolName: c.Name}, nil
		},
	})
	restricted := full.RestrictTo([]string{"probe"})
	a := &Agent{tools: restricted, maxToolConcurrency: 4}

	res := a.runOneTool(context.Background(), "s1", models.ToolCall{ID: "c1", Name: "probe"})
	if res.Status != models.CallStatusCompleted {
		t.Fatalf("probe status = %s, want completed", res.Status)
	}
	if seen == nil || seen.Registry != restricted {
		t.Errorf("Dispatch.Registry under restricted a.tools: %v, want the restricted registry", seen)
	}
}

// Without injection the legacy ctx carries no dispatch — the mirror is absent,
// run_code must refuse rather than guess.
func TestDispatchFromContextAbsentByDefault(t *testing.T) {
	if d := tools.DispatchFromContext(context.Background()); d != nil {
		t.Errorf("DispatchFromContext on plain ctx = %v, want nil", d)
	}
}

// Criterion 26, agent side: the offload preview keeps the tail of the result —
// run_code's single trailing writes: line must survive it.
func TestOffloadPreviewKeepsWritesLine(t *testing.T) {
	var b strings.Builder
	b.WriteString(strings.Repeat("x", 64*1024) + "\n")
	for i := 0; i < 40; i++ {
		b.WriteString("filler line to push the head out of the preview window\n")
	}
	b.WriteString("run_code ok — 3 tool calls in 0.1s\n")
	b.WriteString("writes: edit_file pkg/tools/builtin/grep.go [completed]")
	tail := offloadPreview(b.String())
	if !strings.Contains(tail, "writes: edit_file pkg/tools/builtin/grep.go [completed]") {
		t.Errorf("offloadPreview dropped the writes: line:\n%q", tail)
	}
	if !strings.HasSuffix(tail, "[completed]") {
		t.Errorf("writes: line not the final content, got tail %q", tail[len(tail)-80:])
	}
}

func TestRunCodeLargeReturnOffloadsAndRecalls(t *testing.T) {
	offloadDir := filepath.Join(t.TempDir(), "offload")
	reg := tools.NewRegistry()
	_ = reg.Register(runcode.RunCodeTool())
	_ = reg.Register(builtin.RecallOutputTool(offloadDir))
	a := New(AgentConfig{
		LLMProvider: &captureProvider{},
		Tools:       reg,
		Model:       "m",
		OffloadDir:  offloadDir,
	})

	res := a.runOneTool(context.Background(), "s", models.ToolCall{
		ID:     "rc_big_ret",
		Name:   "run_code",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"script": `
				const items = [];
				for (let i = 0; i < 950; i++) {
					items.push({ idx: i, note: "structured aggregation entry number " + i + " padding_xxxxx" });
				}
				return { total: items.length, items };
			`,
		},
	})
	if res.Status != models.CallStatusCompleted {
		t.Fatalf("run_code status=%s err=%q", res.Status, res.Error)
	}
	if !a.offloadIfNeeded(&res, offloadDir) {
		t.Fatalf("expected >64 KiB run_code return to offload; len=%d", len(res.Content))
	}
	if !strings.Contains(res.Content, "ref: rc_big_ret") || !strings.HasSuffix(strings.TrimSpace(res.Content), "writes: none") {
		t.Fatalf("offload stub missing ref or trailing writes line:\n%s", res.Content)
	}

	recalled1 := a.runOneTool(context.Background(), "s", models.ToolCall{
		ID:        "recall_1",
		Name:      "recall_output",
		Status:    models.CallStatusPending,
		Arguments: map[string]any{"ref": "rc_big_ret", "limit": float64(65536)},
	})
	if recalled1.Status != models.CallStatusCompleted {
		t.Fatalf("recall_output page 1 failed: %s", recalled1.Error)
	}
	recalled2 := a.runOneTool(context.Background(), "s", models.ToolCall{
		ID:        "recall_2",
		Name:      "recall_output",
		Status:    models.CallStatusPending,
		Arguments: map[string]any{"ref": "rc_big_ret", "offset": float64(65536), "limit": float64(65536)},
	})
	if recalled2.Status != models.CallStatusCompleted {
		t.Fatalf("recall_output page 2 failed: %s", recalled2.Error)
	}
	combined := recalled1.Content + recalled2.Content
	if !strings.Contains(combined, `"idx":949`) || strings.Contains(combined, "[truncated:") {
		t.Fatalf("recalled output lost tail items or was pre-truncated:\n%s", recalled2.Content[max(0, len(recalled2.Content)-200):])
	}
}

func TestRunCodeMultiReadOnlyQuotaAndWriteGate(t *testing.T) {
	workDir := t.TempDir()
	offloadDir := filepath.Join(t.TempDir(), "offload")
	chunk := strings.Repeat("func sampleLineForQuotaTest() int { return 42 }\n", 1020) // ~49 KiB per file (with line numbers ~53 KiB)
	fileA := filepath.Join(workDir, "a.go")
	fileB := filepath.Join(workDir, "b.go")
	fileC := filepath.Join(workDir, "c.go")
	for _, p := range []string{fileA, fileB, fileC} {
		if err := os.WriteFile(p, []byte(chunk), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	reg := tools.NewRegistry()
	_ = reg.Register(runcode.RunCodeTool())
	_ = reg.Register(builtin.ReadFileTool())
	_ = reg.Register(builtin.BashTool())
	a := New(AgentConfig{
		LLMProvider: &captureProvider{},
		Tools:       reg,
		Model:       "m",
		OffloadDir:  offloadDir,
		WorkDir:     workDir,
	})

	// 1. Pure multi-call read-only script (~95 KiB, between 64 KiB and 128 KiB) stays in-context without offloading or truncation.
	readRes := a.runOneTool(context.Background(), "s", models.ToolCall{
		ID:     "rc_multi_read",
		Name:   "run_code",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"script": fmt.Sprintf(`
				const [ra, rb] = await Promise.all([
					tools.read_file({ path: %q }),
					tools.read_file({ path: %q }),
				]);
				return ra.text + "\n" + rb.text;
			`, fileA, fileB),
		},
	})
	if readRes.Status != models.CallStatusCompleted {
		t.Fatalf("multi-read status=%s err=%q", readRes.Status, readRes.Error)
	}
	if len(readRes.Content) <= offloadThresholdBytes || len(readRes.Content) > maxToolContentBytes {
		t.Fatalf("expected payload in (64 KiB, 128 KiB], got %d bytes", len(readRes.Content))
	}
	if a.offloadIfNeeded(&readRes, offloadDir) {
		t.Fatalf("pure multi-read run_code (%d bytes <= 128 KiB) should NOT offload", len(readRes.Content))
	}
	if stored := toolMessageContent(readRes); stored != readRes.Content {
		t.Fatalf("toolMessageContent truncated in-quota multi-read result: stored=%d, raw=%d", len(stored), len(readRes.Content))
	}

	// 2. Any non-parallel-safe call (e.g. bash) keeps the strict 64 KiB offload threshold.
	mixedRes := a.runOneTool(context.Background(), "s", models.ToolCall{
		ID:     "rc_mixed_bash",
		Name:   "run_code",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"script": fmt.Sprintf(`
				const [ra, rb] = await Promise.all([
					tools.read_file({ path: %q }),
					tools.read_file({ path: %q }),
				]);
				await tools.bash({ command: "true" });
				return ra.text + "\n" + rb.text;
			`, fileA, fileB),
		},
	})
	if mixedRes.Status != models.CallStatusCompleted {
		t.Fatalf("mixed status=%s err=%q", mixedRes.Status, mixedRes.Error)
	}
	if !a.offloadIfNeeded(&mixedRes, offloadDir) {
		t.Fatalf("mixed read+bash run_code (>64 KiB) MUST still offload at 64 KiB")
	}

	// 3. Pure multi-read script exceeding 128 KiB still offloads cleanly so toolMessageContent never loses bytes.
	overRes := a.runOneTool(context.Background(), "s", models.ToolCall{
		ID:     "rc_multi_over",
		Name:   "run_code",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"script": fmt.Sprintf(`
				const [ra, rb, rc] = await Promise.all([
					tools.read_file({ path: %q }),
					tools.read_file({ path: %q }),
					tools.read_file({ path: %q }),
				]);
				return ra.text + "\n" + rb.text + "\n" + rc.text;
			`, fileA, fileB, fileC),
		},
	})
	if overRes.Status != models.CallStatusCompleted {
		t.Fatalf("over-cap status=%s err=%q", overRes.Status, overRes.Error)
	}
	if len(overRes.Content) <= maxToolContentBytes {
		t.Fatalf("expected >128 KiB payload, got %d bytes", len(overRes.Content))
	}
	if !a.offloadIfNeeded(&overRes, offloadDir) {
		t.Fatalf("multi-read run_code >128 KiB MUST offload to disk")
	}
}

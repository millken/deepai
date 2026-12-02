package chat

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/millken/deepai/pkg/llm"
	"github.com/millken/deepai/pkg/models"
)

func TestGrillMe_SlashCommandRegistryAndConflict(t *testing.T) {
	matches := matchSlashCommands("grill")
	if len(matches) != 1 || matches[0].Name != "grill-me" {
		t.Fatalf("matchSlashCommands(grill) = %+v, want [grill-me]", matches)
	}

	help := slashHelpText(nil)
	if !strings.Contains(help, "/grill-me") {
		t.Fatalf("slashHelpText missing /grill-me:\n%s", help)
	}

	dir := t.TempDir()
	cmdDir := filepath.Join(dir, ".deepai", "commands")
	if err := os.MkdirAll(cmdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cmdDir, "grill-me.md"), []byte("custom override"), 0o644); err != nil {
		t.Fatal(err)
	}

	cmds, problems := LoadCommands(dir, nil)
	if _, ok := cmds["grill-me"]; ok {
		t.Fatal("custom grill-me.md should not override builtin /grill-me")
	}
	foundConflict := false
	for _, p := range problems {
		if strings.Contains(p, "grill-me") && strings.Contains(p, "conflicts with builtin") {
			foundConflict = true
			break
		}
	}
	if !foundConflict {
		t.Fatalf("expected builtin conflict warning for grill-me, got problems=%v", problems)
	}
}

func TestBuildGrillMePrompt(t *testing.T) {
	withArgs := buildGrillMePrompt("add redis cache layer")
	for _, want := range []string{"ask_clarification", "write_plan", "exit_plan_mode", "Topic / plan to grill:\nadd redis cache layer"} {
		if !strings.Contains(withArgs, want) {
			t.Errorf("buildGrillMePrompt(args) missing %q", want)
		}
	}

	empty := buildGrillMePrompt("   ")
	if strings.Contains(empty, "Topic / plan to grill:") {
		t.Errorf("buildGrillMePrompt(empty) should not contain topic header")
	}
	if !strings.Contains(empty, "already been discussed") {
		t.Errorf("buildGrillMePrompt(empty) should instruct grilling existing conversation context")
	}
}

type grillMeCaptureProvider struct {
	reqs []llm.ChatRequest
}

func (p *grillMeCaptureProvider) Chat(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, nil
}

func (p *grillMeCaptureProvider) Stream(_ context.Context, req llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	p.reqs = append(p.reqs, req)
	ch := make(chan llm.StreamChunk, 1)
	go func() {
		defer close(ch)
		ch <- llm.StreamChunk{
			Message: &models.Message{Role: models.RoleAI, Content: "interview complete"},
			Done:    true,
			Stop:    "stop",
		}
	}()
	return ch, nil
}

func TestHandleSlashCommand_GrillMe_EntersPlanModeAndRestrictsTools(t *testing.T) {
	prov := &grillMeCaptureProvider{}
	r, ui := newSessionCarryTestRepl(t, prov)

	for _, name := range []string{"read_file", "grep", "glob", "code_map", "ask_clarification", "present_file", "bash", "write_file", "edit_file"} {
		_ = r.cfg.ToolRegistry.Register(models.Tool{
			Name: name,
			Handler: func(context.Context, models.ToolCall) (models.ToolResult, error) {
				return models.ToolResult{Status: models.CallStatusCompleted}, nil
			},
		})
	}

	if r.handleSlashCommand(context.Background(), SlashCommand{Name: "grill-me", Args: "auth refactor"}) {
		t.Fatal("handleSlashCommand(/grill-me) returned exit=true")
	}

	if !r.planMode {
		t.Fatal("r.planMode = false after /grill-me without exit_plan_mode, want true")
	}
	if !ui.statusPlan {
		t.Fatal("UI status planMode = false, want true")
	}
	if len(prov.reqs) != 1 {
		t.Fatalf("provider calls = %d, want 1", len(prov.reqs))
	}

	toolSet := make(map[string]bool, len(prov.reqs[0].Tools))
	for _, td := range prov.reqs[0].Tools {
		toolSet[td.Name] = true
	}
	for _, allowed := range []string{"read_file", "ask_clarification", "write_plan", "exit_plan_mode"} {
		if !toolSet[allowed] {
			t.Errorf("expected tool %q to be available during /grill-me", allowed)
		}
	}
	for _, forbidden := range []string{"bash", "write_file", "edit_file"} {
		if toolSet[forbidden] {
			t.Errorf("forbidden write tool %q was exposed during /grill-me", forbidden)
		}
	}
}

type grillMePlanFinishProvider struct{ calls int }

func (p *grillMePlanFinishProvider) Chat(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, nil
}

func (p *grillMePlanFinishProvider) Stream(_ context.Context, _ llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	p.calls++
	ch := make(chan llm.StreamChunk, 1)
	switch p.calls {
	case 1:
		go func() {
			defer close(ch)
			ch <- llm.StreamChunk{
				ToolCalls: []models.ToolCall{{
					ID:        "c1",
					Name:      "write_plan",
					Arguments: map[string]any{"content": "# Converged Plan\n\n- Decision 1: Keep it simple."},
				}},
				Stop: "tool_calls",
				Done: true,
			}
		}()
	case 2:
		go func() {
			defer close(ch)
			ch <- llm.StreamChunk{
				ToolCalls: []models.ToolCall{{
					ID:        "c2",
					Name:      "exit_plan_mode",
					Arguments: map[string]any{},
				}},
				Stop: "tool_calls",
				Done: true,
			}
		}()
	default:
		go func() {
			defer close(ch)
			ch <- llm.StreamChunk{
				Message: &models.Message{Role: models.RoleAI, Content: "plan approved"},
				Done:    true,
				Stop:    "stop",
			}
		}()
	}
	return ch, nil
}

func TestHandleSlashCommand_GrillMe_ExitPlanModeRestoresStatus(t *testing.T) {
	r, ui := newSessionCarryTestRepl(t, &grillMePlanFinishProvider{})
	ui.askResult = "Yes, proceed"

	r.handleSlashCommand(context.Background(), SlashCommand{Name: "grill-me", Args: "cache design"})

	if r.planMode {
		t.Fatal("r.planMode = true after approved exit_plan_mode, want false")
	}
	if ui.statusPlan {
		t.Fatal("UI status planMode = true after approved exit_plan_mode, want false")
	}
	if r.lastPlanFile == "" {
		t.Fatal("expected plan file to be created under .deepai/plans")
	}
	data, err := os.ReadFile(r.lastPlanFile)
	if err != nil {
		t.Fatalf("read plan file %s: %v", r.lastPlanFile, err)
	}
	if !strings.Contains(string(data), "Converged Plan") {
		t.Fatalf("unexpected plan file content: %q", string(data))
	}
}

type interruptTrackingUI struct {
	*mockUI
	interrupted int
}

func (u *interruptTrackingUI) RenderInterrupted() {
	u.interrupted++
}

type grillMeBlockingProvider struct{}

func (p *grillMeBlockingProvider) Chat(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, nil
}

func (p *grillMeBlockingProvider) Stream(ctx context.Context, _ llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestHandleSlashCommand_GrillMe_InterruptedKeepsPlanMode(t *testing.T) {
	r, baseUI := newSessionCarryTestRepl(t, &grillMeBlockingProvider{})
	baseUI.interruptDuringTask = true
	ui := &interruptTrackingUI{mockUI: baseUI}
	r.ui = ui

	r.handleSlashCommand(context.Background(), SlashCommand{Name: "grill-me", Args: "interrupted topic"})

	if ui.interrupted != 1 {
		t.Fatalf("RenderInterrupted calls = %d, want 1", ui.interrupted)
	}
	if !r.planMode {
		t.Fatal("r.planMode = false after interrupted /grill-me, want true")
	}
	if !baseUI.statusPlan {
		t.Fatal("UI status planMode = false after interrupted /grill-me, want true")
	}
}

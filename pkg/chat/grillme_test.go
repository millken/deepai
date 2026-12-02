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

func TestBuildGrillMePrompts(t *testing.T) {
	if got := buildGrillMeUserMessage("  add redis cache layer  "); got != "/grill-me add redis cache layer" {
		t.Errorf("buildGrillMeUserMessage(args) = %q", got)
	}
	if got := buildGrillMeUserMessage("   "); got != "/grill-me" {
		t.Errorf("buildGrillMeUserMessage(empty) = %q", got)
	}

	withArgs := buildGrillMeSystemPrompt("add redis cache layer")
	for _, want := range []string{"ask_clarification", "write_plan", "exit_plan_mode", "summarize the finalized plan and stop"} {
		if !strings.Contains(withArgs, want) {
			t.Errorf("buildGrillMeSystemPrompt(args) missing %q", want)
		}
	}

	empty := buildGrillMeSystemPrompt("   ")
	if !strings.Contains(empty, "already been discussed") {
		t.Errorf("buildGrillMeSystemPrompt(empty) should instruct grilling existing conversation context")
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

func registerGrillMeTestTools(r *ChatRepl) {
	for _, name := range []string{"read_file", "grep", "glob", "code_map", "ask_clarification", "present_file", "bash", "write_file", "edit_file"} {
		_ = r.cfg.ToolRegistry.Register(models.Tool{
			Name: name,
			Handler: func(context.Context, models.ToolCall) (models.ToolResult, error) {
				return models.ToolResult{Status: models.CallStatusCompleted}, nil
			},
		})
	}
}

func TestHandleSlashCommand_GrillMe_EntersPlanModeAndRestrictsTools(t *testing.T) {
	prov := &grillMeCaptureProvider{}
	r, ui := newSessionCarryTestRepl(t, prov)
	registerGrillMeTestTools(r)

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

	// User message stays concise (for auto-title & history) while rules live in system prompt.
	if len(r.sess.Messages) == 0 || r.sess.Messages[0].Content != "/grill-me auth refactor" {
		t.Fatalf("first saved human message = %+v, want %q", r.sess.Messages, "/grill-me auth refactor")
	}
	if !strings.Contains(prov.reqs[0].SystemPrompt, "ask_clarification") {
		t.Fatalf("system prompt missing grill-me instructions")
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

type grillMePlanFinishProvider struct {
	calls int
	reqs  []llm.ChatRequest
}

func (p *grillMePlanFinishProvider) Chat(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, nil
}

func (p *grillMePlanFinishProvider) Stream(_ context.Context, req llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	p.calls++
	p.reqs = append(p.reqs, req)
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

func TestHandleSlashCommand_GrillMe_ExitPlanModeKeepsTurnReadOnlyAndUnlocksNextTurn(t *testing.T) {
	prov := &grillMePlanFinishProvider{}
	r, ui := newSessionCarryTestRepl(t, prov)
	registerGrillMeTestTools(r)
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

	// Post-approval LLM step in the SAME /grill-me turn must still lack write tools.
	if len(prov.reqs) < 3 {
		t.Fatalf("expected at least 3 provider calls, got %d", len(prov.reqs))
	}
	postApprovalTools := make(map[string]bool)
	for _, td := range prov.reqs[2].Tools {
		postApprovalTools[td.Name] = true
	}
	for _, forbidden := range []string{"bash", "write_file", "edit_file"} {
		if postApprovalTools[forbidden] {
			t.Errorf("write tool %q was unlocked inside the same /grill-me turn after approval", forbidden)
		}
	}

	// Next user turn must have full tool access restored.
	if err := r.runTurn(context.Background(), "implement the approved plan", nil, false); err != nil {
		t.Fatalf("follow-up runTurn failed: %v", err)
	}
	nextTurnTools := make(map[string]bool)
	for _, td := range prov.reqs[len(prov.reqs)-1].Tools {
		nextTurnTools[td.Name] = true
	}
	for _, want := range []string{"bash", "write_file", "edit_file"} {
		if !nextTurnTools[want] {
			t.Errorf("expected write tool %q to be available on the turn after approval", want)
		}
	}
}

type grillMeCrossTurnProvider struct {
	calls int
	reqs  []llm.ChatRequest
}

func (p *grillMeCrossTurnProvider) Chat(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, nil
}

func (p *grillMeCrossTurnProvider) Stream(_ context.Context, req llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	p.calls++
	p.reqs = append(p.reqs, req)
	ch := make(chan llm.StreamChunk, 1)
	switch p.calls {
	case 1:
		// Turn 1: write_plan, then end turn (e.g. model pauses for user reply).
		go func() {
			defer close(ch)
			ch <- llm.StreamChunk{
				ToolCalls: []models.ToolCall{{
					ID:        "t1-c1",
					Name:      "write_plan",
					Arguments: map[string]any{"content": "# Cross-Turn Plan\n\n- Keep one plan file."},
				}},
				Stop: "tool_calls",
				Done: true,
			}
		}()
	case 2:
		go func() {
			defer close(ch)
			ch <- llm.StreamChunk{
				Message: &models.Message{Role: models.RoleAI, Content: "any more constraints?"},
				Done:    true,
				Stop:    "stop",
			}
		}()
	case 3:
		// Turn 2: call exit_plan_mode WITHOUT inline fallback — must read Turn 1's pinned file.
		go func() {
			defer close(ch)
			ch <- llm.StreamChunk{
				ToolCalls: []models.ToolCall{{
					ID:        "t2-c1",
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
				Message: &models.Message{Role: models.RoleAI, Content: "done"},
				Done:    true,
				Stop:    "stop",
			}
		}()
	}
	return ch, nil
}

func TestHandleSlashCommand_GrillMe_CrossTurnPinsPlanFileAndKeepsReadOnlyOnExit(t *testing.T) {
	prov := &grillMeCrossTurnProvider{}
	r, ui := newSessionCarryTestRepl(t, prov)
	registerGrillMeTestTools(r)
	ui.askResult = "Yes, proceed"

	r.handleSlashCommand(context.Background(), SlashCommand{Name: "grill-me", Args: "multi-turn plan"})
	if !r.planMode {
		t.Fatal("r.planMode = false after turn 1, want true")
	}
	firstPlanFile := r.lastPlanFile
	if firstPlanFile == "" {
		t.Fatal("lastPlanFile empty after turn 1")
	}

	// Turn 2: user replies in plan mode; grill-me rules and read-only exit must still hold.
	if err := r.runTurn(context.Background(), "looks good, submit it", nil, false); err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	if r.planMode {
		t.Fatal("r.planMode = true after turn 2 exit_plan_mode approval, want false")
	}
	if r.lastPlanFile != firstPlanFile {
		t.Fatalf("turn 2 opened a different plan file: got %q, want %q", r.lastPlanFile, firstPlanFile)
	}
	entries, err := os.ReadDir(filepath.Join(r.cfg.WorkDir, ".deepai", "plans"))
	if err != nil {
		t.Fatalf("read plans dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("plans dir has %d files, want 1 (cross-turn must reuse pinned plan file)", len(entries))
	}

	// Turn 2 must still carry grill-me system prompt (req 2) and keep write tools disabled after approval (req 3).
	if len(prov.reqs) < 4 {
		t.Fatalf("expected at least 4 provider calls across 2 turns, got %d", len(prov.reqs))
	}
	if !strings.Contains(prov.reqs[2].SystemPrompt, "Interview the user relentlessly") {
		t.Fatal("turn 2 lost grill-me system prompt")
	}
	postApprovalTools := make(map[string]bool)
	for _, td := range prov.reqs[3].Tools {
		postApprovalTools[td.Name] = true
	}
	for _, forbidden := range []string{"bash", "write_file", "edit_file"} {
		if postApprovalTools[forbidden] {
			t.Errorf("write tool %q was unlocked inside turn 2 after cross-turn approval", forbidden)
		}
	}

	// Turn 3: after approval cleared grill-me state, next turn gets full tools without grill-me prompt.
	if err := r.runTurn(context.Background(), "now implement it", nil, false); err != nil {
		t.Fatalf("turn 3 failed: %v", err)
	}
	turn3Req := prov.reqs[len(prov.reqs)-1]
	if strings.Contains(turn3Req.SystemPrompt, "Interview the user relentlessly") {
		t.Fatal("turn 3 still carries grill-me system prompt after plan exit")
	}
	turn3Tools := make(map[string]bool)
	for _, td := range turn3Req.Tools {
		turn3Tools[td.Name] = true
	}
	for _, want := range []string{"bash", "write_file", "edit_file"} {
		if !turn3Tools[want] {
			t.Errorf("expected write tool %q to be available on turn 3 after plan exit", want)
		}
	}
}

func TestUndoLastTurn_ClearsLastPlanFile(t *testing.T) {
	prov := &grillMeCaptureProvider{}
	r, _ := newSessionCarryTestRepl(t, prov)

	r.handleSlashCommand(context.Background(), SlashCommand{Name: "grill-me", Args: "undo test"})
	if r.lastPlanFile == "" {
		t.Fatal("expected lastPlanFile to be set after /grill-me")
	}

	r.undoLastTurn()
	if r.lastPlanFile != "" {
		t.Fatalf("lastPlanFile = %q after /undo, want empty", r.lastPlanFile)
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

package chat

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/millken/deepai/pkg/llm"
	"github.com/millken/deepai/pkg/models"
	builtin "github.com/millken/deepai/pkg/tools/builtin"
)

func TestLearn_SlashCommandRegistryAndConflict(t *testing.T) {
	matches := matchSlashCommands("lear")
	if len(matches) != 1 || matches[0].Name != "learn" {
		t.Fatalf("matchSlashCommands(lear) = %+v, want [learn]", matches)
	}

	help := slashHelpText(nil)
	if !strings.Contains(help, "/learn") {
		t.Fatalf("slashHelpText missing /learn:\n%s", help)
	}

	dir := t.TempDir()
	cmdDir := filepath.Join(dir, ".deepai", "commands")
	if err := os.MkdirAll(cmdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cmdDir, "learn.md"), []byte("custom override"), 0o644); err != nil {
		t.Fatal(err)
	}

	cmds, problems := LoadCommands(dir, nil)
	if _, ok := cmds["learn"]; ok {
		t.Fatal("custom learn.md should not override builtin /learn")
	}
	foundConflict := false
	for _, p := range problems {
		if strings.Contains(p, "learn") && strings.Contains(p, "conflicts with builtin") {
			foundConflict = true
			break
		}
	}
	if !foundConflict {
		t.Fatalf("expected builtin conflict warning for learn, got problems=%v", problems)
	}
}

func TestHandleSlashCommand_Learn_EmptySessionNoArgsSkipsTurn(t *testing.T) {
	prov := &grillMeCaptureProvider{}
	r, ui := newSessionCarryTestRepl(t, prov)

	if r.handleSlashCommand(context.Background(), SlashCommand{Name: "learn", Args: "   "}) {
		t.Fatal("handleSlashCommand(/learn) returned exit=true")
	}
	if len(prov.reqs) != 0 {
		t.Fatalf("provider calls = %d, want 0 on empty session with no args", len(prov.reqs))
	}
	foundHint := false
	for _, msg := range ui.infoMsgs {
		if strings.Contains(msg, "Usage: /learn") {
			foundHint = true
			break
		}
	}
	if !foundHint {
		t.Fatalf("expected usage info message, got %v", ui.infoMsgs)
	}
}

type learnWriteProvider struct {
	calls int
	reqs  []llm.ChatRequest
	note  string
}

func (p *learnWriteProvider) Chat(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, nil
}

func (p *learnWriteProvider) Stream(_ context.Context, req llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	p.calls++
	p.reqs = append(p.reqs, req)
	ch := make(chan llm.StreamChunk, 1)
	switch p.calls {
	case 1:
		go func() {
			defer close(ch)
			ch <- llm.StreamChunk{
				ToolCalls: []models.ToolCall{{
					ID:        "l1",
					Name:      "memory_file",
					Arguments: map[string]any{"action": "read"},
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
					ID:        "l2",
					Name:      "memory_file",
					Arguments: map[string]any{"action": "write", "content": "## Testing\n- " + p.note + "\n"},
				}},
				Stop: "tool_calls",
				Done: true,
			}
		}()
	default:
		go func() {
			defer close(ch)
			ch <- llm.StreamChunk{
				Message: &models.Message{Role: models.RoleAI, Content: "saved to MEMORY.md"},
				Done:    true,
				Stop:    "stop",
			}
		}()
	}
	return ch, nil
}

func TestHandleSlashCommand_Learn_UpdatesMemoryFileAndPreservesPlanState(t *testing.T) {
	const note = "Run integration tests with: go test -tags=integration ./..."
	prov := &learnWriteProvider{note: note}
	r, ui := newSessionCarryTestRepl(t, prov)
	registerGrillMeTestTools(r)
	if err := r.cfg.ToolRegistry.Register(builtin.MemoryFileTool(r.cfg.WorkDir)); err != nil {
		t.Fatalf("register memory_file: %v", err)
	}

	// Simulate running /learn mid-plan-mode: plan state must survive intact.
	r.planMode = true
	r.lastPlanFile = filepath.Join(r.cfg.WorkDir, ".deepai", "plans", "pinned.md")
	r.turnSystemPrompt = "PINNED_PLAN_PROMPT"

	r.handleSlashCommand(context.Background(), SlashCommand{Name: "learn", Args: note})

	if !r.planMode || !ui.statusPlan {
		t.Fatalf("planMode after /learn = (%v, ui=%v), want (true, true)", r.planMode, ui.statusPlan)
	}
	if !strings.HasSuffix(r.lastPlanFile, "pinned.md") {
		t.Fatalf("lastPlanFile after /learn = %q, want pinned.md preserved", r.lastPlanFile)
	}
	if r.turnSystemPrompt != "PINNED_PLAN_PROMPT" {
		t.Fatalf("turnSystemPrompt after /learn = %q, want PINNED_PLAN_PROMPT", r.turnSystemPrompt)
	}

	// Verify tool scoping during /learn: memory_file + read_file allowed; bash/edit_file/write_file excluded.
	if len(prov.reqs) < 3 {
		t.Fatalf("provider calls = %d, want 3", len(prov.reqs))
	}
	learnTools := make(map[string]bool)
	for _, td := range prov.reqs[0].Tools {
		learnTools[td.Name] = true
	}
	for _, want := range []string{"memory_file", "read_file", "grep"} {
		if !learnTools[want] {
			t.Errorf("expected tool %q to be available during /learn", want)
		}
	}
	for _, forbidden := range []string{"bash", "edit_file", "write_file", "enter_plan_mode"} {
		if learnTools[forbidden] {
			t.Errorf("forbidden tool %q was exposed during /learn", forbidden)
		}
	}

	// Verify .deepai/MEMORY.md landed on disk and rides subsequent turn injections.
	data, err := os.ReadFile(filepath.Join(r.cfg.WorkDir, ".deepai", "MEMORY.md"))
	if err != nil {
		t.Fatalf("read MEMORY.md: %v", err)
	}
	if !strings.Contains(string(data), note) {
		t.Fatalf("MEMORY.md = %q, want %q", string(data), note)
	}

	r.planMode = false
	r.turnSystemPrompt = ""
	if err := r.runTurn(context.Background(), "run the tests", nil, false); err != nil {
		t.Fatalf("follow-up turn: %v", err)
	}
	lastReq := prov.reqs[len(prov.reqs)-1]
	tailMsg := lastReq.Messages[len(lastReq.Messages)-1].Content
	if !strings.Contains(tailMsg, note) {
		t.Fatalf("follow-up turn injection missing learned note:\n%s", tailMsg)
	}
}

func TestHandleSlashCommand_Learn_AutoDistillsFromConversationWhenNoArgs(t *testing.T) {
	prov := &grillMeCaptureProvider{}
	r, _ := newSessionCarryTestRepl(t, prov)
	if err := r.cfg.ToolRegistry.Register(builtin.MemoryFileTool(r.cfg.WorkDir)); err != nil {
		t.Fatalf("register memory_file: %v", err)
	}
	r.sess.Messages = []models.Message{
		{Role: models.RoleHuman, Content: "do not use sed -i on macOS without backup"},
		{Role: models.RoleAI, Content: "understood"},
	}

	r.handleSlashCommand(context.Background(), SlashCommand{Name: "learn", Args: ""})

	if len(prov.reqs) != 1 {
		t.Fatalf("provider calls = %d, want 1", len(prov.reqs))
	}
	if !strings.Contains(prov.reqs[0].SystemPrompt, "review this conversation history and distill durable project lessons") {
		t.Fatalf("auto-distill prompt missing from system prompt:\n%s", prov.reqs[0].SystemPrompt)
	}
}

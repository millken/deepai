package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools"
)

// TestT5c_GeneralPromptNoFileOpDup guards T5c: the general-purpose base prompt
// must not re-state the file-operation routing that BuildSystemPrompt appends.
func TestT5c_GeneralPromptNoFileOpDup(t *testing.T) {
	if strings.Contains(generalPurposeSystemPrompt, "Tool preference") ||
		strings.Contains(generalPurposeSystemPrompt, "read_file (not") {
		t.Errorf("generalPurposeSystemPrompt still duplicates the file-op rule: %q", generalPurposeSystemPrompt)
	}
}

// TestT5c_FileOpRuleAppendedWhenToolsPresent: an agent with file tools still
// gets the authoritative file-operation rule exactly once.
func TestT5c_FileOpRuleAppendedWhenToolsPresent(t *testing.T) {
	reg := tools.NewRegistry()
	for _, tool := range builtinFileToolsForTest() {
		_ = reg.Register(tool)
	}
	a := New(AgentConfig{LLMProvider: &captureProvider{}, Tools: reg, Model: "m"})

	sp := a.BuildSystemPrompt()
	if got := strings.Count(sp, "File-operation rule:"); got != 1 {
		t.Errorf("file-op rule count = %d, want exactly 1:\n%s", got, sp)
	}
}

// TestT5c_FileOpRuleOmittedWithoutFileTools: a tool-less agent must not carry the
// ~400-char rule referencing tools it doesn't have.
func TestT5c_FileOpRuleOmittedWithoutFileTools(t *testing.T) {
	a := New(AgentConfig{LLMProvider: &captureProvider{}, Tools: tools.NewRegistry(), Model: "m"})

	sp := a.BuildSystemPrompt()
	if strings.Contains(sp, "File-operation rule:") {
		t.Errorf("agent without read_file should not carry the file-op rule:\n%s", sp)
	}
}

// TestT5c_FileOpRulePresentWithAnyFileTool: an agent with edit_file but NOT
// read_file must still get the rule — it's what steers the model away from
// bash sed -i for edits.
func TestT5c_FileOpRulePresentWithAnyFileTool(t *testing.T) {
	reg := tools.NewRegistry()
	_ = reg.Register(models.Tool{
		Name: "edit_file",
		Handler: func(ctx context.Context, c models.ToolCall) (models.ToolResult, error) {
			return models.ToolResult{}, nil
		},
	})
	a := New(AgentConfig{LLMProvider: &captureProvider{}, Tools: reg, Model: "m"})

	sp := a.BuildSystemPrompt()
	if !strings.Contains(sp, "File-operation rule:") {
		t.Errorf("agent with edit_file (sans read_file) must still carry the file-op rule:\n%s", sp)
	}
}

// TestPlanMode_IncludesCodeMap guards that the exploration-first tool survives
// the plan-mode restriction (it's advertised as "use FIRST when exploring").
func TestPlanMode_IncludesCodeMap(t *testing.T) {
	found := false
	for _, name := range planToolNames {
		if name == "code_map" {
			found = true
		}
	}
	if !found {
		t.Error("planToolNames must include code_map")
	}
}

// TestTeamDelegation_InjectedWithTaskToolAndCatalog: a top-level agent with the
// task tool and a non-empty catalog gets the delegation prompt with the catalog
// rendered dynamically.
func TestTeamDelegation_InjectedWithTaskToolAndCatalog(t *testing.T) {
	reg := tools.NewRegistry()
	_ = reg.Register(models.Tool{
		Name: "task",
		Handler: func(ctx context.Context, c models.ToolCall) (models.ToolResult, error) {
			return models.ToolResult{}, nil
		},
	})
	a := New(AgentConfig{
		LLMProvider:  &captureProvider{},
		Tools:        reg,
		Model:        "m",
		AgentCatalog: []AgentInfo{{Type: "coder", Description: "writes code"}},
	})

	sp := a.BuildSystemPrompt()
	if !strings.Contains(sp, "Team Delegation") {
		t.Errorf("delegation prompt missing:\n%s", sp)
	}
	if !strings.Contains(sp, "coder") {
		t.Errorf("catalog entry 'coder' not rendered:\n%s", sp)
	}
	if !strings.Contains(sp, "## Parallel delegation") {
		t.Errorf("delegation prompt missing '## Parallel delegation' section:\n%s", sp)
	}
}

// TestTeamDelegation_MentionsContextFiles is the RED test for M2-4: the "How
// to delegate" section must tell the model to pass needed files via
// context_files instead of pasting their contents into the prompt.
func TestTeamDelegation_MentionsContextFiles(t *testing.T) {
	if !strings.Contains(delegationStrategy, "context_files") {
		t.Errorf("delegationStrategy missing a context_files mention:\n%s", delegationStrategy)
	}
}

// TestTeamDelegation_OmittedForSubagent: NonInteractive agents (sub-agents) must
// not get the delegation prompt — they can't spawn their own sub-agents.
func TestTeamDelegation_OmittedForSubagent(t *testing.T) {
	reg := tools.NewRegistry()
	_ = reg.Register(models.Tool{
		Name: "task",
		Handler: func(ctx context.Context, c models.ToolCall) (models.ToolResult, error) {
			return models.ToolResult{}, nil
		},
	})
	a := New(AgentConfig{
		LLMProvider:    &captureProvider{},
		Tools:          reg,
		Model:          "m",
		NonInteractive: true,
		AgentCatalog:   []AgentInfo{{Type: "coder", Description: "writes code"}},
	})

	sp := a.BuildSystemPrompt()
	if strings.Contains(sp, "Team Delegation") {
		t.Errorf("sub-agent should not get delegation prompt:\n%s", sp)
	}
}

// TestTeamDelegation_OmittedWithoutTaskTool: no task tool → no delegation prompt,
// even for interactive agents with a catalog.
func TestTeamDelegation_OmittedWithoutTaskTool(t *testing.T) {
	a := New(AgentConfig{
		LLMProvider:  &captureProvider{},
		Tools:        tools.NewRegistry(),
		Model:        "m",
		AgentCatalog: []AgentInfo{{Type: "coder", Description: "writes code"}},
	})

	sp := a.BuildSystemPrompt()
	if strings.Contains(sp, "Team Delegation") {
		t.Errorf("agent without task tool should not get delegation prompt:\n%s", sp)
	}
}

// TestTeamDelegation_OmittedWithEmptyCatalog: task tool present but no agents to
// delegate to → skip the prompt (saves tokens, avoids advertising nothing).
func TestTeamDelegation_OmittedWithEmptyCatalog(t *testing.T) {
	reg := tools.NewRegistry()
	_ = reg.Register(models.Tool{
		Name: "task",
		Handler: func(ctx context.Context, c models.ToolCall) (models.ToolResult, error) {
			return models.ToolResult{}, nil
		},
	})
	a := New(AgentConfig{
		LLMProvider: &captureProvider{},
		Tools:       reg,
		Model:       "m",
	})

	sp := a.BuildSystemPrompt()
	if strings.Contains(sp, "Team Delegation") {
		t.Errorf("agent with empty catalog should not get delegation prompt:\n%s", sp)
	}
}

// TestTeamDelegation_OmittedInPlanMode: plan mode replaces a.tools with
// planToolNames (no task), so the delegation prompt must not appear. This
// prevents using sub-agents to bypass plan-mode file restrictions.
func TestTeamDelegation_OmittedInPlanMode(t *testing.T) {
	reg := tools.NewRegistry()
	_ = reg.Register(models.Tool{
		Name: "task",
		Handler: func(ctx context.Context, c models.ToolCall) (models.ToolResult, error) {
			return models.ToolResult{}, nil
		},
	})
	for _, n := range planToolNames {
		_ = reg.Register(models.Tool{
			Name: n,
			Handler: func(ctx context.Context, c models.ToolCall) (models.ToolResult, error) {
				return models.ToolResult{}, nil
			},
		})
	}
	a := New(AgentConfig{
		LLMProvider:  &captureProvider{},
		Tools:        reg,
		Model:        "m",
		PlanMode:     true,
		AgentCatalog: []AgentInfo{{Type: "coder", Description: "writes code"}},
	})

	sp := a.BuildSystemPrompt()
	if strings.Contains(sp, "Team Delegation") {
		t.Errorf("plan mode must not show delegation prompt:\n%s", sp)
	}
}

// TestSelectSubagentTools_NoSelectorsFiltersTask: no selectors is the
// intentional "no restriction" path — all tools minus task (to prevent
// unbounded sub-agent recursion), never an error.
func TestSelectSubagentTools_NoSelectorsFiltersTask(t *testing.T) {
	tools := []models.Tool{
		{Name: "bash"},
		{Name: "task"},
		{Name: "read_file"},
	}

	got, err := selectSubagentTools(tools, nil)
	if err != nil {
		t.Fatalf("no-selectors must not error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected all tools minus task (2), got %v", got)
	}
	for _, tt := range got {
		if tt.Name == "task" {
			t.Error("task tool should be filtered in no-selectors fallback")
		}
	}
}

// TestSelectSubagentTools_NoMatchErrors: selectors that match nothing must
// hard-error instead of silently widening to all tools — a typo'd tools list
// must narrow privileges, never escalate them.
func TestSelectSubagentTools_NoMatchErrors(t *testing.T) {
	tools := []models.Tool{
		{Name: "bash"},
		{Name: "task"},
		{Name: "read_file"},
	}

	got, err := selectSubagentTools(tools, []string{"nonexistent_tool"})
	if err == nil {
		t.Fatalf("expected error for no-match selectors, got tools=%v", got)
	}
	if got != nil {
		t.Errorf("expected nil tools on error, got %v", got)
	}
	if !strings.Contains(err.Error(), "nonexistent_tool") {
		t.Errorf("error should mention the unmatched selector: %v", err)
	}
}

// TestSelectSubagentTools_TaskOnlySelectorClarifiesUnavailability: "task" is
// always stripped from the candidate tool list before matching (subagents
// never recurse into further subagents), so a tools list of exactly ["task"]
// can never match — but the plain no-match error naming "task" verbatim reads
// as if the tool is merely missing/mistyped, not that it is categorically
// unavailable to subagents. The error must say so explicitly.
func TestSelectSubagentTools_TaskOnlySelectorClarifiesUnavailability(t *testing.T) {
	tools := []models.Tool{
		{Name: "bash"},
		{Name: "task"},
		{Name: "read_file"},
	}

	got, err := selectSubagentTools(tools, []string{"task"})
	if err == nil {
		t.Fatalf("expected error for selectors == [\"task\"], got tools=%v", got)
	}
	if got != nil {
		t.Errorf("expected nil tools on error, got %v", got)
	}
	if !strings.Contains(err.Error(), "task") {
		t.Errorf("error should mention the unmatched selector %q: %v", "task", err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "unavailable to subagent") {
		t.Errorf("error should clarify that task is unavailable to subagents, got: %v", err)
	}
}

// TestSelectSubagentTools_DocumentSelectorYieldsDocxToolsOnly guards the
// document-editor profile's tool-selection path (design
// docs/DOCX_TOOLS_DESIGN.md §6): the "document" selector is a Groups entry
// (pkg/tools/builtin/docx.go carries Groups: {"builtin", "document"} on both
// docx_read and docx_edit), not a tool name, so it must select exactly those
// two tools and nothing else — in particular not every "builtin"-grouped
// tool, which would defeat the whole point of a restricted profile.
func TestSelectSubagentTools_DocumentSelectorYieldsDocxToolsOnly(t *testing.T) {
	tools := []models.Tool{
		{Name: "docx_read", Groups: []string{"builtin", "document"}},
		{Name: "docx_edit", Groups: []string{"builtin", "document"}},
		{Name: "bash", Groups: []string{"builtin"}},
		{Name: "read_file", Groups: []string{"builtin", "file_ops"}},
		{Name: "task"},
	}

	got, err := selectSubagentTools(tools, []string{"document"})
	if err != nil {
		t.Fatalf("selectSubagentTools(document) error = %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("selectSubagentTools(document) = %v, want exactly [docx_read, docx_edit]", got)
	}
	names := map[string]bool{}
	for _, tt := range got {
		names[tt.Name] = true
	}
	if !names["docx_read"] || !names["docx_edit"] {
		t.Fatalf("selectSubagentTools(document) = %v, want exactly [docx_read, docx_edit]", got)
	}
}

// builtinFileToolsForTest registers a minimal read_file so BuildSystemPrompt's
// tool gate fires, without importing the builtin package (avoids an import cycle
// risk in agent tests).
func builtinFileToolsForTest() []models.Tool {
	return []models.Tool{{
		Name: "read_file",
		Handler: func(ctx context.Context, c models.ToolCall) (models.ToolResult, error) {
			return models.ToolResult{}, nil
		},
	}}
}

// The delegation prompt tells the model to fan out whenever sub-tasks are
// independent, and for a while said nothing about how MANY. Two uncapped
// reviewers on a three-file diff is "independent" by that rule, and the turn
// then ends only when the slower one does. The width of a fan-out has to be a
// function of the size of the work.
func TestDelegationStrategy_TiesFanOutWidthToChangeSize(t *testing.T) {
	if !strings.Contains(delegationStrategy, "SIZE of the work") {
		t.Errorf("delegationStrategy does not bound fan-out width by work size:\n%s", delegationStrategy)
	}
	if !strings.Contains(delegationStrategy, "SLOWEST") {
		t.Errorf("delegationStrategy does not say a fan-out costs the slowest member's wall clock:\n%s", delegationStrategy)
	}
}

func TestDelegationStrategy_ForbidsDelegatingStandaloneReview(t *testing.T) {
	if strings.Contains(delegationStrategy, "deep code review") {
		t.Errorf("delegationStrategy must not instruct delegating standalone code reviews:\n%s", delegationStrategy)
	}
	if !strings.Contains(delegationStrategy, "Code or PR reviews of existing changes") {
		t.Errorf("delegationStrategy must explicitly keep standalone code/PR reviews in the main agent:\n%s", delegationStrategy)
	}
	if !strings.Contains(delegationStrategy, "read-only (do not edit files or commit)") {
		t.Errorf("delegationStrategy must explicitly keep standalone code/PR reviews read-only (no edits or commits):\n%s", delegationStrategy)
	}
}

func TestRunCodePrompt_GatedOnToolRegistration(t *testing.T) {
	without := New(AgentConfig{LLMProvider: &captureProvider{}, Tools: tools.NewRegistry(), Model: "m"})
	if strings.Contains(without.BuildSystemPrompt(), "Programmatic tool batching (run_code)") {
		t.Fatalf("agent without run_code must not carry runCodePrompt:\n%s", without.BuildSystemPrompt())
	}

	reg := tools.NewRegistry()
	_ = reg.Register(models.Tool{
		Name: "run_code",
		Handler: func(ctx context.Context, c models.ToolCall) (models.ToolResult, error) {
			return models.ToolResult{}, nil
		},
	})
	for _, nonInteractive := range []bool{false, true} {
		with := New(AgentConfig{LLMProvider: &captureProvider{}, Tools: reg, Model: "m", NonInteractive: nonInteractive})
		if !strings.Contains(with.BuildSystemPrompt(), "Programmatic tool batching (run_code)") {
			t.Errorf("nonInteractive=%v: agent with run_code missing runCodePrompt:\n%s", nonInteractive, with.BuildSystemPrompt())
		}
	}
}

func TestBuildSystemPrompt_IncludesWorkDirWhenSet(t *testing.T) {
	empty := New(AgentConfig{SystemPrompt: "base", WorkDir: "   "})
	if strings.Contains(empty.BuildSystemPrompt(), "Working directory:") {
		t.Fatalf("blank WorkDir should not inject working directory section:\n%s", empty.BuildSystemPrompt())
	}

	a := New(AgentConfig{SystemPrompt: "base", WorkDir: "/tmp/demo-project"})
	sp := a.BuildSystemPrompt()
	if !strings.Contains(sp, "Working directory: /tmp/demo-project") {
		t.Fatalf("system prompt missing Working directory:\n%s", sp)
	}
	if !strings.Contains(sp, "assuming $HOME") {
		t.Fatalf("system prompt missing $HOME disambiguation:\n%s", sp)
	}
	if sp != a.BuildSystemPrompt() {
		t.Fatal("BuildSystemPrompt with WorkDir must stay byte-stable across calls")
	}
}

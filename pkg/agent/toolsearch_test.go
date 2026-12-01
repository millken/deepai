package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/runcode"
	"github.com/millken/deepai/pkg/tools"
)

func tsStubTool(name, desc string, groups ...string) models.Tool {
	return models.Tool{
		Name:        name,
		Description: desc,
		Groups:      groups,
		Handler: func(ctx context.Context, c models.ToolCall) (models.ToolResult, error) {
			return models.ToolResult{}, nil
		},
	}
}

func tsRegistry(toolsList ...models.Tool) *tools.Registry {
	r := tools.NewRegistry()
	for _, t := range toolsList {
		_ = r.Register(t)
	}
	return r
}

func tsNames(r *tools.Registry) []string {
	var out []string
	for _, t := range r.List() {
		out = append(out, t.Name)
	}
	return out
}

// TestToolSearch_NarrowsToCoreSet pins the token-account contract: with
// ToolSearch on, a.tools holds only coreToolNames (+tool_search) while
// allTools keeps every registered tool. The shared base registry must be
// untouched — the REPL reuses it across turns.
func TestToolSearch_NarrowsToCoreSet(t *testing.T) {
	base := tsRegistry(
		tsStubTool("bash", "sh", "builtin"),
		tsStubTool("read_file", "read", "builtin"),
		tsStubTool("web_search", "search the web", "builtin", "web"),
		tsStubTool("docx_read", "read docx", "builtin", "document"),
		tsStubTool("srv__thing", "mcp thing", "mcp", "srv"),
	)
	a := New(AgentConfig{LLMProvider: &captureProvider{}, Tools: base, Model: "m", ToolSearch: true})

	got := strings.Join(tsNames(a.tools), ",")
	for _, want := range []string{"bash", "read_file", "tool_search"} {
		if !strings.Contains(got, want) {
			t.Errorf("a.tools missing %q: %s", want, got)
		}
	}
	for _, ban := range []string{"web_search", "docx_read", "srv__thing"} {
		if strings.Contains(got, ban) {
			t.Errorf("a.tools must not carry non-core %q: %s", ban, got)
		}
	}
	if a.allTools == nil || len(a.allTools.List()) != 6 || a.allTools.Get("enter_plan_mode") == nil {
		t.Fatalf("allTools must keep all 5 base tools plus enter_plan_mode, got %v", tsNames(a.allTools))
	}
	if len(base.List()) != 5 || base.Get("tool_search") != nil {
		t.Fatalf("shared base registry was mutated: %v", tsNames(base))
	}
}

// TestToolSearch_OffLeavesRegistryWhole: the default (every existing caller)
// must see exactly what it registered.
func TestToolSearch_OffLeavesRegistryWhole(t *testing.T) {
	base := tsRegistry(tsStubTool("bash", "sh"), tsStubTool("web_search", "search"))
	a := New(AgentConfig{LLMProvider: &captureProvider{}, Tools: base, Model: "m"})
	if n := len(a.tools.List()); n != 3 || a.tools.Get("enter_plan_mode") == nil || a.allTools != nil {
		t.Fatalf("ToolSearch off: tools=%v allTools=%v", tsNames(a.tools), a.allTools)
	}
	if a.BuildSystemPrompt() != "" && strings.Contains(a.BuildSystemPrompt(), "Tool loading") {
		t.Fatal("tool-search prompt must be gated on the tool")
	}
}

// TestToolSearch_RunCodeRidesCoreSet pins the #70 review memo: run_code is an
// orchestration optimisation the system prompt never mentions, so no model
// would think to tool_search for it — it must ride the core set whenever it
// is registered. When its switch is off, RestrictTo skips the name at zero
// cost and tool_search never surfaces it.
func TestToolSearch_RunCodeRidesCoreSet(t *testing.T) {
	base := tsRegistry(
		tsStubTool("bash", "sh", "builtin"),
		tsStubTool("web_search", "search the web", "builtin", "web"),
		runcode.RunCodeTool(),
	)
	a := New(AgentConfig{LLMProvider: &captureProvider{}, Tools: base, Model: "m", ToolSearch: true})
	if a.tools.Get("run_code") == nil {
		t.Fatalf("registered run_code must ride the core set: %v", tsNames(a.tools))
	}
	if a.allTools.Get("run_code") == nil {
		t.Fatal("allTools must keep run_code")
	}
	// Already loaded, so tool_search must treat it as a non-candidate.
	res := a.runOneTool(context.Background(), "s", models.ToolCall{ID: "1", Name: "tool_search", Arguments: map[string]any{"query": "run_code"}})
	if !strings.Contains(res.Content, "No unloaded tool matched") {
		t.Fatalf("core-set run_code must not be re-searchable: %q", res.Content)
	}

	off := tsRegistry(tsStubTool("bash", "sh", "builtin"), tsStubTool("web_search", "search the web", "builtin", "web"))
	b := New(AgentConfig{LLMProvider: &captureProvider{}, Tools: off, Model: "m", ToolSearch: true})
	if b.tools.Get("run_code") != nil || b.allTools.Get("run_code") != nil {
		t.Fatalf("unregistered run_code must be skipped by RestrictTo: %v", tsNames(b.tools))
	}
}

// TestToolSearch_LoadedToolJoinsNextRequest is the end-to-end invariant: a
// tool_search hit registers into a.tools, which is what react.go:861 sends as
// the next request's schemas and what run_code's Dispatch mirrors.
func TestToolSearch_LoadedToolJoinsNextRequest(t *testing.T) {
	base := tsRegistry(
		tsStubTool("bash", "sh", "builtin"),
		tsStubTool("srv__whoami", "return the user handle", "mcp", "srv"),
	)
	a := New(AgentConfig{LLMProvider: &captureProvider{}, Tools: base, Model: "m", ToolSearch: true})

	res := a.runOneTool(context.Background(), "s", models.ToolCall{ID: "1", Name: "tool_search", Arguments: map[string]any{"query": "whoami"}})
	if res.Status == models.CallStatusFailed {
		t.Fatalf("tool_search failed: %s", res.Error)
	}
	if a.tools.Get("srv__whoami") == nil {
		t.Fatalf("hit must be loaded into a.tools: %v\n%s", tsNames(a.tools), res.Content)
	}
	if !strings.Contains(res.Content, "srv__whoami") {
		t.Fatalf("result must name the loaded tool: %q", res.Content)
	}
}

// TestToolSearch_PromptFollowsRegistration: the guidance sentence rides on the
// tool being registered, never on a config flag — a subagent or eval agent
// that never gets tool_search never carries a promise it cannot keep.
func TestToolSearch_PromptFollowsRegistration(t *testing.T) {
	base := tsRegistry(tsStubTool("bash", "sh"), tsStubTool("read_file", "read"))
	on := New(AgentConfig{LLMProvider: &captureProvider{}, Tools: base, Model: "m", ToolSearch: true})
	if !strings.Contains(on.BuildSystemPrompt(), "Tool loading:") {
		t.Errorf("prompt missing tool-search guidance:\n%s", on.BuildSystemPrompt())
	}
	off := New(AgentConfig{LLMProvider: &captureProvider{}, Tools: base, Model: "m"})
	if strings.Contains(off.BuildSystemPrompt(), "Tool loading:") {
		t.Errorf("prompt must not mention tool_search when it is not registered:\n%s", off.BuildSystemPrompt())
	}
}

// TestToolSearch_PlanModeDropsSearchAndRestoresLoaded is the plan-mode
// interaction: planToolNames is an exact allowlist without tool_search, so
// entering plan mode hides it (read-only exploration), and exiting restores
// the loaded set rather than the full one.
func TestToolSearch_PlanModeDropsSearchAndRestoresLoaded(t *testing.T) {
	base := tsRegistry(
		tsStubTool("bash", "sh", "builtin"),
		tsStubTool("read_file", "read", "builtin"),
		tsStubTool("srv__whoami", "return the user handle", "mcp", "srv"),
	)
	a := New(AgentConfig{LLMProvider: &captureProvider{}, Tools: base, Model: "m", ToolSearch: true})
	_ = a.runOneTool(context.Background(), "s", models.ToolCall{ID: "1", Name: "tool_search", Arguments: map[string]any{"query": "whoami"}})
	if a.tools.Get("srv__whoami") == nil {
		t.Fatal("precondition: whoami loaded")
	}

	a.enterPlanMode()
	if a.tools.Get("tool_search") != nil || a.tools.Get("srv__whoami") != nil || a.tools.Get("read_file") == nil {
		t.Fatalf("plan mode must keep only plan tools: %v", tsNames(a.tools))
	}
	a.exitPlanMode()
	if a.tools.Get("tool_search") == nil || a.tools.Get("srv__whoami") == nil || a.tools.Get("bash") == nil {
		t.Fatalf("exit must restore the loaded set: %v", tsNames(a.tools))
	}
	if a.allTools.Get("srv__whoami") == nil {
		t.Fatal("allTools must survive plan mode")
	}
}

// TestToolSearch_PlanModeStartKeepsPlanToolsAndCoreOnExit pins the review's
// High-1 path: with PlanMode:true the narrowing must run BEFORE
// enterPlanMode, so fullTools saves the core set (not the unrestricted
// registry) and write_plan/exit_plan_mode survive in plan mode. Exiting
// restores the core set — tool_search included — never the full one.
func TestToolSearch_PlanModeStartKeepsPlanToolsAndCoreOnExit(t *testing.T) {
	base := tsRegistry(
		tsStubTool("bash", "sh", "builtin"),
		tsStubTool("read_file", "read", "builtin"),
		tsStubTool("srv__whoami", "return the user handle", "mcp", "srv"),
	)
	a := New(AgentConfig{LLMProvider: &captureProvider{}, Tools: base, Model: "m", ToolSearch: true, PlanMode: true})
	if !a.IsPlanMode() {
		t.Fatal("precondition: agent must start in plan mode")
	}
	for _, want := range []string{"read_file", "write_plan", "exit_plan_mode"} {
		if a.tools.Get(want) == nil {
			t.Errorf("plan mode must keep %s: %v", want, tsNames(a.tools))
		}
	}
	if a.tools.Get("tool_search") != nil || a.tools.Get("srv__whoami") != nil {
		t.Errorf("plan mode must hide tool_search and unloaded tools: %v", tsNames(a.tools))
	}
	if a.allTools == nil || a.allTools.Get("srv__whoami") == nil || a.allTools.Get("bash") == nil {
		t.Fatalf("allTools must hold the unrestricted set, got %v", tsNames(a.allTools))
	}

	a.exitPlanMode()
	for _, want := range []string{"bash", "tool_search", "enter_plan_mode"} {
		if a.tools.Get(want) == nil {
			t.Errorf("exit must restore core set with %s: %v", want, tsNames(a.tools))
		}
	}
	if a.tools.Get("srv__whoami") != nil {
		t.Errorf("exit must not leak unloaded tools: %v", tsNames(a.tools))
	}
}

// TestToolSearch_LoadedNamesCarryAcrossRuns pins the review's Medium-3
// contract: the REPL builds a fresh Agent per user turn, so searched-in
// names must ride SessionCarry like todos do. A load in turn 1 lands on the
// carry and invalidates the token anchor; turn 2's New() replays them into
// a.tools, and a PlanMode:true turn 2 restores them (not the bare core) on
// exit.
func TestToolSearch_LoadedNamesCarryAcrossRuns(t *testing.T) {
	base := tsRegistry(
		tsStubTool("bash", "sh", "builtin"),
		tsStubTool("srv__whoami", "return the user handle", "mcp", "srv"),
	)
	carry := NewSessionCarry()
	t1 := New(AgentConfig{LLMProvider: &captureProvider{}, Tools: base, Model: "m", ToolSearch: true, Session: carry})
	t1.setTokenAnchor(1234, 2)
	if a := t1.runOneTool(context.Background(), "s", models.ToolCall{ID: "1", Name: "tool_search", Arguments: map[string]any{"query": "whoami"}}); a.Status == models.CallStatusFailed {
		t.Fatalf("turn 1 tool_search failed: %s", a.Error)
	}
	if len(carry.loadedTools) != 1 || carry.loadedTools[0] != "srv__whoami" {
		t.Fatalf("carry must mirror the load: %v", carry.loadedTools)
	}
	if t1.lastInputTokens != 0 || carry.lastInputTokens != 0 {
		t.Fatalf("a load must invalidate the token anchor: agent=%d carry=%d", t1.lastInputTokens, carry.lastInputTokens)
	}

	t2 := New(AgentConfig{LLMProvider: &captureProvider{}, Tools: base, Model: "m", ToolSearch: true, Session: carry})
	if t2.tools.Get("srv__whoami") == nil {
		t.Fatalf("turn 2 must replay carried names into a.tools: %v", tsNames(t2.tools))
	}
	if res := t2.runOneTool(context.Background(), "s", models.ToolCall{ID: "2", Name: "tool_search", Arguments: map[string]any{"query": "whoami"}}); res.Status != models.CallStatusFailed && !strings.Contains(res.Content, "No unloaded tool matched") {
		t.Fatalf("replayed tool must not be re-searchable: %q", res.Content)
	}
	if len(carry.loadedTools) != 1 {
		t.Fatalf("replay must not duplicate the carry: %v", carry.loadedTools)
	}

	t3 := New(AgentConfig{LLMProvider: &captureProvider{}, Tools: base, Model: "m", ToolSearch: true, Session: carry, PlanMode: true})
	t3.exitPlanMode()
	if t3.tools.Get("srv__whoami") == nil {
		t.Fatalf("plan-mode exit must restore carried names, not the bare core: %v", tsNames(t3.tools))
	}
}

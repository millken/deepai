package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/millken/deepai/pkg/models"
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
		t.Fatalf("allTools must keep all 5 tools, got %v", a.allTools)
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

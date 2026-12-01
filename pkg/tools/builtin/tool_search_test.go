package builtin

import (
	"context"
	"strings"
	"testing"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools"
)

func regWithTools(ts ...models.Tool) *tools.Registry {
	r := tools.NewRegistry()
	for _, t := range ts {
		_ = r.Register(t)
	}
	return r
}

func stubTool(name, desc string, groups ...string) models.Tool {
	return models.Tool{
		Name:        name,
		Description: desc,
		Groups:      groups,
		Handler: func(ctx context.Context, c models.ToolCall) (models.ToolResult, error) {
			return models.ToolResult{}, nil
		},
	}
}

func runToolSearch(t *testing.T, all, loaded *tools.Registry, query string) (string, error) {
	t.Helper()
	ts := ToolSearchTool(all, loaded)
	res, err := ts.Handler(context.Background(), models.ToolCall{ID: "1", Name: "tool_search", Arguments: map[string]any{"query": query}})
	if err != nil {
		return "", err
	}
	return res.Content, nil
}

func TestToolSearch_LoadsMatchesAndSkipsLoaded(t *testing.T) {
	all := regWithTools(
		stubTool("bash", "Execute shell commands", "builtin"),
		stubTool("figma__whoami", "Return the authenticated user's handle", "mcp", "figma"),
		stubTool("figma__get_metadata", "Get page and node metadata", "mcp", "figma"),
	)
	loaded := regWithTools(stubTool("bash", "Execute shell commands", "builtin"))

	out, err := runToolSearch(t, all, loaded, "figma")
	if err != nil {
		t.Fatalf("tool_search: %v", err)
	}
	if loaded.Get("figma__whoami") == nil || loaded.Get("figma__get_metadata") == nil {
		t.Fatalf("figma tools not loaded: %s", out)
	}
	if !strings.Contains(out, "Loaded 2 of 2") {
		t.Fatalf("output = %q", out)
	}

	out, err = runToolSearch(t, all, loaded, "figma")
	if err != nil {
		t.Fatalf("second search: %v", err)
	}
	if !strings.Contains(out, "No unloaded tool matched") {
		t.Fatalf("already-loaded tools must be excluded: %q", out)
	}
}

func TestToolSearch_NameOutranksDescription(t *testing.T) {
	all := regWithTools(
		stubTool("aaa_unrelated", "fetches things from somewhere", "builtin"),
		stubTool("web_fetch", "Fetch a web page URL", "builtin", "web"),
	)
	loaded := tools.NewRegistry()
	out, err := runToolSearch(t, all, loaded, "fetch")
	if err != nil {
		t.Fatalf("tool_search: %v", err)
	}
	if !strings.Contains(out, "matching tools\n- web_fetch:") || !strings.HasSuffix(out, "\n- aaa_unrelated: fetches things from somewhere") {
		t.Fatalf("name match must outrank description-only match: %q", out)
	}
}

func TestToolSearch_CapsLoadsPerCall(t *testing.T) {
	var ts []models.Tool
	for i := 0; i < ToolSearchMaxLoad+3; i++ {
		ts = append(ts, stubTool("mcp__srv__tool"+strings.Repeat("x", i+1), "does a thing", "mcp", "srv"))
	}
	all := regWithTools(ts...)
	loaded := tools.NewRegistry()

	out, err := runToolSearch(t, all, loaded, "srv")
	if err != nil {
		t.Fatalf("tool_search: %v", err)
	}
	if n := len(loaded.List()); n != ToolSearchMaxLoad {
		t.Fatalf("loaded %d tools, want %d", n, ToolSearchMaxLoad)
	}
	if !strings.Contains(out, "Not loaded (refine the query") {
		t.Fatalf("overflow must be listed without loading: %q", out)
	}
}

func TestToolSearch_AllTermsMustHit(t *testing.T) {
	all := regWithTools(
		stubTool("docx_read", "Read a .docx", "builtin", "document"),
		stubTool("web_search", "Search the web", "builtin", "web"),
	)
	loaded := tools.NewRegistry()
	out, err := runToolSearch(t, all, loaded, "docx edit")
	if err != nil {
		t.Fatalf("tool_search: %v", err)
	}
	if loaded.Get("docx_read") != nil || !strings.Contains(out, "No unloaded tool matched") {
		t.Fatalf("partial term match must not load: %q", out)
	}
}

func TestToolSearch_ZeroHitListsUnloadedGroups(t *testing.T) {
	all := regWithTools(
		stubTool("a", "x", "builtin", "web"),
		stubTool("b", "y", "builtin", "document"),
	)
	loaded := tools.NewRegistry()
	out, err := runToolSearch(t, all, loaded, "nonexistent")
	if err != nil {
		t.Fatalf("tool_search: %v", err)
	}
	if !strings.HasSuffix(out, "Unloaded groups: document, web") {
		t.Fatalf("groups hint = %q", out)
	}
}

func TestToolSearch_RequiresQuery(t *testing.T) {
	r := tools.NewRegistry()
	if _, err := runToolSearch(t, r, r, "  "); err == nil {
		t.Fatal("blank query must error")
	}
}

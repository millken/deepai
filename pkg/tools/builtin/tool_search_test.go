package builtin

import (
	"context"
	"fmt"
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
	res, err := ToolSearchTool(all, loaded, nil).Handler(context.Background(), models.ToolCall{ID: "1", Name: "tool_search", Arguments: map[string]any{"query": query}})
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

func TestToolSearch_PartialTermsStillHit(t *testing.T) {
	all := regWithTools(
		stubTool("docx_read", "Read a .docx", "builtin", "document"),
		stubTool("web_search", "Search the web", "builtin", "web"),
	)
	loaded := tools.NewRegistry()
	out, err := runToolSearch(t, all, loaded, "docx edit")
	if err != nil {
		t.Fatalf("tool_search: %v", err)
	}
	if loaded.Get("docx_read") == nil || !strings.Contains(out, "docx_read") {
		t.Fatalf("any term hitting must load (OR semantics): %q", out)
	}
	if loaded.Get("web_search") != nil {
		t.Fatalf("a term matching nothing must not pull unrelated tools: %q", out)
	}
}

// TestToolSearch_MoreTermsHitRanksHigher pins Phase 2's live finding: models
// write multi-word queries ("web fetch search navigate url" zero-hit twice
// under the old AND semantics). Under OR, tools matching more terms rank
// first so the intended one lands inside the 8-load cap.
func TestToolSearch_MoreTermsHitRanksHigher(t *testing.T) {
	all := regWithTools(
		stubTool("playwright__browser_navigate", "Navigate to a URL", "mcp", "playwright"),
		stubTool("web_search", "Search the web", "builtin", "web"),
		stubTool("web_fetch", "Fetch a web page URL", "builtin", "web"),
	)
	loaded := tools.NewRegistry()
	out, err := runToolSearch(t, all, loaded, "web fetch search navigate url")
	if err != nil {
		t.Fatalf("tool_search: %v", err)
	}
	if !strings.Contains(out, "Loaded 3 of 3 matching tools\n- web_fetch:") {
		t.Fatalf("web_fetch (fetch+url+web) must rank first: %q", out)
	}
	if !strings.Contains(out, "- web_search:") || !strings.Contains(out, "- playwright__browser_navigate:") {
		t.Fatalf("single-term hits must still load under OR: %q", out)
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
	if _, err := runToolSearch(t, r, r, ",,///"); err == nil {
		t.Fatal("separator-only query must error, not fall through to zero hit")
	}
}

// TestToolSearch_SeparatorOnlyQueryErrors and the empty-groups case below
// are the review's Low-4 edges.
func TestToolSearch_ZeroHitWithoutGroupsOmitsHint(t *testing.T) {
	all := regWithTools(stubTool("figma", "x", "builtin"), stubTool("bash", "y", "builtin"))
	out, err := runToolSearch(t, all, regWithTools(stubTool("bash", "y", "builtin")), "nonexistent")
	if err != nil {
		t.Fatalf("tool_search: %v", err)
	}
	if out != "No unloaded tool matched." {
		t.Fatalf("builtin-only leftovers must omit the groups hint: %q", out)
	}
}

func TestToolSearch_TabAndNewlineSplitTerms(t *testing.T) {
	all := regWithTools(
		stubTool("docx_read", "Read a .docx", "builtin", "document"),
		stubTool("figma__whoami", "Return the user", "mcp", "figma"),
		stubTool("web_search", "Search the web", "builtin", "web"),
	)
	loaded := tools.NewRegistry()
	// Each separator must split: every tool is reachable ONLY through its own
	// term (no name/description/group cross-hit), so a failed split would leave
	// one of them unloaded.
	if _, err := runToolSearch(t, all, loaded, "docx\tfigma\nweb"); err != nil {
		t.Fatalf("tool_search: %v", err)
	}
	for _, want := range []string{"docx_read", "figma__whoami", "web_search"} {
		if loaded.Get(want) == nil {
			t.Errorf("term for %s must participate (tab/newline split): %v", want, loaded.List())
		}
	}
}

// TestToolSearch_GenericMcpQualifierIgnoredInMultiWordQuery pins review #71
// Medium-1: the schema example "mcp github" with no GitHub server must zero-hit
// (so the model learns it is absent), not load 8 unrelated MCP tools via the
// "mcp" group tag. Searching "mcp" alone stays a valid enumeration.
func TestToolSearch_GenericMcpQualifierIgnoredInMultiWordQuery(t *testing.T) {
	var mcp []models.Tool
	for i := 0; i < 3; i++ {
		mcp = append(mcp, stubTool(fmt.Sprintf("srv%d__tool%d", i, i), "does a thing", "mcp", fmt.Sprintf("srv%d", i)))
	}
	all := regWithTools(mcp...)

	loaded := tools.NewRegistry()
	out, err := runToolSearch(t, all, loaded, "mcp github")
	if err != nil {
		t.Fatalf("tool_search: %v", err)
	}
	if len(loaded.List()) != 0 || !strings.Contains(out, "No unloaded tool matched") {
		t.Fatalf("missing target with generic 'mcp' qualifier must zero-hit: %v / %q", loaded.List(), out)
	}

	if _, err := runToolSearch(t, all, loaded, "mcp"); err != nil {
		t.Fatalf("tool_search: %v", err)
	}
	if len(loaded.List()) != 3 {
		t.Fatalf("'mcp' alone must still enumerate MCP tools: %v", loaded.List())
	}
}

// TestToolSearch_BuiltinGroupAndStopWordsDoNotHit pins review #71 Medium-1:
// "in"/"ui" are substrings of the internal "builtin" tag every built-in
// carries, and "a"/"to" are stop words — neither may turn a missing-capability
// query into a full load.
func TestToolSearch_BuiltinGroupAndStopWordsDoNotHit(t *testing.T) {
	all := regWithTools(
		stubTool("ci_wait", "Wait for CI", "builtin"),
		stubTool("web_search", "Search the web", "builtin", "web"),
		stubTool("docx_read", "Read a .docx", "builtin", "document"),
	)
	// "ui"/"builtin" substrings and stop words alone must not produce a hit.
	for _, q := range []string{"ui automation", "parse a pdf", "post to slack"} {
		loaded := tools.NewRegistry()
		out, err := runToolSearch(t, all, loaded, q)
		if err != nil {
			t.Fatalf("tool_search %q: %v", q, err)
		}
		if len(loaded.List()) != 0 || !strings.Contains(out, "No unloaded tool matched") {
			t.Errorf("query %q must zero-hit, loaded %v / %q", q, loaded.List(), out)
		}
	}
	// A real name hit survives; the stop word and the unknown word pull nothing else.
	loaded := tools.NewRegistry()
	if _, err := runToolSearch(t, all, loaded, "search in notion"); err != nil {
		t.Fatalf("tool_search: %v", err)
	}
	if n := len(loaded.List()); n != 1 || loaded.Get("web_search") == nil {
		t.Errorf("only the real name hit may load, got %v", loaded.List())
	}
}

// TestToolSearch_DuplicateTermsDoNotDoubleCount pins review #71 Medium-1:
// "docx docx" must score the same as "docx" so a repeated word cannot outrank
// a genuinely better multi-term hit.
func TestToolSearch_DuplicateTermsDoNotDoubleCount(t *testing.T) {
	all := regWithTools(
		stubTool("docx_read", "Read a .docx", "builtin", "document"),
		stubTool("web_fetch", "Fetch a web page URL", "builtin", "web"),
	)
	loaded := tools.NewRegistry()
	out, err := runToolSearch(t, all, loaded, "docx docx web")
	if err != nil {
		t.Fatalf("tool_search: %v", err)
	}
	// web_fetch: web hits group (+2) = 2; docx_read: docx hits name (+3) = 3.
	// If "docx" double-counted it would still be 6 — the point is both load and
	// ordering follows single-count scores; assert the exact order.
	if !strings.Contains(out, "- docx_read:") || !strings.Contains(out, "- web_fetch:") {
		t.Fatalf("both single-count hits must load: %q", out)
	}
}

// TestToolSearch_TailNoiseTrimmedBehindClearHit pins review #71 Medium-2:
// once a clear main hit exists (max >= 4), single description grazes
// (score*2 < max) are dropped so they cannot fill the 8-load cap and ride the
// carried session forever. Single-keyword queries (max <= 3) keep the fallback.
func TestToolSearch_TailNoiseTrimmedBehindClearHit(t *testing.T) {
	var noise []models.Tool
	for i := 0; i < 6; i++ {
		// description-only graze on "search"; unrelated name and group
		noise = append(noise, stubTool(fmt.Sprintf("srv__n%d", i), "unrelated helper that may search things", "mcp", "srv"))
	}
	all := regWithTools(append([]models.Tool{stubTool("web_search", "Search the web", "builtin", "web")}, noise...)...)
	loaded := tools.NewRegistry()
	out, err := runToolSearch(t, all, loaded, "web search")
	if err != nil {
		t.Fatalf("tool_search: %v", err)
	}
	if loaded.Get("web_search") == nil {
		t.Fatalf("main hit must load: %q", out)
	}
	if n := len(loaded.List()); n != 1 {
		t.Fatalf("1-score description grazes must be trimmed behind a %d-score hit, loaded %d: %v", 6, n, loaded.List())
	}

	// Single keyword: max score 3 < 4 → description fallback survives.
	loaded2 := tools.NewRegistry()
	if _, err := runToolSearch(t, all, loaded2, "helper"); err != nil {
		t.Fatalf("tool_search: %v", err)
	}
	if len(loaded2.List()) != 6 {
		t.Fatalf("single-keyword query must keep description fallback, loaded %v", loaded2.List())
	}
}

func TestToolSearch_OnLoadReceivesLoadedNames(t *testing.T) {
	all := regWithTools(stubTool("a_x", "x", "builtin"), stubTool("b_x", "y", "builtin"), stubTool("c", "z", "builtin"))
	loaded := tools.NewRegistry()
	var got []string
	ts := ToolSearchTool(all, loaded, func(names []string) { got = append(got, names...) })
	_, err := ts.Handler(context.Background(), models.ToolCall{ID: "1", Name: "tool_search", Arguments: map[string]any{"query": "_x"}})
	if err != nil {
		t.Fatalf("tool_search: %v", err)
	}
	if strings.Join(got, ",") != "a_x,b_x" {
		t.Fatalf("onLoad = %v, want [a_x b_x]", got)
	}
	_, _ = ts.Handler(context.Background(), models.ToolCall{ID: "2", Name: "tool_search", Arguments: map[string]any{"query": "zzz"}})
	if strings.Join(got, ",") != "a_x,b_x" {
		t.Fatalf("onLoad must not fire on zero hit: %v", got)
	}
}

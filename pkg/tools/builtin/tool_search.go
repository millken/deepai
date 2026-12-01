package builtin

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools"
)

const ToolSearchMaxLoad = 8

type toolSearchDeps struct {
	all    *tools.Registry
	loaded *tools.Registry
	onLoad func(names []string)
}

// ToolSearchTool binds tool_search to the (all, loaded) registry pair. onLoad,
// when non-nil, receives the names loaded by a call so the owner can mirror
// them onto its session and invalidate its token anchor.
func ToolSearchTool(all, loaded *tools.Registry, onLoad func(names []string)) models.Tool {
	deps := toolSearchDeps{all: all, loaded: loaded, onLoad: onLoad}
	return models.Tool{
		Name: "tool_search",
		Description: "Find and load tools on demand by keyword. Only a core set of tools is loaded by default; " +
			"this searches every registered tool (name, description, group) and loads the matches so they can be " +
			"called in the next turn. At most " + fmt.Sprint(ToolSearchMaxLoad) + " tools load per call.",
		Groups:       []string{"builtin"},
		ParallelSafe: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Keywords matched against tool names, descriptions and groups (e.g. 'figma', 'docx edit', 'mcp github')"},
			},
			"required": []any{"query"},
		},
		Handler: deps.handler,
	}
}

func (d toolSearchDeps) handler(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
	query, _ := call.Arguments["query"].(string)
	query = strings.TrimSpace(query)
	if query == "" {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("query is required")
	}
	if d.all == nil || d.loaded == nil {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("tool registries unavailable")
	}

	loadedNames := toolNameSet(d.loaded)
	var candidates []models.Tool
	for _, t := range d.all.List() {
		if !loadedNames[t.Name] {
			candidates = append(candidates, t)
		}
	}

	terms := normalizeTerms(strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return unicode.IsSpace(r) || r == ',' || r == '/'
	}))
	if len(terms) == 0 {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("query is required")
	}
	matches := rankToolMatches(candidates, terms)
	if len(matches) == 0 {
		content := "No unloaded tool matched."
		if groups := unloadedGroups(candidates); len(groups) > 0 {
			content += " Unloaded groups: " + strings.Join(groups, ", ")
		}
		return models.ToolResult{CallID: call.ID, ToolName: call.Name, Content: content}, nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Loaded %d of %d matching tools", min(len(matches), ToolSearchMaxLoad), len(matches))
	var loaded []string
	for i, t := range matches {
		if i == ToolSearchMaxLoad {
			b.WriteString("\nNot loaded (refine the query to load a specific one):")
			for _, rest := range matches[i:] {
				fmt.Fprintf(&b, "\n- %s", rest.Name)
			}
			break
		}
		if err := d.loaded.Register(t); err != nil {
			return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("load %s: %w", t.Name, err)
		}
		loaded = append(loaded, t.Name)
		desc, _, _ := strings.Cut(t.Description, ". ")
		fmt.Fprintf(&b, "\n- %s: %s", t.Name, desc)
	}
	if d.onLoad != nil && len(loaded) > 0 {
		d.onLoad(loaded)
	}
	return models.ToolResult{CallID: call.ID, ToolName: call.Name, Content: b.String()}, nil
}

func toolNameSet(r *tools.Registry) map[string]bool {
	names := map[string]bool{}
	for _, t := range r.List() {
		names[t.Name] = true
	}
	return names
}

type scored struct {
	tool  models.Tool
	score int
}

func rankToolMatches(candidates []models.Tool, terms []string) []models.Tool {
	var hits []scored
	for _, t := range candidates {
		s := toolMatchScore(t, terms)
		if s > 0 {
			hits = append(hits, scored{tool: t, score: s})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	hits = trimTailNoise(hits)
	out := make([]models.Tool, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.tool)
	}
	return out
}

// stopWords and the single-char rule keep OR semantics from turning
// stop-word substrings ("a"/"to"/"in" inside "parse a pdf") into +3 name
// hits on every tool; duplicate terms would otherwise double-count.
var toolSearchStopWords = map[string]bool{
	"a": true, "an": true, "the": true, "to": true, "in": true, "on": true,
	"of": true, "for": true, "or": true, "and": true, "with": true, "from": true,
	"by": true, "at": true, "is": true, "as": true,
}

// normalizeTerms dedupes and drops stop words, single characters, and — only
// in a multi-word query — the generic qualifier "mcp": every MCP tool carries
// Groups ["mcp", server], so "mcp github" with no GitHub server would score
// every MCP tool +2 and load 8 unrelated ones into the carried session.
// Searching "mcp" alone stays a valid way to enumerate MCP tools.
func normalizeTerms(raw []string) []string {
	seen := make(map[string]bool, len(raw))
	multi := len(raw) > 1
	var out []string
	for _, t := range raw {
		if len([]rune(t)) < 2 || toolSearchStopWords[t] || seen[t] {
			continue
		}
		if multi && t == "mcp" {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

// trimTailNoise drops weak tail hits once a clear main hit exists: when the
// top score is a multi-term or name+group hit (>= 4), single description
// grazes (score*2 < max) are noise that would only fill the 8-load cap and
// ride the carried session forever. Single-keyword queries (max <= 3) keep
// their description fallback intact.
func trimTailNoise(hits []scored) []scored {
	if len(hits) < 2 || hits[0].score < 4 {
		return hits
	}
	cut := 1
	for cut < len(hits) && hits[cut].score*2 >= hits[0].score {
		cut++
	}
	return hits[:cut]
}

// toolMatchScore is OR over terms with weighted ranking: any term hitting
// name (3) / group (2) / description (1) makes the tool a candidate, and more
// terms hitting ranks it higher. Phase 2 live testing showed models write
// multi-word queries by nature ("web fetch search navigate url") and the
// previous AND semantics zero-hit 50% of all tool_search calls — the
// "narrow the query" instruction was never followed.
func toolMatchScore(t models.Tool, terms []string) int {
	name := strings.ToLower(t.Name)
	desc := strings.ToLower(t.Description)
	score := 0
	for _, term := range terms {
		switch {
		case strings.Contains(name, term):
			score += 3
		case groupsContain(t.Groups, term):
			score += 2
		case strings.Contains(desc, term):
			score++
		default:
			continue
		}
	}
	return score
}

func groupsContain(groups []string, term string) bool {
	for _, g := range groups {
		// "builtin" is an internal tag every built-in tool carries; matching it
		// would let "in"/"ui" (substrings of builtin) score every built-in +2.
		if g == "builtin" {
			continue
		}
		if strings.Contains(strings.ToLower(g), term) {
			return true
		}
	}
	return false
}

func unloadedGroups(candidates []models.Tool) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range candidates {
		for _, g := range t.Groups {
			if g == "builtin" || seen[g] {
				continue
			}
			seen[g] = true
			out = append(out, g)
		}
	}
	sort.Strings(out)
	return out
}

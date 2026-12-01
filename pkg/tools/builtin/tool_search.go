package builtin

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools"
)

const ToolSearchMaxLoad = 8

type toolSearchDeps struct {
	all    *tools.Registry
	loaded *tools.Registry
}

func ToolSearchTool(all, loaded *tools.Registry) models.Tool {
	deps := toolSearchDeps{all: all, loaded: loaded}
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

	terms := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool { return r == ' ' || r == ',' || r == '/' })
	matches := rankToolMatches(candidates, terms)
	if len(matches) == 0 {
		return models.ToolResult{
			CallID:   call.ID,
			ToolName: call.Name,
			Content:  "No unloaded tool matched. Unloaded groups: " + strings.Join(unloadedGroups(candidates), ", "),
		}, nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Loaded %d of %d matching tools", min(len(matches), ToolSearchMaxLoad), len(matches))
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
		desc, _, _ := strings.Cut(t.Description, ". ")
		fmt.Fprintf(&b, "\n- %s: %s", t.Name, desc)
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

func rankToolMatches(candidates []models.Tool, terms []string) []models.Tool {
	type scored struct {
		tool  models.Tool
		score int
	}
	var hits []scored
	for _, t := range candidates {
		s := toolMatchScore(t, terms)
		if s > 0 {
			hits = append(hits, scored{tool: t, score: s})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	out := make([]models.Tool, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.tool)
	}
	return out
}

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
			return 0
		}
	}
	return score
}

func groupsContain(groups []string, term string) bool {
	for _, g := range groups {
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

package builtin

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/millken/deepai/pkg/models"
)

// writeNumberedLine appends one plain 1-based line-numbered entry: "<width>d\t<line>\n".
func writeNumberedLine(b *strings.Builder, width, lineno int, line string) {
	fmt.Fprintf(b, "%*d\t%s\n", width, lineno, line)
}

type resolvedHunk struct {
	index    int
	startOff int
	endOff   int
	newStr   string
	note     string
}

// editByHunks applies an array of {old_string, new_string} hunks atomically
// against a single file read. Overlapping or failing hunks abort the entire
// edit without modifying disk.
func editByHunks(ctx context.Context, call models.ToolCall, path, displayPath string, editsRaw any) (models.ToolResult, error) {
	rawList, ok := editsRaw.([]any)
	if !ok || len(rawList) == 0 {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("edits must be a non-empty array of {old_string, new_string} objects")
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("read failed: %w", err)
	}
	content := string(data)

	resolved := make([]resolvedHunk, 0, len(rawList))
	for i, item := range rawList {
		m, ok := item.(map[string]any)
		if !ok {
			return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("edits[%d] must be an object", i)
		}
		oldStr, _ := m["old_string"].(string)
		if oldStr == "" {
			return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("edits[%d]: old_string is required", i)
		}
		newRaw, hasNew := m["new_string"]
		newStr, newIsStr := newRaw.(string)
		if !hasNew || !newIsStr {
			return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("edits[%d]: new_string is required", i)
		}
		if oldStr == newStr {
			return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("edits[%d]: old_string and new_string are identical", i)
		}

		matched := false
		for _, c := range editCandidates(oldStr, newStr) {
			updated, n, offset, kind, err := applyEdit(content, c.oldS, c.newS, false, displayPath)
			if err != nil {
				return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("edits[%d]: %w", i, err)
			}
			if n == 0 {
				continue
			}
			// Compute exact matched byte span in content from updated length delta.
			matchedLen := len(content) - len(updated) + len(c.newS)
			note := kind
			if c.note != "" {
				if note != "" {
					note += ", " + c.note
				} else {
					note = c.note
				}
			}
			resolved = append(resolved, resolvedHunk{
				index:    i,
				startOff: offset,
				endOff:   offset + matchedLen,
				newStr:   c.newS,
				note:     note,
			})
			matched = true
			break
		}
		if !matched {
			if hint := nearestMissHint(content, oldStr); hint != "" {
				return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("edits[%d]: old_string not found in %s. %s Re-read that range with read_file and copy the file's own text", i, displayPath, hint)
			}
			return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("edits[%d]: %w", i, oldStringNotFoundErr(displayPath, oldStr))
		}
	}

	sort.Slice(resolved, func(i, j int) bool {
		if resolved[i].startOff != resolved[j].startOff {
			return resolved[i].startOff < resolved[j].startOff
		}
		return resolved[i].endOff < resolved[j].endOff
	})
	for i := 1; i < len(resolved); i++ {
		if resolved[i].startOff < resolved[i-1].endOff {
			return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("edits[%d] and edits[%d] overlap; split into non-overlapping hunks", resolved[i-1].index, resolved[i].index)
		}
	}

	var b strings.Builder
	cursor := 0
	for _, h := range resolved {
		b.WriteString(content[cursor:h.startOff])
		b.WriteString(h.newStr)
		cursor = h.endOff
	}
	b.WriteString(content[cursor:])
	updated := b.String()

	if err := os.WriteFile(path, []byte(updated), filePerm(path, 0644)); err != nil {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("write failed: %w", err)
	}
	stampTrackedFile(ctx, path, []byte(updated))

	msg := fmt.Sprintf("Applied %d edit(s) in %s", len(resolved), displayPath)
	return models.ToolResult{
		CallID:   call.ID,
		ToolName: call.Name,
		Content:  msg,
		Data: map[string]any{
			"path":  displayPath,
			"count": len(resolved),
		},
	}, nil
}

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
	rawNew   string
	note     string
}

// editByHunks applies an array of {old_string, new_string, start_line?, end_line?}
// hunks atomically against a single file read. Overlapping or failing hunks
// abort the entire edit without modifying disk.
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

		startLine, hasStart, err := optionalLineArg(m, "start_line")
		if err != nil {
			return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("edits[%d]: %w", i, err)
		}
		endLine, hasEnd, err := optionalLineArg(m, "end_line")
		if err != nil {
			return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("edits[%d]: %w", i, err)
		}

		winStart, winEnd := 0, len(content)
		scope := displayPath
		if hasStart || hasEnd {
			var firstLine, lastLine int
			winStart, winEnd, firstLine, lastLine, err = lineWindow(content, startLine, endLine, displayPath)
			if err != nil {
				return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("edits[%d]: %w", i, err)
			}
			if winStart > 0 || winEnd < len(content) {
				scope = fmt.Sprintf("lines %d-%d of %s", firstLine, lastLine, displayPath)
			}
		}

		from, to, body, note, lerr := locateOldString(content, content[winStart:winEnd], winStart, oldStr, newStr, scope)
		if lerr != nil {
			return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("edits[%d]: %w", i, lerr)
		}
		resolved = append(resolved, resolvedHunk{
			index:    i,
			startOff: from,
			endOff:   to,
			newStr:   body,
			rawNew:   newStr,
			note:     note,
		})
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
	hunksData := make([]map[string]any, 0, len(resolved))
	var notes []string
	seenNotes := make(map[string]bool)
	for _, h := range resolved {
		b.WriteString(content[cursor:h.startOff])
		b.WriteString(h.newStr)
		cursor = h.endOff

		startLine := 1 + strings.Count(content[:h.startOff], "\n")
		hunksData = append(hunksData, map[string]any{
			"start_line": startLine,
			"old_text":   content[h.startOff:h.endOff],
			"new_string": h.rawNew,
		})
		if h.note != "" && !seenNotes[h.note] {
			seenNotes[h.note] = true
			notes = append(notes, h.note)
		}
	}
	b.WriteString(content[cursor:])
	updated := b.String()

	if err := os.WriteFile(path, []byte(updated), filePerm(path, 0644)); err != nil {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("write failed: %w", err)
	}
	stampTrackedFile(ctx, path, []byte(updated))

	msg := fmt.Sprintf("Applied %d edit(s) in %s", len(resolved), displayPath)
	if len(notes) > 0 {
		msg += " (" + strings.Join(notes, "; ") + ")"
	}
	return models.ToolResult{
		CallID:   call.ID,
		ToolName: call.Name,
		Content:  msg,
		Data: map[string]any{
			"path":       displayPath,
			"count":      len(resolved),
			"start_line": hunksData[0]["start_line"],
			"hunks":      hunksData,
		},
	}, nil
}

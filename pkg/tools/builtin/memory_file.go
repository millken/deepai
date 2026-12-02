package builtin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/millken/deepai/pkg/models"
)

const (
	maxMemoryFileBytes       = 64 << 10
	writeShrinkGuardMinBytes = 200
)

func writeMemoryFileAtomic(memPath string, data []byte) error {
	dir := filepath.Dir(memPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir .deepai: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".MEMORY.md.tmp-*")
	if err != nil {
		return fmt.Errorf("create temp memory file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = os.Remove(tmpPath)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write memory file: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("chmod memory file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close memory file: %w", err)
	}
	if err := os.Rename(tmpPath, memPath); err != nil {
		cleanup()
		return fmt.Errorf("rename memory file: %w", err)
	}
	return nil
}

// LoadProjectMemoryNote reads <workDir>/.deepai/MEMORY.md and formats it as a
// trailing turn-injection note so cross-session and mid-session updates take
// effect immediately without invalidating position-0 system-prompt prefix cache.
func LoadProjectMemoryNote(workDir string) string {
	workDir = strings.TrimSpace(workDir)
	if workDir == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(workDir, ".deepai", "MEMORY.md"))
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(models.TruncateBytes(string(data), maxMemoryFileBytes))
	if text == "" {
		return ""
	}
	return "<memory-context>\n[System note: project memory (.deepai/MEMORY.md), not new user input.]\n" + text + "\n</memory-context>"
}

// MemoryFileTool returns an explicit, human-readable, Git-auditable file-level
// memory tool backed by <workDir>/.deepai/MEMORY.md with zero background LLM calls.
func MemoryFileTool(workDir string) models.Tool {
	memPath := filepath.Join(workDir, ".deepai", "MEMORY.md")
	return models.Tool{
		Name:        "memory_file",
		Description: "Read, append, replace, or overwrite the project's explicit memory file (.deepai/MEMORY.md). Contents are automatically injected into context on subsequent requests; use this when the user asks to remember a durable project preference, convention, or decision.",
		Groups:      []string{"builtin", "memory"},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":   map[string]any{"type": "string", "enum": []any{"read", "append", "replace", "write"}, "description": "Operation: read, append, replace, or write"},
				"content":  map[string]any{"type": "string", "description": "Non-blank Markdown content to append or write (required for append/write)"},
				"old_text": map[string]any{"type": "string", "description": "Exact existing text to replace (required for replace; must match uniquely)"},
				"new_text": map[string]any{"type": "string", "description": "Replacement text for old_text (used with replace)"},
				"force":    map[string]any{"type": "boolean", "description": "For write: set true only when intentionally pruning more than half of an existing memory file"},
			},
			"required": []any{"action"},
		},
		Handler: func(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
			action, _ := call.Arguments["action"].(string)
			content, _ := call.Arguments["content"].(string)
			oldText, _ := call.Arguments["old_text"].(string)
			newText, _ := call.Arguments["new_text"].(string)
			force, _ := call.Arguments["force"].(bool)
			fail := func(err error) (models.ToolResult, error) {
				return models.ToolResult{
					CallID:   call.ID,
					ToolName: call.Name,
					Status:   models.CallStatusFailed,
					Error:    err.Error(),
				}, err
			}

			switch strings.ToLower(strings.TrimSpace(action)) {
			case "read":
				data, err := os.ReadFile(memPath)
				if err != nil {
					if os.IsNotExist(err) {
						return models.ToolResult{
							CallID:   call.ID,
							ToolName: call.Name,
							Status:   models.CallStatusCompleted,
							Content:  "(no .deepai/MEMORY.md yet)",
						}, nil
					}
					return fail(fmt.Errorf("read memory file: %w", err))
				}
				return models.ToolResult{
					CallID:   call.ID,
					ToolName: call.Name,
					Status:   models.CallStatusCompleted,
					Content:  string(data),
				}, nil

			case "append":
				if strings.TrimSpace(content) == "" {
					return fail(fmt.Errorf("content is required for append"))
				}
				existing, err := os.ReadFile(memPath)
				if err != nil && !os.IsNotExist(err) {
					return fail(fmt.Errorf("read memory file: %w", err))
				}
				var b strings.Builder
				if len(existing) > 0 {
					b.Write(existing)
					if !strings.HasSuffix(string(existing), "\n") {
						b.WriteByte('\n')
					}
				}
				b.WriteString(strings.TrimRight(content, "\n"))
				b.WriteByte('\n')
				if b.Len() > maxMemoryFileBytes {
					return fail(fmt.Errorf("memory file exceeds %d byte limit", maxMemoryFileBytes))
				}
				if err := writeMemoryFileAtomic(memPath, []byte(b.String())); err != nil {
					return fail(err)
				}
				return models.ToolResult{
					CallID:   call.ID,
					ToolName: call.Name,
					Status:   models.CallStatusCompleted,
					Content:  fmt.Sprintf("Appended to %s (%d bytes)", memPath, b.Len()),
					Data:     map[string]any{"updated": true},
				}, nil

			case "replace":
				if oldText == "" {
					return fail(fmt.Errorf("old_text is required for replace"))
				}
				existingBytes, err := os.ReadFile(memPath)
				if err != nil {
					if os.IsNotExist(err) {
						return fail(fmt.Errorf("memory file does not exist; use append or write first"))
					}
					return fail(fmt.Errorf("read memory file: %w", err))
				}
				existing := string(existingBytes)
				count := strings.Count(existing, oldText)
				if count == 0 {
					return fail(fmt.Errorf("old_text not found in memory file"))
				}
				if count > 1 {
					return fail(fmt.Errorf("old_text matches %d times in memory file; include more surrounding context", count))
				}
				updated := strings.Replace(existing, oldText, newText, 1)
				if strings.TrimSpace(updated) == "" {
					return fail(fmt.Errorf("replace would leave memory file blank"))
				}
				if len(updated) > maxMemoryFileBytes {
					return fail(fmt.Errorf("memory file exceeds %d byte limit", maxMemoryFileBytes))
				}
				if err := writeMemoryFileAtomic(memPath, []byte(updated)); err != nil {
					return fail(err)
				}
				return models.ToolResult{
					CallID:   call.ID,
					ToolName: call.Name,
					Status:   models.CallStatusCompleted,
					Content:  fmt.Sprintf("Updated %s (%d bytes)", memPath, len(updated)),
					Data:     map[string]any{"updated": true},
				}, nil

			case "write":
				trimmedNew := strings.TrimSpace(content)
				if trimmedNew == "" {
					return fail(fmt.Errorf("content is required for write"))
				}
				if len(content) > maxMemoryFileBytes {
					return fail(fmt.Errorf("memory file exceeds %d byte limit", maxMemoryFileBytes))
				}
				existingBytes, err := os.ReadFile(memPath)
				if err != nil && !os.IsNotExist(err) {
					return fail(fmt.Errorf("read memory file: %w", err))
				}
				if err == nil && !force {
					trimmedExisting := strings.TrimSpace(string(existingBytes))
					if len(trimmedExisting) >= writeShrinkGuardMinBytes && len(trimmedNew)*2 < len(trimmedExisting) {
						return fail(fmt.Errorf("write would shrink memory file from %d to %d bytes; preserve existing sections, use action=\"replace\"/\"append\", or pass force=true when intentionally pruning", len(trimmedExisting), len(trimmedNew)))
					}
				}
				if err := writeMemoryFileAtomic(memPath, []byte(content)); err != nil {
					return fail(err)
				}
				return models.ToolResult{
					CallID:   call.ID,
					ToolName: call.Name,
					Status:   models.CallStatusCompleted,
					Content:  fmt.Sprintf("Wrote %s (%d bytes)", memPath, len(content)),
					Data:     map[string]any{"updated": true},
				}, nil

			default:
				return fail(fmt.Errorf("unknown action %q (expected read, append, replace, or write)", action))
			}
		},
	}
}

package builtin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/millken/deepai/pkg/models"
)

const maxMemoryFileBytes = 64 << 10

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
		Description: "Read, append, or overwrite the project's explicit memory file (.deepai/MEMORY.md). Contents are automatically injected into context on subsequent requests; use this when the user asks to remember a durable project preference, convention, or decision.",
		Groups:      []string{"builtin", "memory"},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":  map[string]any{"type": "string", "enum": []any{"read", "append", "write"}, "description": "Operation: read, append, or write"},
				"content": map[string]any{"type": "string", "description": "Markdown content to append or write (required for append/write)"},
			},
			"required": []any{"action"},
		},
		Handler: func(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
			action, _ := call.Arguments["action"].(string)
			content, _ := call.Arguments["content"].(string)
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
				if err := os.MkdirAll(filepath.Dir(memPath), 0o755); err != nil {
					return fail(fmt.Errorf("mkdir .deepai: %w", err))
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
				if err := os.WriteFile(memPath, []byte(b.String()), 0o644); err != nil {
					return fail(fmt.Errorf("write memory file: %w", err))
				}
				return models.ToolResult{
					CallID:   call.ID,
					ToolName: call.Name,
					Status:   models.CallStatusCompleted,
					Content:  fmt.Sprintf("Appended to %s (%d bytes)", memPath, b.Len()),
					Data:     map[string]any{"updated": true},
				}, nil

			case "write":
				if len(content) > maxMemoryFileBytes {
					return fail(fmt.Errorf("memory file exceeds %d byte limit", maxMemoryFileBytes))
				}
				if err := os.MkdirAll(filepath.Dir(memPath), 0o755); err != nil {
					return fail(fmt.Errorf("mkdir .deepai: %w", err))
				}
				if err := os.WriteFile(memPath, []byte(content), 0o644); err != nil {
					return fail(fmt.Errorf("write memory file: %w", err))
				}
				return models.ToolResult{
					CallID:   call.ID,
					ToolName: call.Name,
					Status:   models.CallStatusCompleted,
					Content:  fmt.Sprintf("Wrote %s (%d bytes)", memPath, len(content)),
					Data:     map[string]any{"updated": true},
				}, nil

			default:
				return fail(fmt.Errorf("unknown action %q (expected read, append, or write)", action))
			}
		},
	}
}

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

// MemoryFileTool returns an explicit, human-readable, Git-auditable file-level
// memory tool backed by <workDir>/.deepai/MEMORY.md with zero background LLM calls.
func MemoryFileTool(workDir string) models.Tool {
	memPath := filepath.Join(workDir, ".deepai", "MEMORY.md")
	return models.Tool{
		Name:        "memory_file",
		Description: "Read, append, or overwrite the project's explicit memory file (.deepai/MEMORY.md). Use this only when the user asks to remember a durable project preference, convention, or decision.",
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
			res := models.ToolResult{CallID: call.ID, ToolName: call.Name}

			switch strings.ToLower(strings.TrimSpace(action)) {
			case "read":
				data, err := os.ReadFile(memPath)
				if err != nil {
					if os.IsNotExist(err) {
						res.Status = models.CallStatusCompleted
						res.Content = "(no .deepai/MEMORY.md yet)"
						return res, nil
					}
					return res, fmt.Errorf("read memory file: %w", err)
				}
				res.Status = models.CallStatusCompleted
				res.Content = string(data)
				return res, nil

			case "append":
				if strings.TrimSpace(content) == "" {
					return res, fmt.Errorf("content is required for append")
				}
				if err := os.MkdirAll(filepath.Dir(memPath), 0o755); err != nil {
					return res, fmt.Errorf("mkdir .deepai: %w", err)
				}
				existing, err := os.ReadFile(memPath)
				if err != nil && !os.IsNotExist(err) {
					return res, fmt.Errorf("read memory file: %w", err)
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
					return res, fmt.Errorf("memory file exceeds %d byte limit", maxMemoryFileBytes)
				}
				if err := os.WriteFile(memPath, []byte(b.String()), 0o644); err != nil {
					return res, fmt.Errorf("write memory file: %w", err)
				}
				res.Status = models.CallStatusCompleted
				res.Content = fmt.Sprintf("Appended to %s (%d bytes)", memPath, b.Len())
				return res, nil

			case "write":
				if len(content) > maxMemoryFileBytes {
					return res, fmt.Errorf("memory file exceeds %d byte limit", maxMemoryFileBytes)
				}
				if err := os.MkdirAll(filepath.Dir(memPath), 0o755); err != nil {
					return res, fmt.Errorf("mkdir .deepai: %w", err)
				}
				if err := os.WriteFile(memPath, []byte(content), 0o644); err != nil {
					return res, fmt.Errorf("write memory file: %w", err)
				}
				res.Status = models.CallStatusCompleted
				res.Content = fmt.Sprintf("Wrote %s (%d bytes)", memPath, len(content))
				return res, nil

			default:
				return res, fmt.Errorf("unknown action %q (expected read, append, or write)", action)
			}
		},
	}
}

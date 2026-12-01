package builtin

import (
	"context"
	"strings"
	"testing"

	"github.com/millken/deepai/pkg/models"
)

func TestMemoryFileTool_ReadAppendWrite(t *testing.T) {
	dir := t.TempDir()
	tool := MemoryFileTool(dir)
	ctx := context.Background()

	res, err := tool.Handler(ctx, models.ToolCall{ID: "1", Name: "memory_file", Arguments: map[string]any{"action": "read"}})
	if err != nil {
		t.Fatalf("read empty: %v", err)
	}
	if !strings.Contains(res.Content, "no .deepai/MEMORY.md") {
		t.Fatalf("unexpected empty read: %q", res.Content)
	}

	if _, err := tool.Handler(ctx, models.ToolCall{ID: "2", Name: "memory_file", Arguments: map[string]any{"action": "append", "content": "- Use Go 1.26"}}); err != nil {
		t.Fatalf("append 1: %v", err)
	}
	if _, err := tool.Handler(ctx, models.ToolCall{ID: "3", Name: "memory_file", Arguments: map[string]any{"action": "append", "content": "- Prefer table-driven tests"}}); err != nil {
		t.Fatalf("append 2: %v", err)
	}

	res, err = tool.Handler(ctx, models.ToolCall{ID: "4", Name: "memory_file", Arguments: map[string]any{"action": "read"}})
	if err != nil {
		t.Fatalf("read after append: %v", err)
	}
	if want := "- Use Go 1.26\n- Prefer table-driven tests\n"; res.Content != want {
		t.Fatalf("got %q, want %q", res.Content, want)
	}

	if _, err := tool.Handler(ctx, models.ToolCall{ID: "5", Name: "memory_file", Arguments: map[string]any{"action": "write", "content": "# Notes\n"}}); err != nil {
		t.Fatalf("write: %v", err)
	}
	res, err = tool.Handler(ctx, models.ToolCall{ID: "6", Name: "memory_file", Arguments: map[string]any{"action": "read"}})
	if err != nil || res.Content != "# Notes\n" {
		t.Fatalf("read after write: %q, err=%v", res.Content, err)
	}
}

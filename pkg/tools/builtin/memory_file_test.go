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

	if _, err := tool.Handler(ctx, models.ToolCall{ID: "5", Name: "memory_file", Arguments: map[string]any{"action": "write", "content": "# Notes\n- Use Go 1.26\n- Prefer table-driven tests\n"}}); err != nil {
		t.Fatalf("write: %v", err)
	}
	res, err = tool.Handler(ctx, models.ToolCall{ID: "6", Name: "memory_file", Arguments: map[string]any{"action": "read"}})
	if err != nil || res.Content != "# Notes\n- Use Go 1.26\n- Prefer table-driven tests\n" {
		t.Fatalf("read after write: %q, err=%v", res.Content, err)
	}
}

func TestLoadProjectMemoryNote_AndFailedStatus(t *testing.T) {
	dir := t.TempDir()
	if got := LoadProjectMemoryNote(dir); got != "" {
		t.Fatalf("missing MEMORY.md should return empty note, got %q", got)
	}

	tool := MemoryFileTool(dir)
	ctx := context.Background()

	res, err := tool.Handler(ctx, models.ToolCall{ID: "bad", Name: "memory_file", Arguments: map[string]any{"action": "append", "content": "   "}})
	if err == nil {
		t.Fatal("expected error for empty append content")
	}
	if res.Status != models.CallStatusFailed || res.Error == "" {
		t.Fatalf("failed result = %+v, want CallStatusFailed with Error populated", res)
	}

	if _, err := tool.Handler(ctx, models.ToolCall{ID: "ok", Name: "memory_file", Arguments: map[string]any{"action": "write", "content": "- Run go test ./...\n"}}); err != nil {
		t.Fatalf("write: %v", err)
	}
	note := LoadProjectMemoryNote(dir)
	if !strings.HasPrefix(note, "<memory-context>\n") || !strings.HasSuffix(note, "\n</memory-context>") {
		t.Fatalf("unexpected note wrapper: %q", note)
	}
	if !strings.Contains(note, "- Run go test ./...") {
		t.Fatalf("note missing memory content: %q", note)
	}
}

func TestMemoryFileTool_WriteRejectsBlankAndAccidentalTruncation(t *testing.T) {
	dir := t.TempDir()
	tool := MemoryFileTool(dir)
	ctx := context.Background()

	// Even a short (<200 byte) non-empty MEMORY.md must be protected from
	// accidental >50% truncation unless force=true.
	shortInitial := "## Build\n- Run `go test ./pkg/...` before opening a PR.\n"
	if _, err := tool.Handler(ctx, models.ToolCall{
		ID:        "seed-short",
		Name:      "memory_file",
		Arguments: map[string]any{"action": "write", "content": shortInitial},
	}); err != nil {
		t.Fatalf("seed short write: %v", err)
	}
	res, err := tool.Handler(ctx, models.ToolCall{
		ID:        "shrink-short",
		Name:      "memory_file",
		Arguments: map[string]any{"action": "write", "content": "- go test\n"},
	})
	if err == nil || res.Status != models.CallStatusFailed || !strings.Contains(res.Error, "shrink") {
		t.Fatalf("expected short-file shrink guard failure, got res=%+v err=%v", res, err)
	}
	gotShort, err := tool.Handler(ctx, models.ToolCall{
		ID:        "check-short",
		Name:      "memory_file",
		Arguments: map[string]any{"action": "read"},
	})
	if err != nil || gotShort.Content != shortInitial {
		t.Fatalf("short MEMORY.md modified after rejected write: got=%q, err=%v", gotShort.Content, err)
	}

	initial := "## Build & Test\n" +
		"- Run `go test ./pkg/...` before opening a PR.\n" +
		"- Always pass `-race` on concurrency tests in `pkg/agent`.\n\n" +
		"## Conventions\n" +
		"- Keep position-0 system prompt byte-stable for prefix caching.\n" +
		"- Do not commit generated artifacts or local scratch files.\n"

	if _, err := tool.Handler(ctx, models.ToolCall{
		ID:        "seed",
		Name:      "memory_file",
		Arguments: map[string]any{"action": "write", "content": initial},
	}); err != nil {
		t.Fatalf("seed write: %v", err)
	}

	// Blank / whitespace-only write must fail and leave MEMORY.md intact.
	res, err = tool.Handler(ctx, models.ToolCall{
		ID:        "blank",
		Name:      "memory_file",
		Arguments: map[string]any{"action": "write", "content": "   \n\t  "},
	})
	if err == nil || res.Status != models.CallStatusFailed {
		t.Fatalf("expected blank write failure, got res=%+v err=%v", res, err)
	}
	if updated, _ := res.Data["updated"].(bool); updated {
		t.Fatal("failed blank write must not mark updated=true")
	}

	// Truncated half-copy overwrite must be rejected unless force=true.
	res, err = tool.Handler(ctx, models.ToolCall{
		ID:        "shrink",
		Name:      "memory_file",
		Arguments: map[string]any{"action": "write", "content": "## Build & Test\n- Run `go test ./...`\n"},
	})
	if err == nil || res.Status != models.CallStatusFailed || !strings.Contains(res.Error, "shrink") {
		t.Fatalf("expected shrink guard failure, got res=%+v err=%v", res, err)
	}

	// Verify original content is completely untouched.
	got, err := tool.Handler(ctx, models.ToolCall{
		ID:        "check",
		Name:      "memory_file",
		Arguments: map[string]any{"action": "read"},
	})
	if err != nil || got.Content != initial {
		t.Fatalf("MEMORY.md was modified after rejected writes: got=%q, err=%v", got.Content, err)
	}

	// Explicit force=true allows intentional pruning (still requires non-blank content).
	pruned := "## Build & Test\n- Run `go test ./...`\n"
	if _, err := tool.Handler(ctx, models.ToolCall{
		ID:        "force-ok",
		Name:      "memory_file",
		Arguments: map[string]any{"action": "write", "content": pruned, "force": true},
	}); err != nil {
		t.Fatalf("force write: %v", err)
	}
	got, err = tool.Handler(ctx, models.ToolCall{
		ID:        "check2",
		Name:      "memory_file",
		Arguments: map[string]any{"action": "read"},
	})
	if err != nil || got.Content != pruned {
		t.Fatalf("read after force write = %q, want %q (err=%v)", got.Content, pruned, err)
	}
}

func TestMemoryFileTool_Replace(t *testing.T) {
	dir := t.TempDir()
	tool := MemoryFileTool(dir)
	ctx := context.Background()

	// Replace on missing file fails.
	if _, err := tool.Handler(ctx, models.ToolCall{
		ID:        "missing",
		Name:      "memory_file",
		Arguments: map[string]any{"action": "replace", "old_text": "foo", "new_text": "bar"},
	}); err == nil {
		t.Fatal("expected error when replacing in non-existent MEMORY.md")
	}

	initial := "## Testing\n- Run go test ./...\n\n## Style\n- Keep functions small\n"
	if _, err := tool.Handler(ctx, models.ToolCall{
		ID:        "seed",
		Name:      "memory_file",
		Arguments: map[string]any{"action": "write", "content": initial},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Unique replace succeeds and preserves unrelated sections.
	res, err := tool.Handler(ctx, models.ToolCall{
		ID:   "rep",
		Name: "memory_file",
		Arguments: map[string]any{
			"action":   "replace",
			"old_text": "- Run go test ./...",
			"new_text": "- Run go test -race ./...",
		},
	})
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
	if updated, _ := res.Data["updated"].(bool); !updated {
		t.Fatalf("replace result missing updated=true: %+v", res)
	}

	readRes, err := tool.Handler(ctx, models.ToolCall{ID: "r", Name: "memory_file", Arguments: map[string]any{"action": "read"}})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	want := "## Testing\n- Run go test -race ./...\n\n## Style\n- Keep functions small\n"
	if readRes.Content != want {
		t.Fatalf("got %q, want %q", readRes.Content, want)
	}

	// Replace that would blank out the entire file is rejected.
	if _, err := tool.Handler(ctx, models.ToolCall{
		ID:        "wipe",
		Name:      "memory_file",
		Arguments: map[string]any{"action": "replace", "old_text": want, "new_text": "   "},
	}); err == nil {
		t.Fatal("expected error when replace would leave file blank")
	}

	// Ambiguous replace is rejected.
	if _, err := tool.Handler(ctx, models.ToolCall{
		ID:        "ambig",
		Name:      "memory_file",
		Arguments: map[string]any{"action": "replace", "old_text": "## ", "new_text": "### "},
	}); err == nil {
		t.Fatal("expected error on ambiguous old_text match")
	}
}

package builtin

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools"
)

func createTestTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, name)
		os.MkdirAll(filepath.Dir(path), 0755)
		os.WriteFile(path, []byte(content), 0644)
	}
	return root
}

func TestGrepHandler_BasicMatch(t *testing.T) {
	root := createTestTree(t, map[string]string{
		"a.txt": "hello world\nfoo bar\nhello again",
		"b.txt": "no match here",
	})

	result, err := GrepHandler(context.Background(), models.ToolCall{
		ID:     "grep-1",
		Name:   "grep",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"pattern": "hello",
			"path":    root,
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("result error: %s", result.Error)
	}
	// Should find 2 matches in a.txt
	if !contains(result.Content, "a.txt:1:") {
		t.Errorf("missing a.txt:1, got: %s", result.Content)
	}
	if !contains(result.Content, "a.txt:3:") {
		t.Errorf("missing a.txt:3, got: %s", result.Content)
	}
	if contains(result.Content, "b.txt") {
		t.Errorf("should not match b.txt, got: %s", result.Content)
	}
}

func TestGrepHandler_FilesOnly(t *testing.T) {
	root := createTestTree(t, map[string]string{
		"a.txt": "hello world\nfoo bar\nhello again",
		"b.txt": "no match here",
		"c.txt": "hello there",
	})

	result, err := GrepHandler(context.Background(), models.ToolCall{
		ID:     "grep-files-only",
		Name:   "grep",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"pattern":    "hello",
			"path":       root,
			"files_only": true,
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("result error: %s", result.Error)
	}
	if !contains(result.Content, "a.txt (2 matches)") {
		t.Errorf("want a.txt with 2 matches, got: %s", result.Content)
	}
	if !contains(result.Content, "c.txt (1 match)") {
		t.Errorf("want c.txt with singular unit, got: %s", result.Content)
	}
	if contains(result.Content, "b.txt") {
		t.Errorf("should not list b.txt, got: %s", result.Content)
	}
	if contains(result.Content, ":1:") {
		t.Errorf("files_only must not render line entries, got: %s", result.Content)
	}
}

func TestGrepHandler_CaseInsensitive(t *testing.T) {
	root := createTestTree(t, map[string]string{
		"a.txt": "Hello World\nhello world",
	})

	result, err := GrepHandler(context.Background(), models.ToolCall{
		ID:     "grep-2",
		Name:   "grep",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"pattern":          "HELLO",
			"path":             root,
			"case_insensitive": true,
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("result error: %s", result.Error)
	}
	if !contains(result.Content, "a.txt:1:") || !contains(result.Content, "a.txt:2:") {
		t.Errorf("expected 2 matches, got: %s", result.Content)
	}
}

func TestGrepHandler_TypeFilter(t *testing.T) {
	root := createTestTree(t, map[string]string{
		"a.go": "func main()",
		"b.ts": "function hello()",
	})

	result, err := GrepHandler(context.Background(), models.ToolCall{
		ID:     "grep-3",
		Name:   "grep",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"pattern": "func",
			"path":    root,
			"type":    "go",
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("result error: %s", result.Error)
	}
	if !contains(result.Content, "a.go") {
		t.Errorf("expected a.go match, got: %s", result.Content)
	}
	if contains(result.Content, "b.ts") {
		t.Errorf("should not match b.ts with type go, got: %s", result.Content)
	}
}

func TestGrepHandler_NoMatch(t *testing.T) {
	root := createTestTree(t, map[string]string{
		"a.txt": "hello world",
	})

	result, err := GrepHandler(context.Background(), models.ToolCall{
		ID:     "grep-4",
		Name:   "grep",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"pattern": "notfound",
			"path":    root,
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Content != "No matches found." {
		t.Errorf("expected no matches message, got: %s", result.Content)
	}
}

func TestGrepHandler_SkipsHiddenAndBinary(t *testing.T) {
	root := createTestTree(t, map[string]string{
		".hidden/a.txt":      "secret stuff",
		"normal/a.txt":       "public hello",
		"img/a.png":          "public hello",
		"node_modules/a.txt": "dependency code",
	})

	result, err := GrepHandler(context.Background(), models.ToolCall{
		ID:     "grep-5",
		Name:   "grep",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"pattern": "public hello",
			"path":    root,
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("result error: %s", result.Error)
	}
	if contains(result.Content, ".hidden") {
		t.Errorf("should skip .hidden dir, got: %s", result.Content)
	}
	if contains(result.Content, "node_modules") {
		t.Errorf("should skip node_modules, got: %s", result.Content)
	}
	if contains(result.Content, "img") {
		t.Errorf("should skip .png files, got: %s", result.Content)
	}
	if !contains(result.Content, "normal") {
		t.Errorf("expected normal/a.txt match, got: %s", result.Content)
	}
}

func TestGrepHandler_RegexPattern(t *testing.T) {
	root := createTestTree(t, map[string]string{
		"a.txt": "func (s *Server) Start()",
		"b.txt": "type Server struct",
	})

	result, err := GrepHandler(context.Background(), models.ToolCall{
		ID:     "grep-6",
		Name:   "grep",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"pattern": `func.*Server.*Start`,
			"path":    root,
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("result error: %s", result.Error)
	}
	if !contains(result.Content, "a.txt:1:") {
		t.Errorf("expected a.go match, got: %s", result.Content)
	}
	if contains(result.Content, "b.txt") {
		t.Errorf("should not match b.txt, got: %s", result.Content)
	}
}

func TestGrepHandler_QueryAlias(t *testing.T) {
	root := createTestTree(t, map[string]string{
		"a.txt": "hello from query alias",
	})

	result, err := GrepHandler(context.Background(), models.ToolCall{
		ID:     "grep-query-alias",
		Name:   "grep",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"query": "hello",
			"path":  root,
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !contains(result.Content, "a.txt:1:") {
		t.Fatalf("expected alias-based match, got: %s", result.Content)
	}
}

func TestGrepHandler_MaxResults(t *testing.T) {
	root := createTestTree(t, map[string]string{
		"a.txt": "match line 1\nmatch line 2\nmatch line 3\nmatch line 4\nmatch line 5",
	})

	result, err := GrepHandler(context.Background(), models.ToolCall{
		ID:     "grep-7",
		Name:   "grep",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"pattern":     "match",
			"path":        root,
			"max_results": float64(2),
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("result error: %s", result.Error)
	}
	if !contains(result.Content, "results capped at 2") {
		t.Errorf("expected cap notice, got: %s", result.Content)
	}
}

func TestGrepHandler_MaxMatchesPerFile(t *testing.T) {
	root := createTestTree(t, map[string]string{
		"a.txt": "match a1\nmatch a2\nmatch a3\nmatch a4",
		"b.txt": "match b1\nmatch b2\nmatch b3\nmatch b4",
	})

	// Directory search: each file contributes at most 2 matches.
	result, err := GrepHandler(context.Background(), models.ToolCall{
		ID:     "grep-per-file",
		Name:   "grep",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"pattern":              "match",
			"path":                 root,
			"max_results":          float64(10),
			"max_matches_per_file": float64(2),
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	matches, _ := result.Data["matches"].([]grepMatch)
	if len(matches) != 4 {
		t.Fatalf("matches = %d, want 4 (2 per file): %+v", len(matches), matches)
	}
	perFile := map[string]int{}
	for _, m := range matches {
		perFile[filepath.Base(m.File)]++
	}
	if perFile["a.txt"] != 2 || perFile["b.txt"] != 2 {
		t.Fatalf("per-file counts = %+v, want 2 each", perFile)
	}
	if result.Data["returned"] != 4 {
		t.Fatalf("Data[returned] = %#v, want 4", result.Data["returned"])
	}
	if result.Data["max_matches_per_file"] != 2 {
		t.Fatalf("Data[max_matches_per_file] = %#v, want 2", result.Data["max_matches_per_file"])
	}

	// Single-file search honours the same cap.
	single, err := GrepHandler(context.Background(), models.ToolCall{
		ID:   "grep-per-file-single",
		Name: "grep",
		Arguments: map[string]any{
			"pattern":              "match",
			"path":                 filepath.Join(root, "a.txt"),
			"max_matches_per_file": float64(1),
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, _ := single.Data["returned"].(int); got != 1 {
		t.Fatalf("single-file returned = %v, want 1", single.Data["returned"])
	}
}

func TestGrepHandler_ReturnsVirtualPaths(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DEEPAI_DATA_ROOT", root)

	threadID := "thread-grep-virtual"
	base := filepath.Join(root, "threads", threadID, "user-data", "uploads")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(base, "note.txt"), []byte("hello virtual"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	ctx := tools.WithThreadID(context.Background(), threadID)
	result, err := GrepHandler(ctx, models.ToolCall{
		ID:   "grep-virtual",
		Name: "grep",
		Arguments: map[string]any{
			"pattern": "hello",
			"path":    "/mnt/user-data/uploads",
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !contains(result.Content, "/mnt/user-data/uploads/note.txt:1:") {
		t.Fatalf("content=%q want virtual path", result.Content)
	}
	if contains(result.Content, "/threads/"+threadID+"/user-data/") {
		t.Fatalf("content=%q leaked internal path", result.Content)
	}
}

func TestGrepHandler_SearchDotDir(t *testing.T) {
	// Ensure grep works when path is "." (the bug was that WalkDir's root entry "."
	// matched HasPrefix(name, ".") and skipped the entire tree).
	result, err := GrepHandler(context.Background(), models.ToolCall{
		ID:     "grep-dot",
		Name:   "grep",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"pattern": "func main",
			"path":    ".",
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Content == "No matches found." {
		t.Fatal("expected matches when searching '.' but got none")
	}
}

func TestGrepHandler_MissingPattern(t *testing.T) {
	_, err := GrepHandler(context.Background(), models.ToolCall{
		ID:     "grep-8",
		Name:   "grep",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"path": "/tmp",
		},
	})
	if err == nil {
		t.Fatal("expected error when pattern is missing")
	}
}

func TestGrepHandler_ContextLines(t *testing.T) {
	root := createTestTree(t, map[string]string{
		"a.txt": "line1\nline2\ntarget line\nline4\nline5",
	})

	result, err := GrepHandler(context.Background(), models.ToolCall{
		ID:     "grep-9",
		Name:   "grep",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"pattern": "target",
			"path":    root,
			"context": float64(1),
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("result error: %s", result.Error)
	}
	// Should show: line2 (before), target line (match), line4 (after)
	if !contains(result.Content, "a.txt:2:") {
		t.Errorf("expected context line 2, got: %s", result.Content)
	}
	if !contains(result.Content, "a.txt:3: target line") {
		t.Errorf("expected match line 3 in file:line: format, got: %s", result.Content)
	}
	if !contains(result.Content, "a.txt:4:") {
		t.Errorf("expected context line 4, got: %s", result.Content)
	}
	// Should NOT show line1 or line5 (outside context range)
	if contains(result.Content, "a.txt:1:") {
		t.Errorf("should not show line1, got: %s", result.Content)
	}
	if contains(result.Content, "a.txt:5:") {
		t.Errorf("should not show line5, got: %s", result.Content)
	}
}

func TestGrepHandler_PreservesOriginalWhitespace(t *testing.T) {
	root := createTestTree(t, map[string]string{
		"a.txt": "\tkeep trailing  ",
	})

	result, err := GrepHandler(context.Background(), models.ToolCall{
		ID:     "grep-10",
		Name:   "grep",
		Status: models.CallStatusPending,
		Arguments: map[string]any{
			"pattern": "keep",
			"path":    root,
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !contains(result.Content, ":1: \tkeep trailing  ") {
		t.Fatalf("expected original whitespace preserved, got: %q", result.Content)
	}
	matches, ok := result.Data["matches"].([]grepMatch)
	if !ok || len(matches) != 1 {
		t.Fatalf("matches=%v", result.Data["matches"])
	}
	if matches[0].Content != "\tkeep trailing  " {
		t.Fatalf("match content=%q", matches[0].Content)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && searchString(s, sub)
}

func searchString(s, sub string) bool {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

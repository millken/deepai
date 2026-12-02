package builtin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/millken/deepai/pkg/models"
)

func TestGlobHandler_RecursiveSubdirAndDirectoryListing(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("root.go")
	mustWrite("sub/b.go")
	mustWrite("sub/deep/c.go")
	mustWrite("sub/deep/notes.txt")
	mustWrite(".git/HEAD")
	mustWrite("node_modules/pkg/index.js")
	mustWrite("vendor/mod/v.go")

	res, err := GlobHandler(context.Background(), models.ToolCall{
		ID:        "g1",
		Name:      "glob",
		Arguments: map[string]any{"root": dir, "pattern": "sub/**/*.go"},
	})
	if err != nil {
		t.Fatalf("glob sub/**/*.go: %v", err)
	}
	var got []string
	if err := json.Unmarshal([]byte(res.Content), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	want := []string{filepath.Join(dir, "sub/b.go"), filepath.Join(dir, "sub/deep/c.go")}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("sub/**/*.go got %v, want %v", got, want)
	}

	res, err = GlobHandler(context.Background(), models.ToolCall{
		ID:        "g2",
		Name:      "glob",
		Arguments: map[string]any{"root": dir},
	})
	if err != nil {
		t.Fatalf("glob dir listing: %v", err)
	}
	got = nil
	if err := json.Unmarshal([]byte(res.Content), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	wantDir := []string{
		filepath.Join(dir, "node_modules"),
		filepath.Join(dir, "root.go"),
		filepath.Join(dir, "sub"),
		filepath.Join(dir, "vendor"),
	}
	slices.Sort(got)
	slices.Sort(wantDir)
	if !slices.Equal(got, wantDir) {
		t.Fatalf("dir listing got %v, want %v", got, wantDir)
	}
}

func TestGlobHandler_MultiGlobstarFoldDirsEmptyArgsAndEmptyJSON(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("testdata/top.go")
	mustWrite("pkg/a/testdata/nested/sub.go")
	mustWrite("pkg/a/regular.go")
	mustWrite("dist/testdata/ignored.go")
	mustWrite("__pycache__/testdata/ignored.go")

	// Multi-globstar pattern '**/testdata/**/*.go' must match 0..N segments at each **.
	res, err := GlobHandler(context.Background(), models.ToolCall{
		ID:        "g3",
		Name:      "glob",
		Arguments: map[string]any{"root": dir, "pattern": "**/testdata/**/*.go"},
	})
	if err != nil {
		t.Fatalf("multi-globstar: %v", err)
	}
	var got []string
	if err := json.Unmarshal([]byte(res.Content), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	want := []string{
		filepath.Join(dir, "pkg/a/testdata/nested/sub.go"),
		filepath.Join(dir, "testdata/top.go"),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("**/testdata/**/*.go got %v, want %v", got, want)
	}

	// Zero matches must serialize as "[]", never "null".
	res, err = GlobHandler(context.Background(), models.ToolCall{
		ID:        "g4",
		Name:      "glob",
		Arguments: map[string]any{"root": dir, "pattern": "*.nonexistent"},
	})
	if err != nil {
		t.Fatalf("empty match: %v", err)
	}
	if res.Content != "[]" {
		t.Fatalf("empty match Content = %q, want \"[]\"", res.Content)
	}

	// Empty arguments {} must list "." instead of failing.
	t.Chdir(dir)
	res, err = GlobHandler(context.Background(), models.ToolCall{
		ID:        "g5",
		Name:      "glob",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("empty args glob: %v", err)
	}
	got = nil
	if err := json.Unmarshal([]byte(res.Content), &got); err != nil {
		t.Fatalf("unmarshal empty args: %v", err)
	}
	if !slices.Contains(got, "pkg") || !slices.Contains(got, "testdata") {
		t.Fatalf("empty args listing = %v, want pkg and testdata", got)
	}
}

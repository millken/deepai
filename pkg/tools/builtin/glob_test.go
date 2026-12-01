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

	// 1. Recursive sub/**/*.go must match sub/b.go and sub/deep/c.go only.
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

	// 2. Pure directory listing ({root: dir}) must hide dotfiles (.git) while keeping top-level vendor/ and normal entries.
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

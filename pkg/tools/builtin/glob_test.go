package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

func TestGlobHandler_MultiGlobstarIncludeHiddenAndBuildDirs(t *testing.T) {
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
	mustWrite("build/testdata/gen.go")
	mustWrite("dist/testdata/out.go")
	mustWrite("pkg/a/regular.go")
	mustWrite("__pycache__/testdata/ignored.go")
	mustWrite(".hidden/testdata/sec.go")
	mustWrite(".zig-cache/testdata/cache.go")
	mustWrite("zig-out/testdata/out.go")
	mustWrite("target/testdata/bin.go")

	// Default ** keeps build/ and dist/ while skipping dotfiles, __pycache__, and Zig/Rust build output dirs.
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
		filepath.Join(dir, "build/testdata/gen.go"),
		filepath.Join(dir, "dist/testdata/out.go"),
		filepath.Join(dir, "pkg/a/testdata/nested/sub.go"),
		filepath.Join(dir, "testdata/top.go"),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("**/testdata/**/*.go got %v, want %v", got, want)
	}

	// include_hidden=true brings in hidden and __pycache__ paths.
	res, err = GlobHandler(context.Background(), models.ToolCall{
		ID:        "g3h",
		Name:      "glob",
		Arguments: map[string]any{"root": dir, "pattern": "**/testdata/**/*.go", "include_hidden": true},
	})
	if err != nil {
		t.Fatalf("include_hidden glob: %v", err)
	}
	got = nil
	if err := json.Unmarshal([]byte(res.Content), &got); err != nil {
		t.Fatalf("unmarshal hidden: %v", err)
	}
	if !slices.Contains(got, filepath.Join(dir, ".hidden/testdata/sec.go")) ||
		!slices.Contains(got, filepath.Join(dir, "__pycache__/testdata/ignored.go")) ||
		!slices.Contains(got, filepath.Join(dir, "target/testdata/bin.go")) ||
		!slices.Contains(got, filepath.Join(dir, "zig-out/testdata/out.go")) {
		t.Fatalf("include_hidden missed hidden/__pycache__/zig-out/target: %v", got)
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

func TestGlobHandler_CancelledContextAbortsWalk(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := GlobHandler(ctx, models.ToolCall{
		ID:        "gc",
		Name:      "glob",
		Arguments: map[string]any{"root": t.TempDir(), "pattern": "**/*.go"},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ** walk err = %v, want context.Canceled", err)
	}
}

func TestGlobHandler_TruncationSortsFullSetAndSurfacesInJSONContent(t *testing.T) {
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
	// '-' < '.' in ASCII, so WalkDir visits "a-sub/z.go" BEFORE "a.go", while
	// full-path lexical sort places "a-sub/z.go" before "a.go" — test a case
	// where subdir vs file ordering differs if unsorted, plus total > max_results.
	mustWrite("z_dir/2.go")
	mustWrite("z_dir/1.go")
	mustWrite("m_dir/1.go")
	mustWrite("a_dir/2.go")
	mustWrite("a_dir/1.go")

	res, err := GlobHandler(context.Background(), models.ToolCall{
		ID:        "gt",
		Name:      "glob",
		Arguments: map[string]any{"root": dir, "pattern": "**/*.go", "max_results": float64(3)},
	})
	if err != nil {
		t.Fatalf("truncated glob: %v", err)
	}
	if res.Data != nil {
		t.Fatalf("Data = %#v, want nil so run_code dataOrContentJSON parses Content directly", res.Data)
	}
	var out globTruncatedResult
	if err := json.Unmarshal([]byte(res.Content), &out); err != nil {
		t.Fatalf("Content is not valid JSON (%v): %q", err, res.Content)
	}
	if !out.Truncated || out.Total != 5 || !strings.Contains(out.Note, "capped at 3 of 5") {
		t.Fatalf("truncated payload = %+v", out)
	}
	want := []string{
		filepath.Join(dir, "a_dir/1.go"),
		filepath.Join(dir, "a_dir/2.go"),
		filepath.Join(dir, "m_dir/1.go"),
	}
	if !slices.Equal(out.Matches, want) {
		t.Fatalf("Matches = %v, want lexical head %v", out.Matches, want)
	}
}

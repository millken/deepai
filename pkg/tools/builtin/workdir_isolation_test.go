package builtin_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools"
	"github.com/millken/deepai/pkg/tools/builtin"
)

func TestGlobHandler_WorkDirRelativeRootAndPattern(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "pkg", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "a.go"), []byte("package pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "sub", "b.go"), []byte("package sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "other.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := tools.WithWorkDir(context.Background(), dir)
	res, err := builtin.GlobHandler(ctx, models.ToolCall{
		ID:   "c1",
		Name: "glob",
		Arguments: map[string]any{
			"root":    "pkg",
			"pattern": "**/*.go",
		},
	})
	if err != nil {
		t.Fatalf("GlobHandler failed: %v", err)
	}
	var got []string
	if err := json.Unmarshal([]byte(res.Content), &got); err != nil {
		t.Fatalf("unmarshal glob result %q: %v", res.Content, err)
	}
	want := []string{filepath.Join("pkg", "a.go"), filepath.Join("pkg", "sub", "b.go")}
	if !slices.Equal(got, want) {
		t.Fatalf("glob matches = %v, want %v", got, want)
	}
}

func TestGrepHandler_WorkDirRelativePath(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "foo.go"), []byte("package pkg\n// MAGIC_TOKEN_123\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := tools.WithWorkDir(context.Background(), dir)
	res, err := builtin.GrepHandler(ctx, models.ToolCall{
		ID:   "g1",
		Name: "grep",
		Arguments: map[string]any{
			"path":    "pkg",
			"pattern": "MAGIC_TOKEN_123",
		},
	})
	if err != nil {
		t.Fatalf("GrepHandler failed: %v", err)
	}
	wantPrefix := filepath.Join("pkg", "foo.go") + ":2:"
	if !strings.Contains(res.Content, wantPrefix) {
		t.Fatalf("grep content %q missing expected relative prefix %q", res.Content, wantPrefix)
	}
	if strings.Contains(res.Content, dir) {
		t.Fatalf("grep content %q leaked absolute workdir %q", res.Content, dir)
	}
}

func TestWriteAndEdit_WriteRootEnforcement(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	ctx := tools.WithWorkDir(context.Background(), root)
	ctx = tools.WithWriteRoot(ctx, root)

	// Allowed write inside root (including new subdir).
	_, err := builtin.WriteFileHandler(ctx, models.ToolCall{
		ID:   "w1",
		Name: "write_file",
		Arguments: map[string]any{
			"path":    "nested/ok.txt",
			"content": "hello world\n",
		},
	})
	if err != nil {
		t.Fatalf("expected write inside WriteRoot to succeed: %v", err)
	}

	// Blocked write outside root.
	_, err = builtin.WriteFileHandler(ctx, models.ToolCall{
		ID:   "w2",
		Name: "write_file",
		Arguments: map[string]any{
			"path":    filepath.Join(outside, "bad.txt"),
			"content": "nope",
		},
	})
	if err == nil {
		t.Fatal("expected write outside WriteRoot to fail")
	}

	// Blocked edit of .git file (worktree pointer).
	if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: /tmp/fake\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = builtin.EditFileHandler(ctx, models.ToolCall{
		ID:   "e1",
		Name: "edit_file",
		Arguments: map[string]any{
			"path":       ".git",
			"old_string": "fake",
			"new_string": "pwned",
		},
	})
	if err == nil {
		t.Fatal("expected edit of .git file to fail")
	}
}

func TestBashHandler_WorkDir(t *testing.T) {
	dir := t.TempDir()
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := tools.WithWorkDir(context.Background(), dir)
	res, err := builtin.BashHandler(ctx, models.ToolCall{
		ID:   "b1",
		Name: "bash",
		Arguments: map[string]any{
			"command": "pwd",
		},
	})
	if err != nil {
		t.Fatalf("BashHandler failed: %v", err)
	}
	var out builtin.BashOutput
	if err := json.Unmarshal([]byte(res.Content), &out); err != nil {
		t.Fatalf("unmarshal bash output: %v", err)
	}
	gotPwd := strings.TrimSpace(out.Stdout)
	gotReal, err := filepath.EvalSymlinks(gotPwd)
	if err != nil {
		gotReal = gotPwd
	}
	if gotReal != realDir {
		t.Fatalf("bash pwd = %q (real %q), want %q", gotPwd, gotReal, realDir)
	}
}

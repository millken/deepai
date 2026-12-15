package tools_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/millken/deepai/pkg/tools"
)

func TestCheckWritePath(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	// 1. Non-existent deep subdir inside writeRoot is allowed.
	deepNew := filepath.Join(root, "a", "b", "c", "new.go")
	if err := tools.CheckWritePath(root, deepNew); err != nil {
		t.Fatalf("expected deep non-existent path inside writeRoot to be allowed, got: %v", err)
	}

	// 2. Parent traversal escaping writeRoot is blocked.
	escape := filepath.Join(root, "..", filepath.Base(outside), "escape.txt")
	if err := tools.CheckWritePath(root, escape); err == nil {
		t.Fatalf("expected parent traversal %q to be blocked", escape)
	}

	// 3. Existing symlink inside writeRoot pointing outside is blocked.
	outsideFile := filepath.Join(outside, "target.txt")
	if err := os.WriteFile(outsideFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkExisting := filepath.Join(root, "link-existing")
	if err := os.Symlink(outsideFile, linkExisting); err != nil {
		t.Fatal(err)
	}
	if err := tools.CheckWritePath(root, linkExisting); err == nil {
		t.Fatalf("expected existing symlink escaping writeRoot to be blocked")
	}

	// 4. Dangling symlink inside writeRoot pointing outside is blocked.
	linkDangling := filepath.Join(root, "link-dangling")
	if err := os.Symlink(filepath.Join(outside, "does-not-exist.txt"), linkDangling); err != nil {
		t.Fatal(err)
	}
	if err := tools.CheckWritePath(root, linkDangling); err == nil {
		t.Fatalf("expected dangling symlink escaping writeRoot to be blocked")
	}

	// 5. Symlink directory inside writeRoot pointing outside is blocked for nested paths.
	linkDir := filepath.Join(root, "link-dir")
	if err := os.Symlink(outside, linkDir); err != nil {
		t.Fatal(err)
	}
	if err := tools.CheckWritePath(root, filepath.Join(linkDir, "sub", "file.go")); err == nil {
		t.Fatalf("expected write through symlinked dir escaping writeRoot to be blocked")
	}

	// 6. .git directory and worktree .git file are unconditionally blocked (even with empty writeRoot).
	for _, gitTarget := range []string{
		filepath.Join(root, ".git"),
		filepath.Join(root, ".git", "config"),
		filepath.Join(root, "sub", ".git", "HEAD"),
	} {
		if err := tools.CheckWritePath(root, gitTarget); err == nil {
			t.Fatalf("expected .git path %q to be blocked with writeRoot", gitTarget)
		}
		if err := tools.CheckWritePath("", gitTarget); err == nil {
			t.Fatalf("expected .git path %q to be blocked even with empty writeRoot", gitTarget)
		}
	}

	// 7. Symlink pointing into .git inside writeRoot is blocked.
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitLink := filepath.Join(root, "sneaky-git")
	if err := os.Symlink(filepath.Join(root, ".git", "config"), gitLink); err != nil {
		t.Fatal(err)
	}
	if err := tools.CheckWritePath(root, gitLink); err == nil {
		t.Fatalf("expected symlink pointing into .git to be blocked")
	}
}

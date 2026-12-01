package tools

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveVirtualPath_ConfinesTraversal(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DEEPAI_DATA_ROOT", root)
	ctx := WithThreadID(context.Background(), "thread-1")
	base := filepath.Join(root, "threads", "thread-1", "user-data")

	withinBase := func(got string) bool {
		rel, err := filepath.Rel(base, got)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, "..")
	}

	if got := ResolveVirtualPath(ctx, "/mnt/user-data/notes/a.txt"); got != filepath.Join(base, "notes", "a.txt") {
		t.Fatalf("normal path = %q, want under %q", got, base)
	}
	if got := ResolveVirtualPath(ctx, "/mnt/user-data/../../../../etc/passwd"); !withinBase(got) {
		t.Fatalf("traversal escaped base: %q", got)
	}
	if got := ResolveVirtualPath(ctx, "/mnt/user-data/../../thread-2/user-data/secret"); !withinBase(got) {
		t.Fatalf("cross-thread traversal escaped base: %q", got)
	}
}

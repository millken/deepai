package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
)

// ResolveVirtualPath maps thread-scoped /mnt/user-data/ virtual paths to the
// thread's host data directory, confining path traversal within that root.
func ResolveVirtualPath(ctx context.Context, path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return path
	}
	if strings.HasPrefix(path, "/mnt/user-data/") {
		root := threadDataRootFromThreadID(ThreadIDFromContext(ctx))
		if root == "" {
			return path
		}
		return confineToRoot(root, strings.TrimPrefix(path, "/mnt/user-data/"))
	}
	return path
}

func confineToRoot(root, suffix string) string {
	joined := filepath.Join(root, filepath.FromSlash(suffix))
	rel, err := filepath.Rel(root, joined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return root
	}
	return joined
}

func threadDataRootFromThreadID(threadID string) string {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return ""
	}
	root := strings.TrimSpace(os.Getenv("DEEPAI_DATA_ROOT"))
	if root == "" {
		root = filepath.Join(os.TempDir(), "deepai-go-data")
	}
	return filepath.Join(root, "threads", threadID, "user-data")
}

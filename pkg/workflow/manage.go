package workflow

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// WorkflowDir returns <workDir>/.deepai/workflows.
func WorkflowDir(workDir string) string {
	return filepath.Join(workDir, ".deepai", "workflows")
}

// DefaultRunsDir returns <workDir>/.deepai/workflows/runs.
func DefaultRunsDir(workDir string) string {
	return filepath.Join(workDir, ".deepai", "workflows", "runs")
}

// WorkflowInfo describes a discovered .dwf.js script in .deepai/workflows/.
type WorkflowInfo struct {
	Name        string
	Path        string
	Description string
	Args        map[string]ArgSpec
	HeaderErr   string
}

// ResolveWorkflowPath resolves a workflow name or file path to an absolute .dwf.js path.
func ResolveWorkflowPath(workDir, nameOrPath string) (string, error) {
	nameOrPath = strings.TrimSpace(nameOrPath)
	if nameOrPath == "" {
		return "", fmt.Errorf("workflow name or path is required")
	}
	candidates := []string{}
	if filepath.IsAbs(nameOrPath) {
		candidates = append(candidates, nameOrPath)
	} else {
		candidates = append(candidates,
			filepath.Join(workDir, nameOrPath),
			filepath.Join(WorkflowDir(workDir), nameOrPath),
		)
		if !strings.HasSuffix(nameOrPath, ".dwf.js") {
			candidates = append(candidates, filepath.Join(WorkflowDir(workDir), nameOrPath+".dwf.js"))
		}
	}
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return filepath.Abs(c)
		}
	}
	return "", fmt.Errorf("workflow %q not found (checked %s)", nameOrPath, WorkflowDir(workDir))
}

// ListWorkflows scans <workDir>/.deepai/workflows/*.dwf.js and parses their headers.
func ListWorkflows(workDir string) ([]WorkflowInfo, error) {
	dir := WorkflowDir(workDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read workflows dir %q: %w", dir, err)
	}
	var out []WorkflowInfo
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".dwf.js") {
			continue
		}
		fullPath := filepath.Join(dir, e.Name())
		stem := strings.TrimSuffix(e.Name(), ".dwf.js")
		info := WorkflowInfo{Name: stem, Path: fullPath}
		if raw, rerr := os.ReadFile(fullPath); rerr == nil {
			if h, herr := ParseHeader(string(raw)); herr != nil {
				info.HeaderErr = herr.Error()
			} else {
				if strings.TrimSpace(h.Name) != "" {
					info.Name = strings.TrimSpace(h.Name)
				}
				info.Description = strings.TrimSpace(h.Description)
				info.Args = h.Args
			}
		}
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b WorkflowInfo) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

// CleanOptions controls workflow run artifact and managed worktree cleanup.
type CleanOptions struct {
	All       bool
	OlderThan time.Duration // default 168h (7 days) when All is false
	Force     bool          // also remove worktrees with unpushed commits or dirty state
}

// SkippedItem explains why a worktree was preserved during Clean.
type SkippedItem struct {
	Path   string
	Reason string
}

// CleanResult reports what Clean removed and what it skipped.
type CleanResult struct {
	RemovedRuns      []string
	RemovedWorktrees []string
	SkippedWorktrees []SkippedItem
}

// Clean removes expired run directories under .deepai/workflows/runs/ and
// finished managed worktrees under .worktrees/wf-*. Worktrees containing
// unpushed local commits or uncommitted changes are preserved unless Force=true.
func Clean(ctx context.Context, workDir string, opts CleanOptions) (CleanResult, error) {
	var res CleanResult
	if opts.OlderThan <= 0 {
		opts.OlderThan = 168 * time.Hour
	}
	cutoff := time.Now().Add(-opts.OlderThan)

	// 1. Clean old run directories.
	runsDir := DefaultRunsDir(workDir)
	if entries, err := os.ReadDir(runsDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			full := filepath.Join(runsDir, e.Name())
			info, serr := e.Info()
			if serr != nil {
				continue
			}
			if !opts.All && info.ModTime().After(cutoff) {
				continue
			}
			if err := os.RemoveAll(full); err != nil {
				return res, fmt.Errorf("remove run dir %q: %w", full, err)
			}
			res.RemovedRuns = append(res.RemovedRuns, full)
		}
	}

	// 2. Clean managed .worktrees/wf-* directories.
	wtBase := filepath.Join(workDir, ".worktrees")
	if entries, err := os.ReadDir(wtBase); err == nil {
		for _, e := range entries {
			if !e.IsDir() || !strings.HasPrefix(e.Name(), "wf-") {
				continue
			}
			wtPath := filepath.Join(wtBase, e.Name())
			if !opts.Force {
				if reason := worktreeProtectionReason(ctx, workDir, wtPath); reason != "" {
					res.SkippedWorktrees = append(res.SkippedWorktrees, SkippedItem{Path: wtPath, Reason: reason})
					continue
				}
			}
			args := []string{"worktree", "remove"}
			if opts.Force {
				args = append(args, "--force")
			}
			args = append(args, wtPath)
			if _, err := runGit(ctx, workDir, args...); err != nil {
				res.SkippedWorktrees = append(res.SkippedWorktrees, SkippedItem{Path: wtPath, Reason: err.Error()})
				continue
			}
			res.RemovedWorktrees = append(res.RemovedWorktrees, wtPath)
		}
	}

	return res, nil
}

func worktreeProtectionReason(ctx context.Context, mainRepo, wtPath string) string {
	statusOut, err := runGit(ctx, wtPath, "status", "--porcelain=v1")
	if err != nil {
		return "unable to inspect git status"
	}
	if strings.TrimSpace(statusOut) != "" {
		return "contains uncommitted changes (use --force to remove)"
	}
	// Check if branch has commits ahead of upstream or main repo HEAD.
	if ahead, err := runGit(ctx, wtPath, "rev-list", "--count", "@{u}..HEAD"); err == nil {
		if strings.TrimSpace(ahead) != "0" && strings.TrimSpace(ahead) != "" {
			return fmt.Sprintf("has %s unpushed commit(s) (use --force to remove)", strings.TrimSpace(ahead))
		}
		return ""
	}
	// No upstream configured: compare against main repo HEAD.
	if mainHead, err := runGit(ctx, mainRepo, "rev-parse", "HEAD"); err == nil && strings.TrimSpace(mainHead) != "" {
		if ahead, err := runGit(ctx, wtPath, "rev-list", "--count", strings.TrimSpace(mainHead)+"..HEAD"); err == nil {
			if strings.TrimSpace(ahead) != "0" && strings.TrimSpace(ahead) != "" {
				return fmt.Sprintf("has %s local commit(s) without upstream (use --force to remove)", strings.TrimSpace(ahead))
			}
		}
	}
	return ""
}

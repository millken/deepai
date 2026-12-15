package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// A scheduled turn carries its schedule/run identity through the tool
// context, so tools (notably the schedule tool) can tell an unattended run
// from an interactive one and enforce their own policy. These are plain
// strings on purpose: pkg/tools must not depend on pkg/schedule.
// contextKey is shared with registry.go; the constants below are new keys
// on that same private type.
const (
	scheduleIDContextKey          contextKey = "tool_schedule_id"
	runIDContextKey               contextKey = "tool_schedule_run_id"
	turnIDContextKey              contextKey = "tool_turn_id"
	subagentConstraintsContextKey contextKey = "tool_subagent_constraints"
	workDirContextKey             contextKey = "tool_work_dir"
	writeRootContextKey           contextKey = "tool_write_root"
)

// WithScheduleRun marks ctx as belonging to a scheduled run. Empty values
// are a no-op, so callers can pass the pair unconditionally.
func WithScheduleRun(ctx context.Context, scheduleID, runID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if scheduleID == "" && runID == "" {
		return ctx
	}
	ctx = context.WithValue(ctx, scheduleIDContextKey, scheduleID)
	return context.WithValue(ctx, runIDContextKey, runID)
}

// ScheduleRunFromContext returns the schedule/run ids of the current turn,
// or two empty strings for an ordinary interactive turn.
func ScheduleRunFromContext(ctx context.Context) (scheduleID, runID string) {
	if ctx == nil {
		return "", ""
	}
	scheduleID, _ = ctx.Value(scheduleIDContextKey).(string)
	runID, _ = ctx.Value(runIDContextKey).(string)
	return scheduleID, runID
}

// WithTurnID attaches the current turn id to a tool context.
func WithTurnID(ctx context.Context, turnID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if turnID == "" {
		return ctx
	}
	return context.WithValue(ctx, turnIDContextKey, turnID)
}

// TurnIDFromContext returns the turn id attached with WithTurnID.
func TurnIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(turnIDContextKey).(string)
	return id
}

// IsScheduledRun reports whether ctx belongs to a scheduled turn.
func IsScheduledRun(ctx context.Context) bool {
	id, _ := ScheduleRunFromContext(ctx)
	return id != ""
}

// SubagentConstraints carries turn-scoped restrictions (narrowed tool registry,
// fallback model alias, and bot-level instructions) from a parent turn into
// spawned subagents so custom BotProfiles cannot bypass ToolAllowlist or drift
// back to the process-wide default model via the task tool.
type SubagentConstraints struct {
	Tools             *Registry
	DefaultModel      string
	ExtraInstructions string
}

// WithSubagentConstraints attaches turn-scoped subagent constraints to ctx.
func WithSubagentConstraints(ctx context.Context, c SubagentConstraints) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, subagentConstraintsContextKey, c)
}

// SubagentConstraintsFromContext returns any turn-scoped subagent constraints on ctx.
func SubagentConstraintsFromContext(ctx context.Context) (SubagentConstraints, bool) {
	if ctx == nil {
		return SubagentConstraints{}, false
	}
	c, ok := ctx.Value(subagentConstraintsContextKey).(SubagentConstraints)
	return c, ok
}

// WithWorkDir attaches a per-context working directory so concurrent subagents
// in isolated git worktrees resolve relative paths and run bash commands in
// their own directory without mutating process cwd. Empty dir is a no-op.
func WithWorkDir(ctx context.Context, dir string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ctx
	}
	return context.WithValue(ctx, workDirContextKey, filepath.Clean(dir))
}

// WorkDirFromContext returns the per-context working directory attached with WithWorkDir.
func WorkDirFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	dir, _ := ctx.Value(workDirContextKey).(string)
	return dir
}

// WithWriteRoot confines write_file and edit_file to paths within dir (resolved
// through symlinks) while always blocking writes to .git. Empty dir is a no-op.
func WithWriteRoot(ctx context.Context, dir string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ctx
	}
	return context.WithValue(ctx, writeRootContextKey, filepath.Clean(dir))
}

// WriteRootFromContext returns the write confinement root attached with WithWriteRoot.
func WriteRootFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	dir, _ := ctx.Value(writeRootContextKey).(string)
	return dir
}

// CheckWritePath verifies that targetPath is permitted for write_file / edit_file.
// Any path segment or basename equal to ".git" (covering both .git/ directories
// and git worktree .git files) is unconditionally blocked. When writeRoot is
// non-empty, targetPath must resolve within writeRoot after symlink resolution
// (walking up to the nearest existing ancestor for paths not yet created, and
// following dangling symlinks so they cannot escape writeRoot).
func CheckWritePath(writeRoot, targetPath string) error {
	if hasGitSegment(targetPath) {
		return fmt.Errorf("write path %q targets .git, which is not permitted", targetPath)
	}
	writeRoot = strings.TrimSpace(writeRoot)
	if writeRoot == "" {
		return nil
	}
	absRoot, err := filepath.Abs(writeRoot)
	if err != nil {
		return fmt.Errorf("resolve write root %q: %w", writeRoot, err)
	}
	realRoot, err := resolvePathWithAncestorSymlinks(absRoot, 0)
	if err != nil {
		return fmt.Errorf("resolve write root %q: %w", writeRoot, err)
	}
	absTarget, err := filepath.Abs(targetPath)
	if err != nil {
		return fmt.Errorf("resolve write path %q: %w", targetPath, err)
	}
	realTarget, err := resolvePathWithAncestorSymlinks(absTarget, 0)
	if err != nil {
		return fmt.Errorf("resolve write path %q: %w", targetPath, err)
	}
	if hasGitSegment(realTarget) {
		return fmt.Errorf("write path %q resolves into .git, which is not permitted", targetPath)
	}
	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("write path %q escapes write root %q", targetPath, writeRoot)
	}
	return nil
}

func hasGitSegment(p string) bool {
	cleaned := filepath.ToSlash(filepath.Clean(p))
	for seg := range strings.SplitSeq(cleaned, "/") {
		if seg == ".git" {
			return true
		}
	}
	return false
}

const maxSymlinkHops = 40

func resolvePathWithAncestorSymlinks(p string, depth int) (string, error) {
	if depth > maxSymlinkHops {
		return "", fmt.Errorf("too many symlink levels resolving %q", p)
	}
	p = filepath.Clean(p)
	var tail []string
	cur := p
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		// Check if cur itself is a dangling symlink so it cannot silently
		// escape writeRoot when its target does not yet exist.
		if info, lerr := os.Lstat(cur); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			linkTarget, rerr := os.Readlink(cur)
			if rerr != nil {
				return "", rerr
			}
			if !filepath.IsAbs(linkTarget) {
				linkTarget = filepath.Join(filepath.Dir(cur), linkTarget)
			}
			for i := len(tail) - 1; i >= 0; i-- {
				linkTarget = filepath.Join(linkTarget, tail[i])
			}
			return resolvePathWithAncestorSymlinks(linkTarget, depth+1)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

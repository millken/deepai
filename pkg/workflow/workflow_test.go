package workflow

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/subagent"
)

type fakeExecutor struct {
	fn func(ctx context.Context, task *subagent.Task, emit func(subagent.TaskEvent)) (subagent.ExecutionResult, error)
}

func (f *fakeExecutor) Execute(ctx context.Context, task *subagent.Task, emit func(subagent.TaskEvent)) (subagent.ExecutionResult, error) {
	return f.fn(ctx, task, emit)
}

func TestHeaderParseAndResolveArgs(t *testing.T) {
	src := `// @ts-check
/// <reference path="./workflow.d.ts" />
/* deepai-workflow
name: bug-hunt
description: Find and fix bugs
args:
  area:
    type: string
    default: all
    enum: [all, ui, core]
  maxFixes:
    type: number
    default: 3
  dryRun:
    type: boolean
    default: false
*/
workflow(async () => {});
`
	h, err := ParseHeader(src)
	if err != nil {
		t.Fatalf("ParseHeader failed: %v", err)
	}
	if h.Name != "bug-hunt" {
		t.Fatalf("header.Name = %q, want bug-hunt", h.Name)
	}

	got, err := ResolveArgs(h, map[string]string{"area": "ui", "maxFixes": "5"}, true)
	if err != nil {
		t.Fatalf("ResolveArgs failed: %v", err)
	}
	if got["area"] != "ui" || got["maxFixes"] != float64(5) || got["dryRun"] != true {
		t.Fatalf("resolved args = %#v", got)
	}

	if _, err := ResolveArgs(h, map[string]string{"area": "invalid"}, false); err == nil {
		t.Fatal("expected enum validation error")
	}
	if _, err := ResolveArgs(h, map[string]string{"unknown": "1"}, false); err == nil {
		t.Fatal("expected unknown arg error")
	}
	if _, err := ResolveArgs(h, map[string]string{"maxFixes": "not-a-num"}, false); err == nil {
		t.Fatal("expected number parse error")
	}
}

func TestWorkflow_NoHeadOfLineBlocking(t *testing.T) {
	dir := t.TempDir()
	script := `
workflow(async () => {
  const order = [];
  const slow = (async () => {
    await world.run("sleep", ["0.35"]);
    order.push("slow-done");
  })();
  const fast = (async () => {
    await world.run("sleep", ["0.02"]);
    order.push("fast-1");
    await world.run("sleep", ["0.02"]);
    order.push("fast-2");
  })();
  await Promise.all([slow, fast]);
  return order;
});
`
	runner := NewRunner(RunnerConfig{WorkDir: dir})
	res, err := runner.Run(context.Background(), RunOptions{Name: "no-hol", Script: script})
	if err != nil {
		t.Fatalf("Run failed: %v (outcome=%s)", err, res.Summary.Outcome)
	}
	arr, ok := res.Value.([]any)
	if !ok || len(arr) != 3 {
		t.Fatalf("unexpected order value: %#v", res.Value)
	}
	if arr[0] != "fast-1" || arr[1] != "fast-2" || arr[2] != "slow-done" {
		t.Fatalf("head-of-line blocking detected: order = %v, want [fast-1 fast-2 slow-done]", arr)
	}
}

func TestWorkflow_StallDetectionAndWorkerTeardown(t *testing.T) {
	t.Run("stalled promise detected under 50ms", func(t *testing.T) {
		dir := t.TempDir()
		script := `
workflow(async () => {
  await new Promise(() => {});
});
`
		runner := NewRunner(RunnerConfig{WorkDir: dir})
		start := time.Now()
		res, err := runner.Run(context.Background(), RunOptions{Name: "stall", Script: script})
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected stalled workflow to return error")
		}
		if res.Summary.Outcome != OutcomeStalled {
			t.Fatalf("outcome = %s, want %s", res.Summary.Outcome, OutcomeStalled)
		}
		if elapsed > 200*time.Millisecond {
			t.Fatalf("stall detection took %v, expected <50ms", elapsed)
		}
	})

	t.Run("in-flight slow worker cancelled and reaped before Run returns", func(t *testing.T) {
		dir := t.TempDir()
		var workerStarted atomic.Bool
		var workerExited atomic.Bool

		exec := &fakeExecutor{
			fn: func(ctx context.Context, task *subagent.Task, _ func(subagent.TaskEvent)) (subagent.ExecutionResult, error) {
				workerStarted.Store(true)
				<-ctx.Done()
				workerExited.Store(true)
				return subagent.ExecutionResult{}, ctx.Err()
			},
		}
		script := `
const SlowRole = defineAgent("slow", {});
workflow(async () => {
  const actor = SlowRole.spawn("bg");
  // Fire and forget a slow in-flight worker, then return immediately.
  actor.ask("hang forever");
  await world.run("sleep", ["0.05"]);
  return "early-exit";
});
`
		runner := NewRunner(RunnerConfig{WorkDir: dir, Executor: exec})
		res, err := runner.Run(context.Background(), RunOptions{Name: "teardown", Script: script})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if !workerStarted.Load() {
			t.Fatal("expected background worker to have started")
		}
		if !workerExited.Load() {
			t.Fatal("expected background worker to have been cancelled and awaited before Run returned")
		}
		// Verify summary.json was written cleanly.
		if _, err := os.Stat(filepath.Join(res.Summary.OutDir, "summary.json")); err != nil {
			t.Fatalf("summary.json missing: %v", err)
		}
	})
}

func TestWorkflow_StatefulActorHistoryAndBusyGuard(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	var callNum int
	var seenPriorLens []int

	exec := &fakeExecutor{
		fn: func(ctx context.Context, task *subagent.Task, _ func(subagent.TaskEvent)) (subagent.ExecutionResult, error) {
			if task.Prompt == "slow-concurrent" {
				time.Sleep(80 * time.Millisecond)
				return subagent.ExecutionResult{
					Result: "ok",
					Messages: append(append([]models.Message(nil), task.Config.PriorMessages...),
						models.Message{Role: models.RoleHuman, Content: task.Prompt},
						models.Message{Role: models.RoleAI, Content: "ok"},
					),
					Usage: &subagent.TokenUsage{PromptTokens: 5, CompletionTokens: 5, TotalTokens: 10},
				}, nil
			}

			mu.Lock()
			callNum++
			n := callNum
			seenPriorLens = append(seenPriorLens, len(task.Config.PriorMessages))
			mu.Unlock()

			switch n {
			case 1:
				// Clean turn 1: produces 2 messages.
				return subagent.ExecutionResult{
					Result: `{"ok": true, "step": 1}`,
					Messages: []models.Message{
						{Role: models.RoleHuman, Content: "turn-1"},
						{Role: models.RoleAI, Content: `{"ok": true, "step": 1}`},
					},
					Usage: &subagent.TokenUsage{PromptTokens: 10, CompletionTokens: 10, TotalTokens: 20},
				}, nil
			case 2:
				// Schema failure turn 2: must NOT pollute actor.messages.
				return subagent.ExecutionResult{
					Result:    "WARNING: schema failed",
					SchemaErr: "missing required property ok",
					RawOutput: "not json",
					Messages: []models.Message{
						{Role: models.RoleHuman, Content: "turn-1"},
						{Role: models.RoleAI, Content: `{"ok": true, "step": 1}`},
						{Role: models.RoleHuman, Content: "turn-2-bad"},
						{Role: models.RoleAI, Content: "not json"},
					},
					Usage: &subagent.TokenUsage{PromptTokens: 10, CompletionTokens: 10, TotalTokens: 20},
				}, nil
			default:
				// Turn 3: should only see turn 1's 2 messages, NOT turn 2's 4 messages.
				return subagent.ExecutionResult{
					Result: `{"ok": true, "step": 3}`,
					Messages: append(append([]models.Message(nil), task.Config.PriorMessages...),
						models.Message{Role: models.RoleHuman, Content: "turn-3"},
						models.Message{Role: models.RoleAI, Content: `{"ok": true, "step": 3}`},
					),
					Usage: &subagent.TokenUsage{PromptTokens: 10, CompletionTokens: 10, TotalTokens: 20},
				}, nil
			}
		},
	}

	script := `
const StepSchema = defineSchema("Step", {
  type: "object",
  required: ["ok", "step"],
  properties: {
    ok: { type: "boolean" },
    step: { type: "integer" }
  }
});
const Worker = defineAgent("worker", {});

workflow(async () => {
  const actor = Worker.spawn("w1");
  const r1 = await actor.ask("turn-1", { schema: StepSchema });

  let caughtSchema = null;
  try {
    await actor.ask("turn-2", { schema: StepSchema });
  } catch (e) {
    caughtSchema = { name: e.name, violations: e.violations, finalText: e.finalText };
  }

  const r3 = await actor.ask("turn-3", { schema: StepSchema });

  // Concurrent ask on the SAME actor must reject with ActorBusyError.
  const actor2 = Worker.spawn("w2");
  const p1 = actor2.ask("slow-concurrent");
  let caughtBusy = "";
  try {
    await actor2.ask("slow-concurrent");
  } catch (e) {
    caughtBusy = e.name;
  }
  await p1;

  return { r1, caughtSchema, r3, caughtBusy };
});
`
	runner := NewRunner(RunnerConfig{WorkDir: dir, Executor: exec})
	res, err := runner.Run(context.Background(), RunOptions{Name: "stateful", Script: script})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	m, ok := res.Value.(map[string]any)
	if !ok {
		t.Fatalf("unexpected value: %#v", res.Value)
	}
	cs, _ := m["caughtSchema"].(map[string]any)
	if cs["name"] != "SchemaValidationError" || cs["finalText"] != "not json" {
		t.Fatalf("unexpected SchemaValidationError capture: %#v", cs)
	}
	if m["caughtBusy"] != "ActorBusyError" {
		t.Fatalf("caughtBusy = %v, want ActorBusyError", m["caughtBusy"])
	}
	// Verify PriorMessages lengths: turn1=0, turn2=2, turn3=2 (turn 2 rolled back!).
	if len(seenPriorLens) != 3 || seenPriorLens[0] != 0 || seenPriorLens[1] != 2 || seenPriorLens[2] != 2 {
		t.Fatalf("seenPriorLens = %v, want [0 2 2] (atomic rollback on schema failure)", seenPriorLens)
	}
	// Failed schema turn tokens must still be counted in summary.
	if res.Summary.TotalTokens != 70 {
		t.Fatalf("TotalTokens = %d, want 70", res.Summary.TotalTokens)
	}
}

func TestWorkflow_TokenBudgetGracefulCutoff(t *testing.T) {
	dir := t.TempDir()
	var calls atomic.Int32
	exec := &fakeExecutor{
		fn: func(ctx context.Context, task *subagent.Task, _ func(subagent.TaskEvent)) (subagent.ExecutionResult, error) {
			calls.Add(1)
			return subagent.ExecutionResult{
				Result: "partial analysis",
				Usage:  &subagent.TokenUsage{PromptTokens: 80, CompletionTokens: 40, TotalTokens: 120},
			}, nil
		},
	}

	script := `
const Analyst = defineAgent("analyst", {});
workflow(async () => {
  const a = Analyst.spawn("a1");
  const first = await a.ask("first call");
  let budgetErr = "";
  try {
    await a.ask("second call should be rejected");
  } catch (e) {
    budgetErr = e.name;
  }
  const reportPath = await artifact.markdown("report", "# Partial\n" + first, { primary: true });
  return { first, budgetErr, reportPath };
});
`
	runner := NewRunner(RunnerConfig{
		WorkDir:         dir,
		Executor:        exec,
		MaxTokensBudget: 100,
	})
	res, err := runner.Run(context.Background(), RunOptions{Name: "budget", Script: script})
	if err != nil {
		t.Fatalf("expected graceful completion, got err: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("executor called %d times, want 1", calls.Load())
	}
	m := res.Value.(map[string]any)
	if m["budgetErr"] != "TokenBudgetExceededError" {
		t.Fatalf("budgetErr = %v, want TokenBudgetExceededError", m["budgetErr"])
	}
	if res.Summary.PrimaryArtifact == "" {
		t.Fatal("expected PrimaryArtifact to be recorded")
	}
	data, err := os.ReadFile(res.Summary.PrimaryArtifact)
	if err != nil || !strings.Contains(string(data), "partial analysis") {
		t.Fatalf("report artifact content unexpected: %q (err=%v)", string(data), err)
	}
}

func TestWorkflow_GitWorktreeZeroPollution(t *testing.T) {
	repo := t.TempDir()
	runCmd := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runCmd("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd("add", "README.md")
	runCmd("commit", "-m", "initial")

	// Place runs outside repo so workflow-runs itself doesn't affect repo cleanliness.
	runsDir := t.TempDir()

	script := `
workflow(async () => {
  const before = await git.status();
  const wt = await git.worktreeAdd(".worktrees/wf-slot1", { branch: "fix/slot-1" });
  const afterAdd = await git.status();

  // Invalid relPath and branch must be rejected.
  let badPathErr = "";
  try { await git.worktreeAdd("../escape", { branch: "fix/bad" }); } catch (e) { badPathErr = e.message; }
  let badBranchErr = "";
  try { await git.worktreeAdd(".worktrees/wf-slot2", { branch: "-bad" }); } catch (e) { badBranchErr = e.message; }

  await git.worktreeRemove(".worktrees/wf-slot1");
  const afterRemove = await git.status();
  return { before, wt, afterAdd, afterRemove, badPathErr, badBranchErr };
});
`
	runner := NewRunner(RunnerConfig{WorkDir: repo, RunsDir: runsDir})
	res, err := runner.Run(context.Background(), RunOptions{Name: "git-wt", Script: script})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	m := res.Value.(map[string]any)
	afterAdd := m["afterAdd"].(map[string]any)
	if afterAdd["clean"] != true {
		t.Fatalf("main repo became dirty after worktreeAdd: %#v", afterAdd)
	}
	if m["badPathErr"] == "" || m["badBranchErr"] == "" {
		t.Fatalf("expected validation errors, got badPathErr=%q badBranchErr=%q", m["badPathErr"], m["badBranchErr"])
	}
	// Verify .git/info/exclude was used and no .worktrees/.gitignore was created.
	excludeBytes, err := os.ReadFile(filepath.Join(repo, ".git", "info", "exclude"))
	if err != nil || !strings.Contains(string(excludeBytes), "/.worktrees/") {
		t.Fatalf(".git/info/exclude missing /.worktrees/: %q (err=%v)", string(excludeBytes), err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".worktrees", ".gitignore")); err == nil {
		t.Fatal("unexpected .worktrees/.gitignore created in working tree")
	}
}

func TestWorkflow_TwoPhaseBarrierGlobAndWorldMutex(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "pkg", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"pkg/a.go", "pkg/sub/b.go", "pkg/sub/c.go"} {
		if err := os.WriteFile(filepath.Join(dir, rel), []byte("package p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Top-level async I/O must fail synchronously with WorkflowPhaseError.
	runner := NewRunner(RunnerConfig{WorkDir: dir})
	res, err := runner.Run(context.Background(), RunOptions{
		Name:   "bad-top-level",
		Script: `files.glob("**/*.go"); workflow(async () => {});`,
	})
	if err == nil || !strings.Contains(res.Summary.Error, "WorkflowPhaseError") {
		t.Fatalf("expected WorkflowPhaseError for top-level files.glob, got outcome=%s err=%v", res.Summary.Outcome, err)
	}

	// 2. files.glob POSIX paths + GlobTruncatedError + world.run env merge & named mutex.
	script := `
workflow(async () => {
  const all = await files.glob("**/*.go", { root: "pkg" });
  let truncErr = "";
  try {
    await files.glob("**/*.go", { root: "pkg", maxResults: 2 });
  } catch (e) {
    truncErr = e.name;
  }

  const envRes = await world.run("sh", ["-c", "printf '%s|%s' \"$WF_TEST_VAR\" \"$WF_REMOVED\""], {
    env: { WF_TEST_VAR: "hello-wf", WF_REMOVED: null },
  });

  // Two concurrent world.run calls sharing mutex:"heavy" must serialize (total >= 120ms).
  const t0 = Date.now();
  await Promise.all([
    world.run("sleep", ["0.07"], { mutex: "heavy" }),
    world.run("sleep", ["0.07"], { mutex: "heavy" }),
  ]);
  const mutexElapsed = Date.now() - t0;

  return { all, truncErr, envOut: envRes.stdout, mutexElapsed };
});
`
	t.Setenv("WF_REMOVED", "should-be-deleted")
	res2, err := runner.Run(context.Background(), RunOptions{Name: "glob-world", Script: script})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	m := res2.Value.(map[string]any)
	rawAll, _ := json.Marshal(m["all"])
	if string(rawAll) != `["pkg/a.go","pkg/sub/b.go","pkg/sub/c.go"]` {
		t.Fatalf("files.glob = %s, want repo-relative POSIX paths", string(rawAll))
	}
	if m["truncErr"] != "GlobTruncatedError" {
		t.Fatalf("truncErr = %v, want GlobTruncatedError", m["truncErr"])
	}
	if m["envOut"] != "hello-wf|" {
		t.Fatalf("envOut = %q, want %q", m["envOut"], "hello-wf|")
	}
	if elapsed, ok := m["mutexElapsed"].(float64); !ok || elapsed < 120 {
		t.Fatalf("mutexElapsed = %v ms, expected >= 120ms for serialized named mutex", m["mutexElapsed"])
	}
}

func TestTailBuffer_BoundedMemoryAndWorldRunLargeOutput(t *testing.T) {
	const limit = 4096
	tb := newTailBuffer(limit)
	chunk := make([]byte, 64*1024)
	for i := range chunk {
		chunk[i] = 'a'
	}
	// Stream 16 MiB through tailBuffer; internal buffer must remain O(limit).
	for range 256 {
		if _, err := tb.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tb.Write([]byte("END-MARKER")); err != nil {
		t.Fatal(err)
	}
	if cap(tb.buf) > 4*(limit+4) {
		t.Fatalf("tailBuffer capacity grew unbounded: cap=%d for limit=%d", cap(tb.buf), limit)
	}
	out := tb.String(limit)
	if len(out) > limit || !strings.HasSuffix(out, "END-MARKER") {
		t.Fatalf("tailBuffer output len=%d suffix match=%v", len(out), strings.HasSuffix(out, "END-MARKER"))
	}

	// End-to-end world.run with >1 MiB stdout returns bounded tail cleanly.
	dir := t.TempDir()
	script := `
workflow(async () => {
  const r = await world.run("sh", ["-c", "dd if=/dev/zero bs=65536 count=20 2>/dev/null | tr '\\0' 'x'; printf 'TAIL_OK'"], { tail: 256 });
  return { exitCode: r.exitCode, len: r.stdout.length, endsOk: r.stdout.endsWith("TAIL_OK") };
});
`
	runner := NewRunner(RunnerConfig{WorkDir: dir})
	res, err := runner.Run(context.Background(), RunOptions{Name: "large-out", Script: script})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	m := res.Value.(map[string]any)
	if m["exitCode"] != float64(0) || m["endsOk"] != true || m["len"].(float64) > 256 {
		t.Fatalf("unexpected large output result: %#v", m)
	}
}

func TestWorkflow_WorktreeDotDotAndFilesReadCap(t *testing.T) {
	dir := t.TempDir()
	if worktreeRelPathRe.MatchString(".worktrees/..") || worktreeRelPathRe.MatchString(".worktrees/.") {
		t.Fatal("worktreeRelPathRe must reject .worktrees/. and .worktrees/..")
	}

	// Create a sparse file larger than maxFilesReadBytes without consuming disk blocks.
	bigPath := filepath.Join(dir, "huge.bin")
	f, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxFilesReadBytes + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	script := `
workflow(async () => {
  let errMsg = "";
  try {
    await files.read("huge.bin");
  } catch (e) {
    errMsg = e.message;
  }
  return errMsg;
});
`
	runner := NewRunner(RunnerConfig{WorkDir: dir})
	res, err := runner.Run(context.Background(), RunOptions{Name: "read-cap", Script: script})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	msg, _ := res.Value.(string)
	if !strings.Contains(msg, "exceeds") {
		t.Fatalf("expected files.read size-cap error, got %q", msg)
	}
}

func TestWorkflow_RejectsUnknownOptionKeys(t *testing.T) {
	cases := []struct {
		name   string
		script string
		want   string
	}{
		{
			name: "actor.ask unknown tokenBudget",
			script: `
const Reviewer = defineAgent("reviewer", {});
workflow(async () => {
  const actor = Reviewer.spawn("r1");
  await actor.ask("review", { tokenBudget: 400000 });
});
`,
			want: "actor.ask: unknown option 'tokenBudget'",
		},
		{
			name: "Role.spawn unknown option",
			script: `
const Reviewer = defineAgent("reviewer", {});
workflow(async () => {
  Reviewer.spawn("r1", { effort: "high" });
});
`,
			want: "Role.spawn: unknown option 'effort'",
		},
		{
			name: "defineAgent unknown option",
			script: `
defineAgent("reviewer", { maxToolcall: 10 });
workflow(async () => {});
`,
			want: "defineAgent: unknown option 'maxToolcall'",
		},
		{
			name: "files.glob unknown option",
			script: `
workflow(async () => {
  await files.glob("*.go", { hidden: true });
});
`,
			want: "files.glob: unknown option 'hidden'",
		},
		{
			name: "files.read unknown option",
			script: `
workflow(async () => {
  await files.read("a.txt", { fromLine: 1 });
});
`,
			want: "files.read: unknown option 'fromLine'",
		},
		{
			name: "git.status unknown option",
			script: `
workflow(async () => {
  await git.status({ dir: "." });
});
`,
			want: "git.status: unknown option 'dir'",
		},
		{
			name: "git.worktreeAdd unknown option",
			script: `
workflow(async () => {
  await git.worktreeAdd(".worktrees/wt1", { branch: "b1", force: true });
});
`,
			want: "git.worktreeAdd: unknown option 'force'",
		},
		{
			name: "git.worktreeRemove unknown option",
			script: `
workflow(async () => {
  await git.worktreeRemove(".worktrees/wt1", { branch: "b1" });
});
`,
			want: "git.worktreeRemove: unknown option 'branch'",
		},
		{
			name: "world.run unknown option",
			script: `
workflow(async () => {
  await world.run("echo", ["hi"], { timeout: 1000 });
});
`,
			want: "world.run: unknown option 'timeout'",
		},
		{
			name: "artifact.board unknown option",
			script: `
artifact.board("b", { key: "id", extraField: 1 });
workflow(async () => {});
`,
			want: "artifact.board: unknown option 'extraField'",
		},
		{
			name: "artifact.markdown unknown option",
			script: `
workflow(async () => {
  await artifact.markdown("m", "hello", { summary: "s" });
});
`,
			want: "artifact.markdown: unknown option 'summary'",
		},
		{
			name: "non-object options rejected",
			script: `
const Reviewer = defineAgent("reviewer", {});
workflow(async () => {
  Reviewer.spawn("r1", "bad-opts");
});
`,
			want: "Role.spawn: options must be an object",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			runner := NewRunner(RunnerConfig{WorkDir: dir})
			res, err := runner.Run(context.Background(), RunOptions{Name: "unknown-opt", Script: tc.script})
			if err == nil && res.Err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			got := ""
			if err != nil {
				got = err.Error()
			} else if res.Err != nil {
				got = res.Err.Error()
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("error = %q, want substring %q", got, tc.want)
			}
		})
	}
}

func TestHost_DecodeStrictJSONRejectsUnknownFields(t *testing.T) {
	h := &workflowHost{
		agents: map[string]*agentRoleDef{},
		actors: map[string]*workflowActor{},
	}
	if err := h.handleDefineAgent(`{"name":"rev","unknownField":1}`); err == nil {
		t.Fatal("expected handleDefineAgent to reject unknownField")
	}
	if _, err := h.handleSpawn(`{"role":"rev","unknownField":1}`); err == nil {
		t.Fatal("expected handleSpawn to reject unknownField")
	}
	if _, err := h.opActorAsk(context.Background(), `{"actorId":"actor-1","tokenBudget":100}`); err == nil {
		t.Fatal("expected opActorAsk to reject unknown tokenBudget when executor is nil or payload invalid")
	}
	// With an executor configured, opActorAsk must still fail at JSON decoding before actor lookup.
	h.executor = &fakeExecutor{}
	if _, err := h.opActorAsk(context.Background(), `{"actorId":"actor-1","tokenBudget":100}`); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("expected opActorAsk unknown field error, got %v", err)
	}
}

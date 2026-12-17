package workflow

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/millken/deepai/pkg/agent"
	"github.com/millken/deepai/pkg/llm"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools/builtin"
)

func sampleAvailableTools() []models.Tool {
	tls := append([]models.Tool(nil), builtin.FileTools()...)
	tls = append(tls, builtin.BashTool())
	return tls
}

func TestValidateSource_FullStaticChecks(t *testing.T) {
	dir := t.TempDir()
	avail := sampleAvailableTools()

	t.Run("valid multi-stage workflow passes", func(t *testing.T) {
		src := `// @ts-check
/// <reference path="./workflow.d.ts" />
/* deepai-workflow
name: bug-hunt
description: Multi-stage bug hunter
args:
  area: { type: string, default: all }
  dryRun: { type: boolean, default: false }
*/
const ReviewSchema = defineSchema("Review", {
  type: "object",
  required: ["findings"],
  properties: { findings: { type: "array" } }
});
const FixSchema = defineSchema("Fix", {
  type: "object",
  required: ["fixed"],
  properties: { fixed: { type: "boolean" } }
});
const Reviewer = defineAgent("reviewer", { tools: ["read_file", "grep", "glob", "code_map"] });
const Fixer = defineAgent("fixer", { type: "coder", confineWrites: true, tools: ["read_file", "edit_file", "bash"] });
artifact.board("bugs", { title: "Bugs", key: "id", status: "status", columns: ["open", "fixed"] });

workflow(async () => {
  // Never executed during validate!
  throw new Error("must not run during validate");
});
`
		rep, err := ValidateSource(src, ValidateOptions{
			WorkDir:        dir,
			AvailableTools: avail,
		})
		if err != nil {
			t.Fatalf("expected valid workflow, got err: %v", err)
		}
		if !slices.Equal(rep.Schemas, []string{"Fix", "Review"}) {
			t.Fatalf("schemas = %v, want [Fix Review]", rep.Schemas)
		}
		if !slices.Equal(rep.Agents, []string{"fixer", "reviewer"}) {
			t.Fatalf("agents = %v, want [fixer reviewer]", rep.Agents)
		}
		if !slices.Equal(rep.Boards, []string{"bugs"}) {
			t.Fatalf("boards = %v, want [bugs]", rep.Boards)
		}
	})

	t.Run("unknown tool name caught", func(t *testing.T) {
		src := `
defineAgent("fixer", { tools: ["read_file", "nonexistent_tool"] });
workflow(async () => {});
`
		_, err := ValidateSource(src, ValidateOptions{WorkDir: dir, AvailableTools: avail})
		if err == nil || !strings.Contains(err.Error(), "nonexistent_tool") {
			t.Fatalf("expected unknown tool error, got: %v", err)
		}
	})

	t.Run("unknown agent_type caught", func(t *testing.T) {
		src := `
defineAgent("badrole", { type: "nonexistent-agent-type" });
workflow(async () => {});
`
		_, err := ValidateSource(src, ValidateOptions{WorkDir: dir, AvailableTools: avail})
		if err == nil || !strings.Contains(err.Error(), "unknown agent_type") {
			t.Fatalf("expected unknown agent_type error, got: %v", err)
		}
		// The validator is the authoring agent's self-correction loop: the
		// rejection must name valid alternatives (same contract as Execute).
		if !strings.Contains(err.Error(), "available agent types") || !strings.Contains(err.Error(), string(agent.AgentTypeCoder)) {
			t.Fatalf("unknown agent_type error must list available types, got: %v", err)
		}
		// A top-level throw already explains the failure; piling on "never
		// registered" misleads when workflow(fn) simply sits after the throw.
		if strings.Contains(err.Error(), "never registered") {
			t.Fatalf("top-level throw must not also report workflow(fn) never registered, got: %v", err)
		}
	})

	t.Run("non-object top-level schema caught", func(t *testing.T) {
		src := `
defineSchema("BadList", { type: "array", items: { type: "string" } });
workflow(async () => {});
`
		_, err := ValidateSource(src, ValidateOptions{WorkDir: dir, AvailableTools: avail})
		if err == nil || !strings.Contains(err.Error(), `type "object"`) {
			t.Fatalf("expected non-object schema error, got: %v", err)
		}
	})

	t.Run("top-level async IO caught", func(t *testing.T) {
		src := `
files.glob("**/*.go");
workflow(async () => {});
`
		_, err := ValidateSource(src, ValidateOptions{WorkDir: dir, AvailableTools: avail})
		if err == nil || !strings.Contains(err.Error(), "WorkflowPhaseError") {
			t.Fatalf("expected WorkflowPhaseError for top-level files.glob, got: %v", err)
		}
	})

	t.Run("missing workflow(fn) caught", func(t *testing.T) {
		src := `defineAgent("reviewer", { tools: ["read_file"] });`
		_, err := ValidateSource(src, ValidateOptions{WorkDir: dir, AvailableTools: avail})
		if err == nil || !strings.Contains(err.Error(), "never registered") {
			t.Fatalf("expected missing workflow(fn) error, got: %v", err)
		}
	})

	t.Run("duplicate workflow(fn) caught", func(t *testing.T) {
		src := `
workflow(async () => {});
workflow(async () => {});
`
		_, err := ValidateSource(src, ValidateOptions{WorkDir: dir, AvailableTools: avail})
		if err == nil || !strings.Contains(err.Error(), "only be called once") {
			t.Fatalf("expected duplicate workflow(fn) error, got: %v", err)
		}
	})
}

func TestRunProbe_ReadOnlyAndForbiddenAPIs(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("probe-ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Allowed read-only operations work with top-level await.
	out := RunProbe(context.Background(), dir, `
const list = await files.glob("*.txt");
const txt = await files.read("hello.txt");
const cmd = await world.run("echo", ["hi"]);
log("probed");
return { list, txt: txt.trim(), echo: cmd.stdout.trim() };
`)
	if !out.OK {
		t.Fatalf("expected probe OK, got error: %s", out.Error)
	}
	if out.WorldCalls != 1 {
		t.Fatalf("world_calls = %d, want 1", out.WorldCalls)
	}
	if !strings.Contains(out.Logs, "probed") {
		t.Fatalf("logs = %q, expected 'probed'", out.Logs)
	}

	// Privileged APIs are physically disabled.
	for _, forbidden := range []string{
		`defineAgent("a", {});`,
		`git.worktreeAdd(".worktrees/wf-1", { branch: "b" });`,
		`artifact.markdown("r", "hi");`,
		`workflow(async () => {});`,
	} {
		res := RunProbe(context.Background(), dir, forbidden)
		if res.OK || !strings.Contains(res.Error, "WorkflowProbeError") {
			t.Fatalf("expected WorkflowProbeError for %q, got ok=%v err=%q", forbidden, res.OK, res.Error)
		}
	}

	// Exceeding probeMaxWorldRuns (10) is blocked.
	capRes := RunProbe(context.Background(), dir, `
for (let i = 0; i < 12; i++) {
  await world.run("true", []);
}
`)
	if capRes.OK || !strings.Contains(capRes.Error, "limit exceeded") {
		t.Fatalf("expected world.run cap error, got ok=%v err=%q", capRes.OK, capRes.Error)
	}
}

func TestEnsureDTS_ListAndClean(t *testing.T) {
	repo := t.TempDir()
	gitCmd := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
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
	gitCmd(repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(repo, "add", "README.md")
	gitCmd(repo, "commit", "-m", "init")

	dtsPath, err := EnsureDTS(repo)
	if err != nil {
		t.Fatalf("EnsureDTS failed: %v", err)
	}
	if _, err := os.Stat(dtsPath); err != nil {
		t.Fatalf("workflow.d.ts missing: %v", err)
	}

	wfPath := filepath.Join(WorkflowDir(repo), "demo.dwf.js")
	if err := os.WriteFile(wfPath, []byte("/* deepai-workflow\ndescription: demo wf\n*/\nworkflow(async () => {});\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	list, err := ListWorkflows(repo)
	if err != nil || len(list) != 1 || list[0].Name != "demo" {
		t.Fatalf("ListWorkflows = %+v, err=%v", list, err)
	}
	resolved, err := ResolveWorkflowPath(repo, "demo")
	if err != nil || resolved != wfPath {
		t.Fatalf("ResolveWorkflowPath(demo) = %q, err=%v", resolved, err)
	}

	// Create an old run dir + a managed worktree with an unpushed commit.
	oldRun := filepath.Join(DefaultRunsDir(repo), "20200101-000000-aaaaaa")
	if err := os.MkdirAll(oldRun, 0o755); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-200 * time.Hour)
	_ = os.Chtimes(oldRun, oldTime, oldTime)

	wtPath := filepath.Join(repo, ".worktrees", "wf-unpushed")
	gitCmd(repo, "worktree", "add", "-b", "fix/unpushed", wtPath, "HEAD")
	if err := os.WriteFile(filepath.Join(wtPath, "fix.txt"), []byte("fix\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(wtPath, "add", "fix.txt")
	gitCmd(wtPath, "commit", "-m", "local unpushed fix")

	// Without --force: old run removed, unpushed worktree preserved.
	cleanRes, err := Clean(context.Background(), repo, CleanOptions{OlderThan: 168 * time.Hour})
	if err != nil {
		t.Fatalf("Clean failed: %v", err)
	}
	if len(cleanRes.RemovedRuns) != 1 {
		t.Fatalf("RemovedRuns = %v, want 1", cleanRes.RemovedRuns)
	}
	if len(cleanRes.SkippedWorktrees) != 1 {
		t.Fatalf("expected unpushed worktree to be skipped, got %+v", cleanRes)
	}

	// With --force: unpushed worktree removed.
	cleanForce, err := Clean(context.Background(), repo, CleanOptions{Force: true})
	if err != nil {
		t.Fatalf("Clean(Force) failed: %v", err)
	}
	if len(cleanForce.RemovedWorktrees) != 1 {
		t.Fatalf("expected unpushed worktree removed with Force=true, got %+v", cleanForce)
	}
}

func TestResolveAuthorOutputPath_BoundsAndSuffix(t *testing.T) {
	workDir := t.TempDir()
	wfDir := WorkflowDir(workDir)
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realWfDir, err := filepath.EvalSymlinks(wfDir)
	if err != nil {
		realWfDir = wfDir
	}

	got, err := resolveAuthorOutputPath(workDir, wfDir, realWfDir, "bug-hunt.dwf.js")
	if err != nil {
		t.Fatalf("relative filename failed: %v", err)
	}
	if want := filepath.Join(wfDir, "bug-hunt.dwf.js"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	got2, err := resolveAuthorOutputPath(workDir, wfDir, realWfDir, ".deepai/workflows/bug-hunt.dwf.js")
	if err != nil || got2 != filepath.Join(wfDir, "bug-hunt.dwf.js") {
		t.Fatalf("repo-relative path = %q, err=%v", got2, err)
	}

	for _, bad := range []string{"../escape.dwf.js", "/tmp/evil.dwf.js", "not-a-workflow.js"} {
		if p, err := resolveAuthorOutputPath(workDir, wfDir, realWfDir, bad); err == nil {
			t.Errorf("expected error for %q, got %q", bad, p)
		}
	}
}

func TestLocateAuthoredWorkflow_IgnoresStaleFiles(t *testing.T) {
	workDir := t.TempDir()
	wfDir := WorkflowDir(workDir)
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(wfDir, "old.dwf.js")
	if err := os.WriteFile(stale, []byte("workflow(async () => {});\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(stale, past, past)

	snap := snapshotWorkflowFiles(wfDir)
	start := time.Now()

	if p, err := locateAuthoredWorkflow(wfDir, "", snap, start); err == nil {
		t.Fatalf("expected error when no new file written, got %q", p)
	}
	if p, err := locateAuthoredWorkflow(wfDir, stale, snap, start); err == nil {
		t.Fatalf("expected error when target file was not updated, got %q", p)
	}

	fresh := filepath.Join(wfDir, "new.dwf.js")
	if err := os.WriteFile(fresh, []byte("workflow(async () => {});\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := locateAuthoredWorkflow(wfDir, "", snap, start)
	if err != nil || got != fresh {
		t.Fatalf("locateAuthoredWorkflow = %q, err=%v, want %q", got, err, fresh)
	}
}

func TestValidateSource_ConsoleDiscard(t *testing.T) {
	src := `
for (let i = 0; i < 200; i++) {
  console.log("x".repeat(4096));
}
workflow(async () => {});
`
	if _, err := ValidateSource(src, ValidateOptions{WorkDir: t.TempDir()}); err != nil {
		t.Fatalf("ValidateSource with console.log failed: %v", err)
	}
}

type captureMaxTokensProvider struct {
	gotMaxTokens []*int
	writeTarget  string
	called       int
}

func (p *captureMaxTokensProvider) Chat(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	p.called++
	p.gotMaxTokens = append(p.gotMaxTokens, req.MaxTokens)
	if p.called == 1 && p.writeTarget != "" {
		_ = os.WriteFile(p.writeTarget, []byte("workflow(async () => {});\n"), 0o644)
	}
	return llm.ChatResponse{
		Message: models.Message{Role: models.RoleAI, Content: "done"},
	}, nil
}

func (p *captureMaxTokensProvider) Stream(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	resp, err := p.Chat(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan llm.StreamChunk, 2)
	ch <- llm.StreamChunk{Delta: resp.Message.Content}
	ch <- llm.StreamChunk{Done: true}
	close(ch)
	return ch, nil
}

func TestAuthor_ForwardsResolvedMaxOutputTokens(t *testing.T) {
	t.Setenv(agent.EnvMaxOutputTokens, "32768")
	workDir := t.TempDir()
	outPath := filepath.Join(WorkflowDir(workDir), "smoke.dwf.js")

	prov := &captureMaxTokensProvider{writeTarget: outPath}
	reg := llm.NewSingleModelRegistry("mock", "mock-model", "")
	reg.InjectProvider("mock", "", "", prov)

	res, err := Author(context.Background(), AuthorConfig{
		WorkDir:       workDir,
		ModelRegistry: reg,
		OutputPath:    "smoke.dwf.js",
		Goal:          "create a smoke workflow",
	})
	if err != nil {
		t.Fatalf("Author failed: %v", err)
	}
	if res.OutputPath != outPath {
		t.Fatalf("OutputPath = %q, want %q", res.OutputPath, outPath)
	}
	if len(prov.gotMaxTokens) == 0 {
		t.Fatal("provider was never called")
	}
	for i, got := range prov.gotMaxTokens {
		if got == nil || *got != 32768 {
			t.Fatalf("request #%d MaxTokens = %v, want 32768", i+1, got)
		}
	}
}

func TestValidateSource_RejectsUnknownOptionKeys(t *testing.T) {
	cases := []struct {
		name   string
		script string
		want   string
	}{
		{
			name: "defineAgent unknown key",
			script: `
defineAgent("reviewer", { maxToolcall: 10 });
workflow(async () => {});
`,
			want: "defineAgent: unknown option 'maxToolcall'",
		},
		{
			name: "artifact.board unknown key",
			script: `
artifact.board("bugs", { key: "id", extra: true });
workflow(async () => {});
`,
			want: "artifact.board: unknown option 'extra'",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateSource(tc.script, ValidateOptions{
				WorkDir:        t.TempDir(),
				AvailableTools: sampleAvailableTools(),
			})
			if err == nil {
				t.Fatalf("expected validation error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

func TestValidateSource_TypecheckMissingTSC(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	src := `workflow(async () => {});`
	rep, err := ValidateSource(src, ValidateOptions{
		WorkDir:   t.TempDir(),
		Typecheck: true,
	})
	if err != nil {
		t.Fatalf("expected nil error when tsc is missing, got: %v", err)
	}
	if !strings.Contains(rep.TypecheckNote, "未做类型检查") {
		t.Fatalf("TypecheckNote = %q, want skipped note containing 未做类型检查", rep.TypecheckNote)
	}
}

func TestValidateSource_TypecheckWithFakeTSC(t *testing.T) {
	binDir := t.TempDir()
	argsLog := filepath.Join(binDir, "tsc_args.txt")
	fakeTSC := filepath.Join(binDir, "tsc")
	scriptBody := `#!/bin/sh
printf '%s\n' "$@" > "` + argsLog + `"
if [ "$FAKE_TSC_FAIL" = "1" ]; then
  last=""
  for a in "$@"; do last="$a"; done
  printf '%s(3,12): error TS2345: Argument of type is not assignable.\n' "$last"
  printf '  Object literal may only specify known properties.\n'
  exit 2
fi
exit 0
`
	if err := os.WriteFile(fakeTSC, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}

	src := `workflow(async () => {});`

	// Passing case.
	rep, err := ValidateSource(src, ValidateOptions{
		WorkDir:   t.TempDir(),
		Filename:  "demo.dwf.js",
		Typecheck: true,
		TSCPath:   fakeTSC,
	})
	if err != nil {
		t.Fatalf("expected pass, got: %v", err)
	}
	if rep.TypecheckNote != "" {
		t.Fatalf("expected empty TypecheckNote when tsc ran, got %q", rep.TypecheckNote)
	}
	rawArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	argStr := string(rawArgs)
	for _, wantFlag := range []string{"--noEmit", "--allowJs", "--checkJs", "es2023", "workflow.d.ts", "demo.dwf.js"} {
		if !strings.Contains(argStr, wantFlag) {
			t.Fatalf("tsc args %q missing %q", argStr, wantFlag)
		}
	}

	// Failing case: diagnostic should normalize temp path to Filename and group continuation lines.
	t.Setenv("FAKE_TSC_FAIL", "1")
	rep, err = ValidateSource(src, ValidateOptions{
		WorkDir:   t.TempDir(),
		Filename:  "demo.dwf.js",
		Typecheck: true,
		TSCPath:   fakeTSC,
	})
	if err == nil {
		t.Fatal("expected error when fake tsc fails")
	}
	if len(rep.Errors) != 1 {
		t.Fatalf("len(rep.Errors) = %d, want 1 (%v)", len(rep.Errors), rep.Errors)
	}
	if !strings.Contains(rep.Errors[0], "demo.dwf.js(3,12): error TS2345") {
		t.Fatalf("diagnostic = %q, want normalized demo.dwf.js path", rep.Errors[0])
	}
	if !strings.Contains(rep.Errors[0], "Object literal may only specify known properties.") {
		t.Fatalf("diagnostic = %q, want continuation line preserved", rep.Errors[0])
	}
}

func TestValidateFile_TypecheckFindsNodeModulesTSC(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	workDir := t.TempDir()
	binDir := filepath.Join(workDir, "node_modules", ".bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(workDir, "ran.txt")
	fakeTSC := filepath.Join(binDir, "tsc")
	if err := os.WriteFile(fakeTSC, []byte("#!/bin/sh\nprintf '%s\n' \"$@\" > \""+marker+"\"\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := EnsureDTS(workDir); err != nil {
		t.Fatal(err)
	}
	wfPath := filepath.Join(WorkflowDir(workDir), "ok.dwf.js")
	if err := os.WriteFile(wfPath, []byte("workflow(async () => {});\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := ValidateFile(wfPath, ValidateOptions{
		WorkDir:   workDir,
		Typecheck: true,
	})
	if err != nil {
		t.Fatalf("ValidateFile failed: %v", err)
	}
	if rep.TypecheckNote != "" {
		t.Fatalf("unexpected TypecheckNote: %q", rep.TypecheckNote)
	}
	ran, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("expected node_modules/.bin/tsc to run: %v", err)
	}
	if !strings.Contains(string(ran), wfPath) {
		t.Fatalf("expected tsc to receive %q directly, got %q", wfPath, string(ran))
	}
}

func TestWorkflowDTS_DeclaresConsole(t *testing.T) {
	if !strings.Contains(WorkflowDTS, "declare const console:") {
		t.Fatalf("WorkflowDTS must declare console so tsc --lib es2023 does not report TS2584")
	}
}

func TestValidateFile_TypecheckRefreshesStaleDTS(t *testing.T) {
	workDir := t.TempDir()
	wfDir := WorkflowDir(workDir)
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Simulate a stale workflow.d.ts from an older deepai version lacking console.
	dtsPath := filepath.Join(wfDir, "workflow.d.ts")
	if err := os.WriteFile(dtsPath, []byte("// stale dts\ndeclare function phase(name: string): void;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wfPath := filepath.Join(wfDir, "console_ok.dwf.js")
	if err := os.WriteFile(wfPath, []byte("workflow(async () => {\n  console.log('ok');\n});\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	capturedDTS := filepath.Join(workDir, "captured_dts.txt")
	fakeTSC := filepath.Join(t.TempDir(), "tsc")
	scriptBody := `#!/bin/sh
for a in "$@"; do
  case "$a" in
    *workflow.d.ts) cp "$a" "` + capturedDTS + `" ;;
  esac
done
if ! grep -q "declare const console:" "` + capturedDTS + `"; then
  echo "TS2584: Cannot find name 'console'." >&2
  exit 2
fi
exit 0
`
	if err := os.WriteFile(fakeTSC, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := ValidateFile(wfPath, ValidateOptions{
		WorkDir:   workDir,
		Typecheck: true,
		TSCPath:   fakeTSC,
	}); err != nil {
		t.Fatalf("ValidateFile failed on stale workflow.d.ts: %v", err)
	}
	got, err := os.ReadFile(capturedDTS)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "declare const console:") {
		t.Fatalf("expected refreshed workflow.d.ts passed to tsc, got: %s", string(got))
	}
}

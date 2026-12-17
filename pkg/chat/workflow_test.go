package chat

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMatchSlashCommands_IncludesWorkflow(t *testing.T) {
	matches := matchSlashCommands("work")
	if len(matches) != 1 || matches[0].Name != "workflow" {
		t.Fatalf("expected [workflow], got %+v", matches)
	}
}

func TestHandleWorkflowCommand_ListValidateRunClean(t *testing.T) {
	workDir := t.TempDir()
	wfDir := filepath.Join(workDir, ".deepai", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := `/* deepai-workflow
name: demo
description: REPL smoke workflow
args:
  tag: { type: string, default: "v1" }
*/
workflow(async () => {
  log("tag=" + args.tag);
  await artifact.markdown("report", "# " + args.tag + "\n", { primary: true });
});
`
	if err := os.WriteFile(filepath.Join(wfDir, "demo.dwf.js"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}

	ui := &mockUI{}
	r := &ChatRepl{
		cfg: ReplConfig{WorkDir: workDir},
		ui:  ui,
	}

	r.handleWorkflowCommand(context.Background(), "list")
	if len(ui.infoMsgs) == 0 || !strings.Contains(ui.infoMsgs[len(ui.infoMsgs)-1], "demo") {
		t.Fatalf("list output missing demo: %v", ui.infoMsgs)
	}

	r.handleWorkflowCommand(context.Background(), "validate demo")
	if !strings.Contains(ui.infoMsgs[len(ui.infoMsgs)-1], "校验通过") {
		t.Fatalf("validate failed: %v", ui.infoMsgs[len(ui.infoMsgs)-1])
	}

	r.handleWorkflowCommand(context.Background(), "run demo tag=hello")
	last := ui.infoMsgs[len(ui.infoMsgs)-1]
	if !strings.Contains(last, "outcome=ok") || !strings.Contains(last, "report.md") {
		t.Fatalf("run did not succeed: %s", last)
	}
	if ui.flushes == 0 {
		t.Fatalf("expected FlushSubagentBlock to be called after workflow run")
	}

	r.handleWorkflowCommand(context.Background(), "clean --all")
	if !strings.Contains(ui.infoMsgs[len(ui.infoMsgs)-1], "已清理 1 个运行记录") {
		t.Fatalf("expected 1 cleaned run, got: %s", ui.infoMsgs[len(ui.infoMsgs)-1])
	}
}

func TestHandleWorkflowCommand_ValidateRespectsPluginAgentDirs(t *testing.T) {
	workDir := t.TempDir()
	pluginAgents := t.TempDir()
	if err := os.WriteFile(filepath.Join(pluginAgents, "my-auditor.md"), []byte("---\nname: my-auditor\ndescription: plugin auditor\n---\nYou are an auditor.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	wfDir := filepath.Join(workDir, ".deepai", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := `/* deepai-workflow
name: plugin-check
description: uses plugin agent
*/
const Auditor = defineAgent("auditor", { type: "my-auditor" });
workflow(async () => {
  void Auditor;
});
`
	if err := os.WriteFile(filepath.Join(wfDir, "plugin-check.dwf.js"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}

	ui := &mockUI{}
	r := &ChatRepl{
		cfg: ReplConfig{
			WorkDir:         workDir,
			PluginAgentDirs: []string{pluginAgents},
		},
		ui: ui,
	}

	r.handleWorkflowCommand(context.Background(), "validate plugin-check")
	last := ui.infoMsgs[len(ui.infoMsgs)-1]
	if !strings.Contains(last, "校验通过") {
		t.Fatalf("expected plugin agent to pass validation, got: %s", last)
	}
}

func TestHandleWorkflowCommand_ValidateSpacePathAndUnknownFlag(t *testing.T) {
	workDir := t.TempDir()
	spacedDir := filepath.Join(workDir, "dir with space")
	if err := os.MkdirAll(spacedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wfPath := filepath.Join(spacedDir, "ok.dwf.js")
	if err := os.WriteFile(wfPath, []byte("workflow(async () => {});\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ui := &mockUI{}
	r := &ChatRepl{
		cfg: ReplConfig{WorkDir: workDir},
		ui:  ui,
	}

	// Path containing spaces should not be truncated.
	r.handleWorkflowCommand(context.Background(), "validate "+wfPath)
	if last := ui.infoMsgs[len(ui.infoMsgs)-1]; !strings.Contains(last, "校验通过") {
		t.Fatalf("expected spaced path to pass validation, got: %s", last)
	}

	// Path containing spaces with trailing --typecheck should also work.
	t.Setenv("PATH", t.TempDir())
	r.handleWorkflowCommand(context.Background(), "validate "+wfPath+" --typecheck")
	if last := ui.infoMsgs[len(ui.infoMsgs)-1]; !strings.Contains(last, "校验通过") || !strings.Contains(last, "note:") {
		t.Fatalf("expected spaced path with --typecheck to pass with note, got: %s", last)
	}

	// Unknown flag typo must not be silently ignored.
	r.handleWorkflowCommand(context.Background(), "validate "+wfPath+" --typechek")
	if last := ui.infoMsgs[len(ui.infoMsgs)-1]; !strings.Contains(last, "未知参数：--typechek") {
		t.Fatalf("expected unknown flag error, got: %s", last)
	}
}

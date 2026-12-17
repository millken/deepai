package commands

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
)

func TestAddWorkflow_RegistersSubcommands(t *testing.T) {
	root := &cobra.Command{Use: "deepai"}
	addWorkflow(root)

	wfCmd, _, err := root.Find([]string{"workflow"})
	if err != nil || wfCmd == nil || wfCmd.Name() != "workflow" {
		t.Fatalf("workflow command not registered: err=%v cmd=%v", err, wfCmd)
	}

	wantSubs := []string{"new", "run", "validate", "list", "clean"}
	for _, sub := range wantSubs {
		c, _, err := wfCmd.Find([]string{sub})
		if err != nil || c == nil || c.Name() != sub {
			t.Errorf("subcommand %q not registered: err=%v cmd=%v", sub, err, c)
		}
	}
}

func TestWorkflowCLI_ValidateListClean(t *testing.T) {
	workDir := t.TempDir()
	wfDir := filepath.Join(workDir, ".deepai", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := `/* deepai-workflow
name: smoke
description: CLI smoke test workflow
args:
  target: { type: string, default: "." }
*/
const Finding = defineSchema("Finding", {
  type: "object",
  properties: { title: { type: "string" } },
  required: ["title"],
});
workflow(async () => {
  await artifact.markdown("report", "# ok\n", { primary: true });
});
`
	if err := os.WriteFile(filepath.Join(wfDir, "smoke.dwf.js"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Chdir(workDir)

	root := &cobra.Command{Use: "deepai"}
	addWorkflow(root)

	for _, args := range [][]string{
		{"workflow", "list"},
		{"workflow", "validate", "smoke"},
		{"workflow", "validate", "--typecheck", "smoke"},
		{"workflow", "clean", "--all"},
	} {
		root.SetArgs(args)
		if err := root.Execute(); err != nil {
			t.Fatalf("execute %v failed: %v", args, err)
		}
	}
}

package commands

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/millken/deepai/pkg/agent"
	"github.com/millken/deepai/pkg/claudeplugin"
	"github.com/millken/deepai/pkg/llm"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/runcode"
	"github.com/millken/deepai/pkg/skill"
	"github.com/millken/deepai/pkg/tools"
	"github.com/millken/deepai/pkg/tools/builtin"
	"github.com/millken/deepai/pkg/workflow"
	"github.com/millken/deepai/pkg/workflowauthor"
	"github.com/spf13/cobra"
)

func addWorkflow(topLevel *cobra.Command) {
	wfCmd := &cobra.Command{
		Use:   "workflow",
		Short: "Create, validate, run, list, and clean scripted multi-agent workflows",
	}

	wfCmd.AddCommand(
		newWorkflowNewCmd(),
		newWorkflowRunCmd(),
		newWorkflowValidateCmd(),
		newWorkflowListCmd(),
		newWorkflowCleanCmd(),
	)

	topLevel.AddCommand(wfCmd)
}

func newWorkflowNewCmd() *cobra.Command {
	var (
		outputPath  string
		modelFlag   string
		dryRunAfter bool
	)
	cmd := &cobra.Command{
		Use:   "new <requirement>",
		Short: "Probe the repository and author a validated .dwf.js workflow",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			goal := strings.TrimSpace(strings.Join(args, " "))
			workDir, err := os.Getwd()
			if err != nil {
				return err
			}
			env, err := buildWorkflowEnv(workDir, modelFlag)
			if err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "[workflow:new] 正在勘探仓库并生成工作流...\n")
			res, err := workflowauthor.Author(cmd.Context(), workflowauthor.AuthorConfig{
				WorkDir:         workDir,
				ModelRegistry:   env.modelRegistry,
				ModelAlias:      modelFlag,
				ContextWindow:   env.contextWindow,
				ReasoningEffort: env.reasoningEffort,
				Temperature:     env.temperature,
				PluginAgentDirs: env.pluginAgentDirs,
				AvailableTools:  env.toolRegistry.List(),
				OutputPath:      outputPath,
				Goal:            goal,
				OnEvent: func(ev agent.AgentEvent) {
					if ev.Type == agent.AgentEventToolCallStart && ev.ToolEvent != nil {
						fmt.Fprintf(os.Stderr, "  [tool] %s\n", ev.ToolEvent.Name)
					}
				},
			})
			if err != nil {
				return err
			}
			fmt.Println(res.Response)
			if res.OutputPath != "" {
				fmt.Fprintf(os.Stderr, "\n[workflow:new] 脚本路径: %s\n", res.OutputPath)
				if dryRunAfter {
					fmt.Fprintf(os.Stderr, "[workflow:new] 启动 --dry-run 试跑...\n")
					return executeWorkflowCLI(cmd.Context(), workDir, res.OutputPath, nil, true, 4, 0, modelFlag)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&outputPath, "output", "o", "", "Output path under .deepai/workflows/ (e.g. .deepai/workflows/bug-hunt.dwf.js)")
	cmd.Flags().StringVarP(&modelFlag, "model", "m", "", "Override model alias from config")
	cmd.Flags().BoolVar(&dryRunAfter, "dry-run-after", false, "Run the generated workflow immediately with --dry-run")
	return cmd
}

func newWorkflowRunCmd() *cobra.Command {
	var (
		rawArgs         []string
		dryRun          bool
		concurrency     int
		maxTokensBudget int64
		modelFlag       string
	)
	cmd := &cobra.Command{
		Use:   "run <name|path>",
		Short: "Execute a .dwf.js workflow",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			workDir, err := os.Getwd()
			if err != nil {
				return err
			}
			argMap, err := parseKeyValArgs(rawArgs)
			if err != nil {
				return err
			}
			return executeWorkflowCLI(cmd.Context(), workDir, args[0], argMap, dryRun, concurrency, maxTokensBudget, modelFlag)
		},
	}
	cmd.Flags().StringArrayVar(&rawArgs, "arg", nil, "Workflow argument in key=value form (repeatable)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Set args.dryRun=true")
	cmd.Flags().IntVar(&concurrency, "concurrency", 4, "Max concurrent subagent calls")
	cmd.Flags().Int64Var(&maxTokensBudget, "max-tokens-budget", 0, "Total workflow token guardrail (0=unlimited)")
	cmd.Flags().StringVarP(&modelFlag, "model", "m", "", "Override model alias from config")
	return cmd
}

func newWorkflowValidateCmd() *cobra.Command {
	var typecheck bool
	cmd := &cobra.Command{
		Use:   "validate <name|path>",
		Short: "Statically validate all schemas, agents, tools, and two-phase contract of a workflow",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			workDir, err := os.Getwd()
			if err != nil {
				return err
			}
			wfPath, err := workflow.ResolveWorkflowPath(workDir, args[0])
			if err != nil {
				return err
			}
			pluginAgentDirs := discoverPluginAgentDirs(workDir)
			availTools := buildValidationTools(workDir)
			rep, err := workflow.ValidateFile(wfPath, workflow.ValidateOptions{
				WorkDir:         workDir,
				PluginAgentDirs: pluginAgentDirs,
				AvailableTools:  availTools,
				Typecheck:       typecheck,
				ValidateAgent:   agent.ValidateSubagentSpec,
			})
			if err != nil {
				return err
			}
			fmt.Printf("OK: %s\n", wfPath)
			fmt.Printf("  schemas (%d): %s\n", len(rep.Schemas), strings.Join(rep.Schemas, ", "))
			fmt.Printf("  agents  (%d): %s\n", len(rep.Agents), strings.Join(rep.Agents, ", "))
			if len(rep.Boards) > 0 {
				fmt.Printf("  boards  (%d): %s\n", len(rep.Boards), strings.Join(rep.Boards, ", "))
			}
			if rep.TypecheckNote != "" {
				fmt.Printf("  note: %s\n", rep.TypecheckNote)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&typecheck, "typecheck", false, "Run optional TypeScript check (tsc --noEmit --allowJs --checkJs) when tsc is available")
	return cmd
}

func newWorkflowListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List available workflows in .deepai/workflows/",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			workDir, err := os.Getwd()
			if err != nil {
				return err
			}
			items, err := workflow.ListWorkflows(workDir)
			if err != nil {
				return err
			}
			if len(items) == 0 {
				fmt.Printf("No workflows found in %s\n", workflow.WorkflowDir(workDir))
				return nil
			}
			for _, it := range items {
				if it.HeaderErr != "" {
					fmt.Printf("  %-24s [header error: %s]\n", it.Name, it.HeaderErr)
					continue
				}
				desc := it.Description
				if desc == "" {
					desc = "(no description)"
				}
				fmt.Printf("  %-24s %s\n", it.Name, desc)
				if len(it.Args) > 0 {
					names := make([]string, 0, len(it.Args))
					for k := range it.Args {
						names = append(names, k)
					}
					slices.Sort(names)
					fmt.Printf("  %-24s args: %s\n", "", strings.Join(names, ", "))
				}
			}
			return nil
		},
	}
}

func newWorkflowCleanCmd() *cobra.Command {
	var (
		all       bool
		olderThan time.Duration
		force     bool
	)
	cmd := &cobra.Command{
		Use:   "clean",
		Short: "Clean expired workflow run artifacts and finished managed worktrees",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			workDir, err := os.Getwd()
			if err != nil {
				return err
			}
			res, err := workflow.Clean(cmd.Context(), workDir, workflow.CleanOptions{
				All:       all,
				OlderThan: olderThan,
				Force:     force,
			})
			if err != nil {
				return err
			}
			fmt.Printf("Removed %d run(s), %d worktree(s).\n", len(res.RemovedRuns), len(res.RemovedWorktrees))
			for _, sk := range res.SkippedWorktrees {
				fmt.Printf("  skipped %s: %s\n", sk.Path, sk.Reason)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "Remove all run directories regardless of age")
	cmd.Flags().DurationVar(&olderThan, "older-than", 168*time.Hour, "Remove run directories older than this duration")
	cmd.Flags().BoolVar(&force, "force", false, "Also remove worktrees with unpushed commits or dirty state")
	return cmd
}

func executeWorkflowCLI(
	ctx context.Context,
	workDir, nameOrPath string,
	rawArgs map[string]string,
	dryRun bool,
	concurrency int,
	maxTokensBudget int64,
	modelFlag string,
) error {
	wfPath, err := workflow.ResolveWorkflowPath(workDir, nameOrPath)
	if err != nil {
		return err
	}
	scriptBytes, err := os.ReadFile(wfPath)
	if err != nil {
		return fmt.Errorf("read workflow %q: %w", wfPath, err)
	}
	env, err := buildWorkflowEnv(workDir, modelFlag)
	if err != nil {
		return err
	}

	runner := workflow.NewRunner(workflow.RunnerConfig{
		WorkDir:             workDir,
		Executor:            env.executor,
		MaxAgentConcurrency: concurrency,
		MaxTokensBudget:     maxTokensBudget,
		OnEvent: func(ev workflow.Event) {
			printWorkflowEvent(ev)
		},
	})

	stem := strings.TrimSuffix(filepath.Base(wfPath), ".dwf.js")
	res, runErr := runner.Run(ctx, workflow.RunOptions{
		Name:     stem,
		Filename: filepath.Base(wfPath),
		Script:   string(scriptBytes),
		RawArgs:  rawArgs,
		DryRun:   dryRun,
	})

	fmt.Printf("\n[workflow:done] outcome=%s duration=%dms tokens=%d agents=%d world=%d\n",
		res.Summary.Outcome,
		res.Summary.DurationMS,
		res.Summary.TotalTokens,
		res.Summary.AgentCalls,
		res.Summary.WorldCalls,
	)
	if res.Summary.PrimaryArtifact != "" {
		fmt.Printf("  report:  %s\n", res.Summary.PrimaryArtifact)
	}
	if res.Summary.OutDir != "" {
		fmt.Printf("  summary: %s\n", filepath.Join(res.Summary.OutDir, "summary.json"))
	}
	return runErr
}

func printWorkflowEvent(ev workflow.Event) {
	switch ev.Type {
	case "phase":
		fmt.Printf("\n[phase] %s\n", ev.Phase)
	case "log":
		fmt.Printf("[log] %s\n", ev.Message)
	case "agent_start":
		fmt.Printf("[agent:start] %s\n", ev.Message)
	case "agent_end":
		if errStr, _ := ev.Data["error"].(string); errStr != "" {
			fmt.Printf("[agent:done] %s (error: %s)\n", ev.Message, errStr)
		} else if sErr, _ := ev.Data["schema_err"].(string); sErr != "" {
			fmt.Printf("[agent:done] %s (schema_err: %s)\n", ev.Message, sErr)
		} else {
			fmt.Printf("[agent:done] %s\n", ev.Message)
		}
	case "world_run":
		fmt.Printf("[world.run] %v (exit=%v, %vms)\n", ev.Data["cmd"], ev.Data["exit_code"], ev.Data["duration_ms"])
	case "board_item":
		fmt.Printf("[board:%v] %v\n", ev.Data["board_id"], ev.Data["key"])
	case "artifact":
		fmt.Printf("[artifact] %s\n", ev.Message)
	}
}

func parseKeyValArgs(items []string) (map[string]string, error) {
	out := make(map[string]string, len(items))
	for _, it := range items {
		k, v, ok := strings.Cut(it, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid --arg %q: expected key=value", it)
		}
		out[k] = v
	}
	return out, nil
}

type workflowRuntimeEnv struct {
	modelRegistry   *llm.ModelRegistry
	toolRegistry    *tools.Registry
	executor        *agent.SubagentExecutor
	pluginAgentDirs []string
	contextWindow   int
	reasoningEffort string
	temperature     *float64
}

func buildWorkflowEnv(workDir, modelOverride string) (*workflowRuntimeEnv, error) {
	cfg, err := LoadConfig(ConfigFile())
	if err != nil {
		return nil, err
	}
	applyTokenEfficiencyEnv(cfg)
	if cfg.Provider == "" && len(cfg.Models) == 0 {
		return nil, fmt.Errorf("no provider configured; run `deepai setup` first")
	}

	var modelRegistry *llm.ModelRegistry
	if len(cfg.Models) > 0 {
		defaultName := resolveDefaultAlias(cfg.Models, modelOverride, cfg.Model)
		modelRegistry, err = llm.NewModelRegistry(cfg.Models, defaultName)
		if err != nil {
			return nil, fmt.Errorf("build model registry: %w", err)
		}
		if modelOverride != "" && !modelRegistry.Has(modelOverride) {
			def, _ := modelRegistry.Resolve(defaultName)
			provider := def.Provider
			if provider == "" {
				provider = cfg.Provider
			}
			tmpReg, err2 := llm.NewModelRegistry(append(cfg.Models, llm.ModelDef{
				Name: modelOverride, Provider: provider, Model: modelOverride, BaseURL: cfg.BaseURL,
			}), modelOverride)
			if err2 != nil {
				return nil, fmt.Errorf("build model registry with -m override: %w", err2)
			}
			modelRegistry = tmpReg
		}
	} else {
		modelName := cfg.Model
		if modelOverride != "" {
			modelName = modelOverride
		}
		if modelName == "" {
			modelName = "default"
		}
		modelRegistry = llm.NewSingleModelRegistry(cfg.Provider, modelName, cfg.BaseURL)
	}

	if cfg.ContextWindow <= 0 {
		cfg.ContextWindow = 192000
	}

	plugins, _ := claudeplugin.Discover(workDir)
	var pluginRoots, pluginAgentDirs []string
	for _, p := range plugins {
		pluginRoots = append(pluginRoots, p.SkillRoot())
		pluginAgentDirs = append(pluginAgentDirs, p.AgentDir())
	}

	skillReg := skill.NewRegistry()
	_ = skillReg.LoadAllReported(workDir, pluginRoots)

	var instructions string
	for _, p := range []string{GlobalInstructions(), ProjectInstructions(workDir)} {
		if data, rerr := os.ReadFile(p); rerr == nil && len(data) > 0 {
			if instructions != "" {
				instructions += "\n\n"
			}
			instructions += string(data)
		}
	}

	toolReg := tools.NewRegistry()
	for _, tl := range buildValidationTools(workDir) {
		_ = toolReg.Register(tl)
	}

	exec := agent.NewSubagentExecutor(modelRegistry, toolReg, nil).
		WithWorkDir(workDir).
		WithSkillRegistry(skillReg).
		WithPluginAgentDirs(pluginAgentDirs).
		WithContextWindow(cfg.ContextWindow).
		WithMaxTokens(subagentMaxTokens()).
		WithReasoningEffort(strings.TrimSpace(cfg.ReasoningEffort)).
		WithTemperature(cfg.Temperature).
		WithInstructions(instructions)

	return &workflowRuntimeEnv{
		modelRegistry:   modelRegistry,
		toolRegistry:    toolReg,
		executor:        exec,
		pluginAgentDirs: pluginAgentDirs,
		contextWindow:   cfg.ContextWindow,
		reasoningEffort: strings.TrimSpace(cfg.ReasoningEffort),
		temperature:     cfg.Temperature,
	}, nil
}

func discoverPluginAgentDirs(workDir string) []string {
	plugins, _ := claudeplugin.Discover(workDir)
	dirs := make([]string, 0, len(plugins))
	for _, p := range plugins {
		dirs = append(dirs, p.AgentDir())
	}
	return dirs
}

func buildValidationTools(workDir string) []models.Tool {
	var out []models.Tool
	out = append(out, builtin.BashTool())
	out = append(out, builtin.FileTools()...)
	out = append(out, builtin.WebTools()...)
	out = append(out, builtin.TodoWriteTool())
	out = append(out, builtin.MemoryFileTool(workDir))
	out = append(out, runcode.RunCodeTool())
	return out
}

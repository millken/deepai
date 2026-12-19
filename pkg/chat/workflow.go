package chat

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
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/subagent"
	"github.com/millken/deepai/pkg/tools"
	"github.com/millken/deepai/pkg/workflow"
	"github.com/millken/deepai/pkg/workflowauthor"
)

func (r *ChatRepl) handleWorkflowCommand(parentCtx context.Context, rawArgs string) {
	fields := strings.Fields(strings.TrimSpace(rawArgs))
	if len(fields) == 0 || fields[0] == "list" {
		r.workflowList()
		return
	}

	sub := fields[0]
	rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rawArgs), sub))
	switch sub {
	case "validate":
		if rest == "" {
			r.ui.Info("  用法：/workflow validate <name|path> [--typecheck]")
			return
		}
		r.workflowValidate(rest)
	case "new":
		if rest == "" {
			r.ui.Info("  用法：/workflow new <需求描述>")
			return
		}
		r.workflowNew(parentCtx, rest)
	case "run":
		if len(fields) < 2 {
			r.ui.Info("  用法：/workflow run <name|path> [k=v ...] [--dry-run]")
			return
		}
		r.workflowRun(parentCtx, fields[1], fields[2:])
	case "clean":
		r.workflowClean(parentCtx, fields[1:])
	default:
		r.ui.Info("  用法：/workflow [list|new <需求>|validate <name>|run <name> [k=v] [--dry-run]|clean [--all] [--older-than 168h] [--force]]")
	}
}

func (r *ChatRepl) workflowList() {
	items, err := workflow.ListWorkflows(r.cfg.WorkDir)
	if err != nil {
		r.ui.Info(fmt.Sprintf("  列出工作流失败：%v", err))
		return
	}
	if len(items) == 0 {
		r.ui.Info(fmt.Sprintf("  未找到工作流（目录：%s）。使用 /workflow new <需求描述> 生成。", workflow.WorkflowDir(r.cfg.WorkDir)))
		return
	}
	var b strings.Builder
	b.WriteString("\n  可用工作流：\n")
	for _, it := range items {
		if it.HeaderErr != "" {
			fmt.Fprintf(&b, "    %-22s [header 错误: %s]\n", it.Name, it.HeaderErr)
			continue
		}
		desc := it.Description
		if desc == "" {
			desc = "(无描述)"
		}
		fmt.Fprintf(&b, "    %-22s %s\n", it.Name, desc)
		if len(it.Args) > 0 {
			names := make([]string, 0, len(it.Args))
			for k := range it.Args {
				names = append(names, k)
			}
			slices.Sort(names)
			fmt.Fprintf(&b, "    %-22s args: %s\n", "", strings.Join(names, ", "))
		}
	}
	r.ui.Info(b.String())
}

func (r *ChatRepl) workflowValidate(rawArgs string) {
	trimmed := strings.TrimSpace(rawArgs)
	typecheck := false
	switch {
	case trimmed == "--typecheck":
		r.ui.Info("  用法：/workflow validate <name|path> [--typecheck]")
		return
	case strings.HasPrefix(trimmed, "--typecheck ") || strings.HasPrefix(trimmed, "--typecheck\t"):
		typecheck = true
		trimmed = strings.TrimSpace(trimmed[len("--typecheck"):])
	case strings.HasSuffix(trimmed, " --typecheck") || strings.HasSuffix(trimmed, "\t--typecheck"):
		typecheck = true
		trimmed = strings.TrimSpace(trimmed[:len(trimmed)-len("--typecheck")])
	}
	if trimmed == "" {
		r.ui.Info("  用法：/workflow validate <name|path> [--typecheck]")
		return
	}
	for _, tok := range strings.Fields(trimmed) {
		if strings.HasPrefix(tok, "-") {
			r.ui.Info(fmt.Sprintf("  未知参数：%s\n  用法：/workflow validate <name|path> [--typecheck]", tok))
			return
		}
	}
	wfPath, err := workflow.ResolveWorkflowPath(r.cfg.WorkDir, trimmed)
	if err != nil {
		r.ui.Info(fmt.Sprintf("  校验失败：%v", err))
		return
	}
	var avail []models.Tool
	if r.cfg.ToolRegistry != nil {
		avail = r.cfg.ToolRegistry.List()
	}
	rep, err := workflow.ValidateFile(wfPath, workflow.ValidateOptions{
		WorkDir:         r.cfg.WorkDir,
		PluginAgentDirs: r.workflowPluginAgentDirs(),
		AvailableTools:  avail,
		Typecheck:       typecheck,
		ValidateAgent:   agent.ValidateSubagentSpec,
	})
	if err != nil {
		r.ui.Info(fmt.Sprintf("  校验未通过：%v", err))
		return
	}
	msg := fmt.Sprintf("  校验通过：%s\n    schemas(%d): %s\n    agents(%d): %s",
		wfPath, len(rep.Schemas), strings.Join(rep.Schemas, ", "), len(rep.Agents), strings.Join(rep.Agents, ", "))
	if rep.TypecheckNote != "" {
		msg += fmt.Sprintf("\n    note: %s", rep.TypecheckNote)
	}
	r.ui.Info(msg)
}

func (r *ChatRepl) workflowNew(parentCtx context.Context, goal string) {
	ctx, cancel := r.cancellableWorkflowContext(parentCtx, "workflow new")
	defer cancel()

	var avail []models.Tool
	if r.cfg.ToolRegistry != nil {
		avail = r.cfg.ToolRegistry.List()
	}
	res, err := workflowauthor.Author(ctx, workflowauthor.AuthorConfig{
		WorkDir:         r.cfg.WorkDir,
		ModelRegistry:   r.cfg.ModelRegistry,
		ModelAlias:      r.currentModel,
		ContextWindow:   r.currentContextWindow(),
		ReasoningEffort: r.currentReasoningEffort(),
		Temperature:     r.currentTemperature(),
		PluginAgentDirs: r.workflowPluginAgentDirs(),
		AvailableTools:  avail,
		Goal:            goal,
		OnEvent: func(ev agent.AgentEvent) {
			if ev.Type == agent.AgentEventToolCallStart && ev.ToolEvent != nil {
				r.ui.Info(fmt.Sprintf("  [workflow:new] ⚙ %s", ev.ToolEvent.Name))
			}
		},
	})
	if err != nil {
		r.ui.Info(fmt.Sprintf("  生成工作流失败：%v", err))
		return
	}
	r.ui.Info("\n" + res.Response)
	if res.OutputPath != "" {
		r.ui.Info(fmt.Sprintf("  脚本已落盘：%s", res.OutputPath))
	}
}

func (r *ChatRepl) workflowRun(parentCtx context.Context, nameOrPath string, extra []string) {
	wfPath, err := workflow.ResolveWorkflowPath(r.cfg.WorkDir, nameOrPath)
	if err != nil {
		r.ui.Info(fmt.Sprintf("  运行失败：%v", err))
		return
	}
	scriptBytes, err := os.ReadFile(wfPath)
	if err != nil {
		r.ui.Info(fmt.Sprintf("  读取脚本失败：%v", err))
		return
	}

	rawArgs := map[string]string{}
	dryRun := false
	for _, tok := range extra {
		if tok == "--dry-run" {
			dryRun = true
			continue
		}
		if k, v, ok := strings.Cut(tok, "="); ok && strings.TrimSpace(k) != "" {
			rawArgs[strings.TrimSpace(k)] = v
		}
	}

	exec := agent.NewSubagentExecutor(r.cfg.ModelRegistry, r.cfg.ToolRegistry, nil).
		WithWorkDir(r.cfg.WorkDir).
		WithContextWindow(r.currentContextWindow()).
		WithMaxTokens(r.cfg.SubagentMaxTokens).
		WithReasoningEffort(r.currentReasoningEffort()).
		WithTemperature(r.currentTemperature()).
		WithPluginAgentDirs(r.workflowPluginAgentDirs()).
		WithSkillRegistry(r.cfg.SkillRegistry).
		WithInstructions(r.cfg.SystemPrompt)

	ctx, cancel := r.cancellableWorkflowContext(parentCtx, "workflow run "+filepath.Base(wfPath))
	defer cancel()
	// The executor settings above follow r.currentModel, so roles without an
	// explicit `model:` must fall back to that same alias rather than the
	// registry default — otherwise model A would run with model B's context
	// window and reasoning effort after a /model switch.
	ctx = tools.WithSubagentConstraints(ctx, tools.SubagentConstraints{DefaultModel: r.currentModel})
	defer r.ui.FlushSubagentBlock()

	runner := workflow.NewRunner(workflow.RunnerConfig{
		WorkDir:  r.cfg.WorkDir,
		Executor: exec,
		OnEvent: func(ev workflow.Event) {
			switch ev.Type {
			case "phase":
				r.ui.Info(fmt.Sprintf("  [phase] %s", ev.Phase))
			case "board_item":
				r.ui.Info(fmt.Sprintf("  [board:%v] %v", ev.Data["board_id"], ev.Data["key"]))
			case "artifact":
				r.ui.Info(fmt.Sprintf("  [artifact] %s", ev.Message))
			}
		},
		OnSubagentEvent: func(ev subagent.TaskEvent) {
			r.ui.RenderSubagentEvent(ev)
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

	msg := fmt.Sprintf("  [workflow] outcome=%s duration=%dms tokens=%d agents=%d world=%d",
		res.Summary.Outcome, res.Summary.DurationMS, res.Summary.TotalTokens, res.Summary.AgentCalls, res.Summary.WorldCalls)
	if res.Summary.PrimaryArtifact != "" {
		msg += "\n  主报告：" + res.Summary.PrimaryArtifact
	}
	if res.Summary.OutDir != "" {
		msg += "\n  摘要：" + filepath.Join(res.Summary.OutDir, "summary.json")
	}
	if runErr != nil {
		msg += fmt.Sprintf("\n  错误：%v", runErr)
	}
	r.ui.Info(msg)
}

func (r *ChatRepl) workflowClean(parentCtx context.Context, flags []string) {
	opts := workflow.CleanOptions{OlderThan: 168 * time.Hour}
	for i := 0; i < len(flags); i++ {
		switch flags[i] {
		case "--all":
			opts.All = true
		case "--force":
			opts.Force = true
		case "--older-than":
			if i+1 >= len(flags) {
				r.ui.Info("  --older-than 需要时间参数（例如 168h）")
				return
			}
			i++
			d, err := time.ParseDuration(flags[i])
			if err != nil {
				r.ui.Info(fmt.Sprintf("  无效的 --older-than 参数 %q：%v", flags[i], err))
				return
			}
			opts.OlderThan = d
		}
	}
	res, err := workflow.Clean(parentCtx, r.cfg.WorkDir, opts)
	if err != nil {
		r.ui.Info(fmt.Sprintf("  清理失败：%v", err))
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "  已清理 %d 个运行记录、%d 个托管 worktree。", len(res.RemovedRuns), len(res.RemovedWorktrees))
	for _, sk := range res.SkippedWorktrees {
		fmt.Fprintf(&b, "\n    跳过 %s：%s", sk.Path, sk.Reason)
	}
	r.ui.Info(b.String())
}

func (r *ChatRepl) workflowPluginAgentDirs() []string {
	if r.cfg.PluginAgentDirs != nil {
		return r.cfg.PluginAgentDirs
	}
	if strings.TrimSpace(r.cfg.WorkDir) == "" {
		return nil
	}
	plugins, _ := claudeplugin.Discover(r.cfg.WorkDir)
	var dirs []string
	for _, p := range plugins {
		if dir := p.AgentDir(); dir != "" {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

func (r *ChatRepl) cancellableWorkflowContext(parentCtx context.Context, reason string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parentCtx)
	done := make(chan struct{})
	r.ui.WaitStart(reason)
	go func() {
		select {
		case <-r.ui.InterruptCh():
			cancel()
		case <-done:
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		close(done)
		cancel()
		r.ui.WaitEnd()
	}
}

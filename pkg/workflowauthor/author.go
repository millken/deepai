package workflowauthor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/millken/deepai/pkg/agent"
	"github.com/millken/deepai/pkg/llm"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools"
	"github.com/millken/deepai/pkg/tools/builtin"
	"github.com/millken/deepai/pkg/workflow"
)

// ProbeTool constructs the workflow_probe tool for the Workflow Authoring Agent.
func ProbeTool(workDir string) models.Tool {
	return models.Tool{
		Name: "workflow_probe",
		Description: "Run a read-only JavaScript probe inside the real workflow QuickJS VM (top-level await supported, no workflow() wrapper needed) " +
			"to test files.glob batching, git.status(), test commands via world.run(), and CLI availability. " +
			"defineAgent/worktreeAdd/artifact are disabled; capped at 60s and 10 world.run calls.",
		Groups:       []string{"workflow"},
		ParallelSafe: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"script": map[string]any{
					"type":        "string",
					"description": "JavaScript probe code (may use top-level await and return a JSON-serializable value)",
				},
			},
			"required": []any{"script"},
		},
		Handler: func(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
			script, _ := call.Arguments["script"].(string)
			if strings.TrimSpace(script) == "" {
				return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("script is required")
			}
			out := workflow.RunProbe(ctx, workDir, script)
			raw, _ := json.Marshal(out)
			return models.ToolResult{
				CallID:   call.ID,
				ToolName: call.Name,
				Content:  string(raw),
			}, nil
		},
	}
}

// ValidateTool constructs the workflow_validate tool for the Workflow Authoring Agent.
func ValidateTool(workDir string, pluginAgentDirs []string, availableTools []models.Tool) models.Tool {
	return models.Tool{
		Name: "workflow_validate",
		Description: "Statically validate a .dwf.js workflow file without executing workflow(fn): " +
			"checks /* deepai-workflow */ YAML header, every defineSchema (top-level type:\"object\" + JSON Schema validity), " +
			"every defineAgent (agent type + tool existence), artifact.board, single workflow(fn) registration, and zero top-level async I/O.",
		Groups:       []string{"workflow"},
		ParallelSafe: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "Repo-relative or absolute path to the .dwf.js workflow file (e.g. .deepai/workflows/bug-hunt.dwf.js)",
				},
			},
			"required": []any{"path"},
		},
		Handler: func(_ context.Context, call models.ToolCall) (models.ToolResult, error) {
			p, _ := call.Arguments["path"].(string)
			p = strings.TrimSpace(p)
			if p == "" {
				return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("path is required")
			}
			resolved := p
			if !filepath.IsAbs(resolved) {
				resolved = filepath.Join(workDir, resolved)
			}
			rep, err := workflow.ValidateFile(resolved, workflow.ValidateOptions{
				WorkDir:         workDir,
				PluginAgentDirs: pluginAgentDirs,
				AvailableTools:  availableTools,
				Typecheck:       true,
				ValidateAgent:   agent.ValidateSubagentSpec,
			})
			out := map[string]any{
				"valid":   err == nil,
				"schemas": rep.Schemas,
				"agents":  rep.Agents,
				"boards":  rep.Boards,
				"args":    rep.Header.Args,
			}
			if rep.TypecheckNote != "" {
				out["typecheckNote"] = rep.TypecheckNote
			}
			if err != nil {
				out["error"] = err.Error()
				out["errors"] = rep.Errors
			}
			raw, _ := json.Marshal(out)
			return models.ToolResult{
				CallID:   call.ID,
				ToolName: call.Name,
				Content:  string(raw),
			}, nil
		},
	}
}

// AuthorConfig configures the probe-driven Workflow Authoring Agent (`deepai workflow new`).
type AuthorConfig struct {
	WorkDir         string
	ModelRegistry   *llm.ModelRegistry
	ModelAlias      string
	ContextWindow   int
	ReasoningEffort string
	Temperature     *float64
	PluginAgentDirs []string
	AvailableTools  []models.Tool
	OutputPath      string // optional target path (must be inside .deepai/workflows/)
	Goal            string // natural-language workflow requirement
	OnEvent         func(agent.AgentEvent)
}

// AuthorResult holds the authored workflow summary and discovered script path.
type AuthorResult struct {
	OutputPath string
	Response   string
	Usage      *agent.Usage
}

// Author runs the 4-step probe-driven authoring loop (Recon -> Probe -> Author &
// Validate -> Deliver), confining all writes to <workDir>/.deepai/workflows/.
func Author(ctx context.Context, cfg AuthorConfig) (AuthorResult, error) {
	if strings.TrimSpace(cfg.WorkDir) == "" {
		return AuthorResult{}, fmt.Errorf("AuthorConfig.WorkDir is required")
	}
	if cfg.ModelRegistry == nil {
		return AuthorResult{}, fmt.Errorf("AuthorConfig.ModelRegistry is required")
	}
	if strings.TrimSpace(cfg.Goal) == "" {
		return AuthorResult{}, fmt.Errorf("workflow goal description is required")
	}

	if _, err := workflow.EnsureDTS(cfg.WorkDir); err != nil {
		return AuthorResult{}, err
	}

	modelAlias := strings.TrimSpace(cfg.ModelAlias)
	if modelAlias == "" {
		modelAlias = cfg.ModelRegistry.DefaultName()
	}
	provider, modelName, err := cfg.ModelRegistry.ProviderFor(modelAlias)
	if err != nil {
		return AuthorResult{}, fmt.Errorf("resolve model %q: %w", modelAlias, err)
	}

	// Build authoring tool registry: read-only recon + WriteRoot-confined writes + probe + validate.
	reg := tools.NewRegistry()
	for _, tl := range []models.Tool{
		builtin.ReadFileTool(),
		builtin.WriteFileTool(),
		builtin.EditFileTool(),
		builtin.GlobTool(),
		builtin.GrepTool(),
		builtin.CodeMapTool(),
		ProbeTool(cfg.WorkDir),
		ValidateTool(cfg.WorkDir, cfg.PluginAgentDirs, cfg.AvailableTools),
	} {
		_ = reg.Register(tl)
	}

	// Confine all writes to <workDir>/.deepai/workflows/.
	workflowsDir := workflow.WorkflowDir(cfg.WorkDir)
	realWorkflowsDir, err := filepath.EvalSymlinks(workflowsDir)
	if err != nil {
		realWorkflowsDir = workflowsDir
	}
	targetOutPath, err := resolveAuthorOutputPath(cfg.WorkDir, workflowsDir, realWorkflowsDir, cfg.OutputPath)
	if err != nil {
		return AuthorResult{}, err
	}

	runCtx := tools.WithWorkDir(ctx, cfg.WorkDir)
	runCtx = tools.WithWriteRoot(runCtx, workflowsDir)

	var prompt strings.Builder
	fmt.Fprintf(&prompt, "请为当前仓库生成一个新的 deepai workflow 脚本。\n\n需求描述：%s\n", cfg.Goal)
	if targetOutPath != "" {
		fmt.Fprintf(&prompt, "目标输出路径：%s（必须位于 .deepai/workflows/ 下且以 .dwf.js 结尾）\n", targetOutPath)
	}
	var agentTypes []string
	for _, info := range agent.EnumerateAgents(cfg.WorkDir, cfg.PluginAgentDirs) {
		agentTypes = append(agentTypes, string(info.Type))
	}
	fmt.Fprintf(&prompt, "当前仓库可用的 defineAgent type：%s（type 只能取自其中之一，省略即 general-purpose，严禁使用列表外的名称）\n", strings.Join(agentTypes, ", "))
	prompt.WriteString("\n请严格按 4 步闭环完成：1) 勘探项目与模块风险画像；2) 调用 workflow_probe 实测按模块分批的 glob 结果与构建/测试命令；3) 写入 .deepai/workflows/<slug>.dwf.js 并反复调用 workflow_validate 直至 valid=true；4) 输出脚本路径、覆盖的核心模块、参数表与首条 --dry-run 试跑命令。")

	ag := agent.New(agent.AgentConfig{
		LLMProvider:     provider,
		Tools:           reg,
		Model:           modelName,
		ContextWindow:   cfg.ContextWindow,
		MaxTokens:       new(agent.ResolveMaxOutputTokens()),
		ReasoningEffort: cfg.ReasoningEffort,
		Temperature:     cfg.Temperature,
		SystemPrompt:    authorSystemPrompt,
		WorkDir:         cfg.WorkDir,
		NonInteractive:  true,
		MaxToolCalls:    100,
	})

	eventsDone := make(chan struct{})
	go func() {
		defer close(eventsDone)
		for ev := range ag.Events() {
			if cfg.OnEvent != nil {
				cfg.OnEvent(ev)
			}
		}
	}()

	beforeSnap := snapshotWorkflowFiles(workflowsDir)
	startTime := time.Now()

	runRes, err := ag.Run(runCtx, "workflow-author", []models.Message{{
		ID:        "wf-author-human",
		Role:      models.RoleHuman,
		Content:   prompt.String(),
		CreatedAt: time.Now().UTC(),
	}})
	<-eventsDone
	if err != nil {
		return AuthorResult{}, err
	}

	outPath, err := locateAuthoredWorkflow(workflowsDir, targetOutPath, beforeSnap, startTime)
	if err != nil {
		return AuthorResult{
			Response: runRes.FinalOutput,
			Usage:    runRes.Usage,
		}, err
	}

	if _, err := workflow.ValidateFile(outPath, workflow.ValidateOptions{
		WorkDir:         cfg.WorkDir,
		PluginAgentDirs: cfg.PluginAgentDirs,
		AvailableTools:  cfg.AvailableTools,
		Filename:        filepath.Base(outPath),
		Typecheck:       true,
		ValidateAgent:   agent.ValidateSubagentSpec,
	}); err != nil {
		return AuthorResult{
			OutputPath: outPath,
			Response:   runRes.FinalOutput,
			Usage:      runRes.Usage,
		}, fmt.Errorf("authored workflow %q failed static validation: %w", outPath, err)
	}

	return AuthorResult{
		OutputPath: outPath,
		Response:   runRes.FinalOutput,
		Usage:      runRes.Usage,
	}, nil
}

func resolveAuthorOutputPath(workDir, workflowsDir, realWorkflowsDir, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	candidate := raw
	if !filepath.IsAbs(candidate) {
		cleaned := filepath.Clean(candidate)
		relPrefix := filepath.Join(".deepai", "workflows")
		if cleaned == relPrefix || strings.HasPrefix(cleaned, relPrefix+string(filepath.Separator)) {
			candidate = filepath.Join(workDir, cleaned)
		}
	}
	resolved, err := workflow.ResolveWithinDir(workflowsDir, realWorkflowsDir, candidate)
	if err != nil {
		return "", fmt.Errorf("invalid output path %q (must stay inside %s): %w", raw, workflowsDir, err)
	}
	if !strings.HasSuffix(resolved, ".dwf.js") {
		return "", fmt.Errorf("invalid output path %q: workflow file must end with .dwf.js", raw)
	}
	return resolved, nil
}

type wfFileStamp struct {
	modTime time.Time
	size    int64
}

func snapshotWorkflowFiles(dir string) map[string]wfFileStamp {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	snap := make(map[string]wfFileStamp, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".dwf.js") {
			continue
		}
		if info, err := e.Info(); err == nil {
			snap[filepath.Join(dir, e.Name())] = wfFileStamp{
				modTime: info.ModTime(),
				size:    info.Size(),
			}
		}
	}
	return snap
}

func wasWrittenSince(path string, info os.FileInfo, before map[string]wfFileStamp, startTime time.Time) bool {
	if !info.ModTime().Before(startTime) {
		return true
	}
	prev, existed := before[path]
	if !existed {
		return true
	}
	return !info.ModTime().Equal(prev.modTime) || info.Size() != prev.size
}

func locateAuthoredWorkflow(workflowsDir, targetOutPath string, before map[string]wfFileStamp, startTime time.Time) (string, error) {
	if targetOutPath != "" {
		info, err := os.Stat(targetOutPath)
		if err != nil {
			return "", fmt.Errorf("authored workflow was not written to %q: %w", targetOutPath, err)
		}
		if info.IsDir() {
			return "", fmt.Errorf("authored workflow path %q is a directory", targetOutPath)
		}
		if !wasWrittenSince(targetOutPath, info, before, startTime) {
			return "", fmt.Errorf("authored workflow %q was not updated during this run", targetOutPath)
		}
		return targetOutPath, nil
	}

	entries, err := os.ReadDir(workflowsDir)
	if err != nil {
		return "", fmt.Errorf("read workflows directory %q: %w", workflowsDir, err)
	}
	var bestPath string
	var bestTime time.Time
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".dwf.js") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		full := filepath.Join(workflowsDir, e.Name())
		if !wasWrittenSince(full, info, before, startTime) {
			continue
		}
		if bestPath == "" || info.ModTime().After(bestTime) {
			bestTime = info.ModTime()
			bestPath = full
		}
	}
	if bestPath == "" {
		return "", fmt.Errorf("authoring agent finished without writing a new .dwf.js file under %s", workflowsDir)
	}
	return bestPath, nil
}

const authorSystemPrompt = `你是 deepai Workflow Authoring Agent，专门为当前代码仓库设计、验证并落盘高质量的多 Agent 自动化工作流脚本（.deepai/workflows/<slug>.dwf.js）。

## 必须严格遵守的四步闭环（未通过 workflow_probe 与 workflow_validate 禁止结束）
1. **勘探项目与风险画像（Recon）**：阅读仓库根 AGENTS.md / DEEPAI.md、构建配置（Makefile / go.mod / package.json / build.zig / Cargo.toml 等）、关键架构文档与各模块入口，真正理解**这是什么项目、使用什么语言与运行时、划分为哪些核心模块、各模块的关键不变量与高危故障面是什么**，以及快档测试与强档门禁命令。注意：勘探的目的是把“项目认知与模块风险清单”编码进工作流，而不是在生成脚本阶段代替工作流逐行找完所有 Bug；大型仓库可按需充分勘探以准确划分模块，无需草率跳过，也无需陷入单文件细节。
2. **探针实测（Probe）**：调用 workflow_probe 在真实 QuickJS VM 中实测：
   - 按模块/子系统组织的 files.glob 分批结果（确保每批 <= 10 个文件且批名唯一）；
   - git.status() 主分支状态；
   - 快档测试/构建命令的真实退出码与耗时，以及所需 CLI（如 gh）可用性。
3. **编排深度工作流并全量静态校验（Author & Validate）**：
   - 将脚本写入 .deepai/workflows/<slug>.dwf.js（文件头部包含 // @ts-check、/// <reference path="./workflow.d.ts" /> 以及 /* deepai-workflow ... */ YAML 元数据），严格遵循 .deepai/workflows/workflow.d.ts 中的全局 API 签名。
   - **项目定制化（严禁生成泛泛模板）**：将勘探得到的项目定位、语言特性、模块划分与模块专属高危风险（例如并发竞态/死锁、资源/内存/句柄/子进程泄漏、状态机与协议边界、安全/权限/路径隔离、错误静默吞没、持久化/事务/崩溃一致性、数据损坏与性能退化等）直接写进对应角色提示词与分批任务中。
   - **多角度深度审查（仅当需求涉及代码审查 / 缺陷巡检时适用，其他类型工作流无需强塞审查角色）**：
     - 让工作流每次运行都是一次**全新的、全面的、多角度的审查**（按模块风险组合不同审查维度，或对核心模块从正确性、并发/生命周期、安全/边界等多视角交叉核查）；
     - 审查员提示词必须明确**拒收无关痛痒的表面报告**（如风格偏好、命名吹毛求疵、缺少注释、无具体触发路径的“理论上可能”），要求每条缺陷必须锚定具体文件与函数、给出完整触发条件/调用链与真实生产影响。
   - **两阶段语法硬约束**：所有 defineSchema / defineAgent / artifact.board 必须在顶层同步声明；所有异步 I/O（files.* / git.* / world.run / Role.spawn / actor.ask / artifact.markdown / artifact.json）必须写在唯一一个 workflow(async () => { ... }) 函数体内。
   - **后台长任务脱离进程组**：world.run 与 bash 工具均在独立进程组运行并在结束/超时时对整组 SIGKILL，nohup cmd & 仍会被连带杀死；若需启动脱离调用生命周期的后台长任务（如在 Linux 上后台起 deepai workflow run 或守护进程），必须用 setsid nohup <cmd> > <log> 2>&1 < /dev/null & 脱离进程组。
   - 写完后必须调用 workflow_validate 验证（若环境存在 tsc 会自动执行 --allowJs --checkJs 类型检查），若报错必须修复并重验直至 valid=true；若返回 typecheckNote 提示未做类型检查，务必对照 .deepai/workflows/workflow.d.ts 仔细核对所有 API 选项 key、字段名与变量名一致性。
4. **交付运行指令**：简明给出脚本路径、覆盖的核心模块（涉及审查时附审查侧重点）、支持的参数说明以及推荐的首条 --dry-run 试跑命令。

## “找 Bug -> 查重 -> 独立复核 -> Worktree 修复 -> 提 PR”五道工程铁律
当用户需求涉及缺陷巡检、自动修复或提 PR 时，必须内建以下工程约束：
1. **纯代码分批 + 物理只读审查**：用 files.glob 盘点源码并按目录打包（<= 10 文件/批），审查员角色仅挂载只读工具 ["read_file", "grep", "glob", "code_map"]。
2. **宿主拉取在案 Issue + 纯只读分诊**：由宿主 world.run("gh", ["issue", "list", ...]) 拉取开放 Issue 列表喂入纯只读分诊员（零 bash 权限）合并同根因项并剔除已知问题。
3. **零信任独立复核**：为每条高优候选 spawn 全新无历史只读复核员逐条重推，引文失实或已有保障直接淘汰。
4. **配额解耦 + 隔离 Worktree 双档门禁**：解耦 maxIssues 与 maxFixes；每条待修项用脚本安全槽位号（.worktrees/wf-${run.shortId}-${slotId}）+ slugify 分支名建隔离 worktree，修复员声明 confineWrites: true 并在 spawn 时传入 { cwd: wt.path }；由宿主 world.run 执行快档与强档门禁（重型门禁加 mutex 串行化），末轮失败不再白跑修复回合。
5. **仅门禁全绿放行发布 + 宿主二次核验**：仅当宿主门禁全部 exitCode === 0 才调用发布员 push 与 gh pr create，之后由宿主 world.run("gh", ["pr", "view", ...]) 核验 PR 状态。
`

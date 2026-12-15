# Workflow：脚本化多 Agent 自治工作流与自生成设计（供评审）

> 状态：**草案 v3（定稿：响应 PR #97 首轮与复审全部意见，见 §10「评审修订记录」）**。日期 2026-12-15。
> 目标：在 `deepai` 单二进制内实现 `deepai workflow` CLI 子命令与 `/workflow` REPL 命令，不仅能以纯 Go `go-quickjs` 确定性编排多阶段、多角色、带独立 worktree 与双重门禁的自治工作流，还能通过 **探针驱动的生成闭环（`workflow new`）** 针对任意代码仓自动生成生产级 `.dwf.js` 工作流脚本（核心标杆场景：**多视角找 Bug → 在案查重 → 零信任独立复核 → 隔离 Worktree 修复与回归测试 → 宿主门禁验收 → 自动提 PR**）。
> 前置与参照：`pkg/runcode` 纯 Go `go-quickjs` 引擎（[RUN_CODE_DESIGN.md](RUN_CODE_DESIGN.md)，PR #46/#93）；子代理与 `Strict` `OutputSchema` 校验重试（`pkg/agent/subagent.go`、`pkg/agent/output.go`）；旧确定性编排层移除教训（`87772b6` 删除 `pkg/orchestrator`，见 [AUTONOMOUS_MULTI_AGENT.md](AUTONOMOUS_MULTI_AGENT.md) 与 [LONG_TASK_LOOP_DESIGN.md](LONG_TASK_LOOP_DESIGN.md) §1.2）；外部对照样本 `zi-ui-bug-hunt.dwf.ts` 及其运行期编译/探针产物（`dwfrun-*.mjs` / `dwfeval-*.mjs`）。
> 不在本文范围：分布式跨机 Worker 调度、AST 降级确定性字节码重放 VM、引入外部 Node.js / TypeScript 编译工具链。

---

## 0. 结论（一句话）

新增独立的 `pkg/workflow` 包与 `workflow` 命令：采用 **顶层同步声明（`defineSchema` / `defineAgent`）+ `workflow(async () => { ... })` 执行体** 的 ES2023 脚本（`.dwf.js`，运行于 `github.com/go-quickjs/go-quickjs`）承载确定性控制流、分批扇出、worktree 生命周期与宿主门禁裁决（`world.run`），以 **物理隔离工作目录与工具白名单的 `role.spawn(label, runtimeOpts).ask(prompt, { schema })`** 承载代码理解与局部修复；同时为 **Workflow Authoring Agent（`workflow new`）** 配备 `workflow_probe`（沙箱实测 glob 分批与基线构建命令）和 `workflow_validate`（零 I/O 执行顶层声明阶段，100% 静态校验全流程所有 Schema 与角色/工具选择器）两道硬工具门，使其能针对具体仓库自己探索并写出一次跑通的高质量工作流脚本。

四条核心不变量：

1. **控制流与裁判权归脚本，推理与局部修改归子 Agent**：分批大小、并发上限、重试轮数、测试门禁是否通过（`exitCode === 0`）、开放 Issue 列表拉取、PR 是否真实创建，一律由脚本调宿主确定性原语执行与裁决，**绝不采信子 Agent 自由文本的自评**。
2. **零外部运行时依赖 + 全流程静态可检**：纯 Go 单二进制（`CGO_ENABLED=0`），不引入 Node.js、`tsc` 或 JS AST 解析库；通过“顶层同步注册 `defineSchema` / `defineAgent` + `workflow(fn)` 延迟执行体”两阶段契约，配合自动生成的 `workflow.d.ts` + `// @ts-check`，兼具编辑器类型补全与运行前 100% 静态契约校验。
3. **物理级权限与目录隔离**：只读审查/分诊/复核角色在宿主层物理剥离 `bash` / `edit_file` / `write_file`；修复角色通过 `ctx` 级 `WorkDir` + `WriteRoot` 物理锁进独立 `.worktrees/<dir>`，消除并发子 Agent（含嵌套 `run_code`）误改主工作区 `main` 的隐患。
4. **先探针实测，后落盘脚本**：`workflow new` 生成脚本不是一次性模板填空，必须先经 `workflow_probe` 在真实仓库上验证文件匹配规模、分批唯一性与基线测试命令退出码/耗时，再经 `workflow_validate` 校验全阶段契约后落盘。

---

## 1. 背景与问题

### 1.1 为什么现有三种方式都撑不住“全仓找 Bug → 确认 → 修复 → 提 PR”

以审查 60~200 个源文件、筛选真 Bug、每个 Bug 独立建分支修复过门禁并提 PR 为例：

| 方案 | 失败根因 |
|---|---|
| **纯主 Agent 提示词驱动** | 20 批审查 + 分诊 + 12 条独立复核 + 3 条多轮修复会让主会话上下文迅速膨胀失忆；模型在后半程极易跳过独立复核或放宽门禁直接结束（[AUTONOMOUS_MULTI_AGENT.md](AUTONOMOUS_MULTI_AGENT.md) §4 #2/#4） |
| **Go 硬编码状态机（已删除的 `pkg/orchestrator`，`87772b6`）** | 把阶段写死在 Go 代码里（如固定 `design → implement → review`），无法表达仓库特有的流水线拓扑（按目录贪心打包 `<=10` 文件、先快档 `make test-tsx` 再强档 `scripts/verify.sh`、对接 `gh issue list` 查重等） |
| **现有回合内 `run_code`（`pkg/runcode`）** | 设计定位是**单回合工具批处理**：硬上限 600 秒 / 200 次调用（`pkg/runcode/tool.go:14-18`），`ExcludedTools` 显式禁止调用 `task`（`pkg/runcode/convert.go:18-30`），无多轮有状态子 Agent 句柄，且批调度为波次栅栏（见 §2 F3） |

### 1.2 外部样本（`zi-ui-bug-hunt.dwf.ts`）做对了什么

拆解样本脚本及其在 `.zcode/workflow-runs/` 下留下的两类产物（`dwfeval-*.mjs` 与 `dwfrun-*.mjs`），真正起决定性作用的不是 TypeScript 语法本身，而是以下四项工程机制：

1. **JS 承载任意拓扑，子 Agent 按职责最小化**：盘点分批 → `Promise.all` 只读扇出审查 → 跨批汇总查重分诊 → **零信任独立复核**（全新无上下文只读 Agent 重推证据，砍掉幻觉误报）→ 先按 `maxIssues` 配额入案开单，再取前 `maxFixes` 条在独立 worktree 中走 `修复 → 快门禁 → 强门禁 → 提 PR → 核实 PR`。
2. **契约化 JSON 通信**：每次 `.ask()` 都有严格的 JSON Schema 约束与字段说明，脚本直接消费结构化字段（`item.c.confirmed`、`issue.duplicateOf`、`fix.fixed`），不做脆弱的正则抠文本。
3. **无状态一次性 Actor 与有状态多轮 Actor 并存**：审查员、分诊员、复核员是“即用即弃”的无状态调用（防止跨条串味和确认偏误）；而 `fixer` 是**有状态句柄**，门禁失败退回时携带前序修改记忆与读文件印记继续修，无需重新摸索整个 worktree。
4. **生成期探针（`dwfeval`）**：生成该脚本的 Agent 在落盘前，先在沙箱里试跑了一段只读探针（实测 `src/ui` 与 `src/headless` 文件数、批名唯一性、以及 `make test-tsx` 基线退出码与耗时），确保写进脚本的 glob 与验证命令不是凭空猜测。

---

## 2. 现状约束（已对码核实）

本设计严格建立在 `deepai` 当前 `HEAD`（`673ee64`，Go `1.26.1`）的真实代码行为之上。对码核实明晰了以下 **12 条底层事实与必须补齐的缺口**：

| # | 代码事实 | 位置 | 对 Workflow 设计的影响 |
|---|---|---|---|
| **F1** | **`AgentConfig.WorkDir` 目前不改变工具的实际工作目录，且 `GlobHandler` 有拼接顺序陷阱**：`a.workDir` 仅注入系统提示词（`"Working directory: ..."`）并用于 `initPlanFile`；`FileTools` 相对路径与 `ReadTracker.absKey` 全部落到进程全局 `os.Getwd()`；`BashHandler` 调 `sandbox.ExecDirect`（`execCmd.Dir` 为空）同样继承 `os.Getwd()`。此外 `GlobHandler` 当前先对 `pattern` 调 `resolveReadablePath`，再判断 `!filepath.IsAbs(pattern)` 拼接 `root`——若直接在 `resolveReadablePath` 拼上绝对 `WorkDir`，会导致 `glob(pattern: "**/*.go", root: "pkg")` 中的 `root` 被静默忽略 | `pkg/agent/promptbuild.go:56,164`、`pkg/tools/builtin/file.go:34,281-287,515-521`、`pkg/tools/builtin/edit.go:32`、`pkg/tools/readtracker.go:94`、`pkg/tools/builtin/bash.go:33`、`pkg/sandbox/sandbox.go:479-490` | **P0 前置项（Phase 0）**：同进程并发跑多个 worktree 修复员绝不能调 `os.Chdir`。必须在 `ctx` 引入 `WorkDir` 与 `WriteRoot`；`GlobHandler` 必须**先拼接相对 `root` 与 `pattern`，最后再锚定 `WorkDir`**，并在输入为相对路径时还原相对路径输出 |
| **F1b** | **子代理每次 `runOnce` 重建 `ReadTracker`，`toolexec.go` 无条件覆盖 `ctx` 中的 `ReadTracker`，且 `pkg/tools` 已导入 `pkg/subagent`**：`subagent.go:458` 每次 `runOnce` 均 `New(buildAgentConfig(...))`；`react.go:340-347` 仅在 `cfg.Session != nil` 时复用 `ReadTracker`（而 `session_carry.go:29-31` 严禁将 `SessionCarry` 传给 subagent）；`toolexec.go:303` 无条件执行 `WithReadTracker(toolCtx, a.readTracker)` 覆盖外部注入；且 `pkg/tools/subagent.go:10` 已导入 `pkg/subagent`（`pkg/subagent` 仅依赖 `pkg/models`，不可反向导入 `pkg/tools`）。同时 `subagent.go:169,377-379` 与 `subagent_context.go:59` 全部硬编码读 `e.workDir` | `pkg/tools/subagent.go:10`、`pkg/agent/react.go:340-347`、`pkg/agent/session_carry.go:29-31`、`pkg/agent/toolexec.go:301-304`、`pkg/agent/subagent.go:169,377-379,458`、`pkg/agent/subagent_context.go:59` | 采用**零循环依赖、零改 `react.go` 方案**：`pkg/subagent` 不引入 `pkg/tools`；由 `pkg/workflow/host.go` 在直调 `SubagentExecutor.Execute` 前执行 `ctx = tools.WithReadTracker(ctx, actor.readTracker)`，`Execute` 内部按 `ConfineWrites` 注入 `WithWriteRoot`，`toolexec.go:303` 改为**仅当 `ReadTrackerFromContext(toolCtx) == nil` 时才回落 `a.readTracker`**。同时明确双锚点：角色配置（`.deepai/agents/`）与项目记忆（`.deepai/MEMORY.md`）锚定主仓 `e.workDir`；工具执行目录与 `context_files` 相对路径锚定 `effectiveWorkDir`（优先 `task.Config.WorkDir`） |
| **F2** | `go-quickjs` 已完成纯 Go 接入：无 CGO、无 WASM，冷启动 `p50=335µs`，`WithMemoryLimit(256 MiB)`，`EvalFileContext` / `RunJobsContext` 原生支持 `ctx` 抢占退出；但单个 `*quickjs.Runtime` 非并发安全，只能在单一驱动 goroutine 内访问 | `go.mod:13`、`pkg/runcode/qjs.go:20-21,295-387` | Workflow 引擎保持“单 VM 驱动 goroutine + 受 `vmCtx` 与 `sync.WaitGroup` 管控的 worker 池通过 channel 回传结算”模型（§5） |
| **F3** | `pkg/runcode/qjs.go` 当前采用**波次栅栏（wave-barrier）**且无停滞检测：① `executeBatch` 等同批 `reqs` 全部完成后才统一结算；② `len(reqs) == 0 && !rt.HasPendingJobs()` 时直接阻塞等待 `<-callCtx.Done()` | `pkg/runcode/qjs.go:363-385`、`pkg/runcode/schedule.go:65-128` | `pkg/workflow/vm.go` 改用流式完成通道 `settledCh`（消除多分支流水线队头阻塞）+ `inFlight == 0` 停滞立判 `OutcomeStalled`（拒绝无全局短超时下永久挂死） |
| **F4** | `subagent.Pool` 无本地并发上限，且 `Pool.finishTask` / `Task.snapshot()` 仅拷贝 `Result/Messages/Usage/Stats`；此外 `tools.RemainingTokenBudgetFromContext` 全仓仅被 `pkg/tools/subagent.go:121`（`task` 工具 handler）消费，`SubagentExecutor.Execute` 实际只读 `task.Config.TokenBudget` | `pkg/subagent/pool.go:24-33,281-291`、`pkg/subagent/types.go:187-205`、`pkg/tools/subagent.go:121`、`pkg/agent/subagent.go:386` | `pkg/workflow/host.go` **绕过 `subagent.Pool` 与 `task` 工具，直调 `SubagentExecutor.Execute`**（同时经 `emit` 回调桥接 `subagent.EmitEvent` 保住 TUI 进度条）：直接拿到完整的 `ExecutionResult`（含 `SchemaErr`/`RawOutput`），由宿主自有 `agentSem`（默认 4）节流，并在调用前显式计算 `SubagentConfig.TokenBudget = minPositive(actorTokenBudget, remainingWorkflowBudget)` |
| **F5** | `extractJSON` 仅扫描顶层 `{...}` JSON Object 且未导出；`outputSchemaWarningPrefix` 未导出；`SubagentExecutor.Execute` 在 `Strict` `OutputSchema` 重试耗尽后走 fail-soft（返回 `err == nil` 与 `WARNING:` 前缀文本）；部分内置角色（如 `correctness-reviewer`）自带 `profileCfg.OutputSchema` | `pkg/agent/output.go:111-165`、`pkg/agent/subagent.go:303,534-669,730` | ① `pkg/agent` 导出 `ExtractJSON` 与 `SchemaFromJSON`，并在 `subagent.ExecutionResult` 增加结构化字段 `SchemaErr` 与 `RawOutput`（保留 `Result` 原有文本以兼容 `task` 工具，杜绝脆弱的前缀字符串匹配）；② `SubagentConfig` 增加 `IgnoreProfileSchema bool`：Workflow 中传 `schema` 则覆盖 profile 并强校验（耗尽重试直接 reject `SchemaValidationError`），未传 `schema` 则忽略 profile 自带 Schema 统一返回 `string` |
| **F6** | `SubagentExecutor.Execute` 当前从单条 `RoleHuman` 起跑；Schema 重试工具预算写成 `maxToolCalls - countToolResultMessages(result.Messages)`，而 `stats.ToolCalls` 实际上已精确累加本次 `Execute` 执行的工具调用总数 | `pkg/agent/subagent.go:415,493-501,568` | 支持多轮 `PriorMessages` 时，直接将第 568 行改为 `maxToolCalls - stats.ToolCalls`——既不受前序轮次 `PriorMessages` 干扰，又对单轮内的上下文压缩（裁剪旧 `RoleTool` 消息）完全免疫 |
| **F7** | `google/jsonschema-go v0.4.3` 已是直接依赖，`jsonschema.Schema` 支持从任意 JSON Schema 反序列化并 `Resolve(nil)`；未显式写 `additionalProperties: false` 时默认容忍模型附带额外说明字段 | `go.mod:100`、`pkg/agent/output.go:8,65-73,189` | `defineSchema` 直接用 `jsonschema.Schema` 编译并复用 `OutputSchema` 注入与校验链路，零新依赖 |
| **F8** | `SelectSubagentTools` 已导出：支持按工具名或组名过滤、恒剔除 `"task"`，且选择器零命中时硬报错而非静默放权 | `pkg/agent/subagent.go:752-754,798-820` | `defineAgent` 与 `workflow_validate` 直接复用 `SelectSubagentTools` |
| **F9** | `GlobHandler` 在命中数超过 `maxResults`（默认 `1000`）时，`Content` 返回 JSON 对象 `{matches, total, truncated, note}` 而非纯 `[]string` | `pkg/tools/builtin/file.go:240,359-374` | Workflow 的 `files.glob` **不走字符串反序列化多态**：直接在 Go 层收集相对仓库根的 POSIX 路径切片，默认上限提至 `10,000`；一旦超限直接 **reject `GlobTruncatedError`**，严禁静默丢弃尾部文件导致漏审 |
| **F10** | `AgentTypeCoder` 默认包含 `run_code`，且 `pkg/runcode/convert.go:80` 调用 `h.dispatch.Registry.Execute(ctx, call)` 原样透传 `ctx` | `pkg/agent/types_config.go:135`、`pkg/runcode/convert.go:80` | `ctx` 上的 `WorkDir`、`WriteRoot` 与 `ReadTracker` 天然穿透子 Agent 内部的嵌套 `run_code` 调用；Phase 0 专项并发隔离测试必须显式覆盖此嵌套路径 |
| **F11** | CLI 顶层命令注册于 `pkg/commands/commands.go`；REPL 内置斜杠命令表在 `pkg/chat/slashcommands.go`；子代理默认剥离 `UserInteraction` 永不阻塞等人工输入 | `pkg/commands/commands.go:5-13`、`pkg/chat/slashcommands.go:10-33`、`pkg/agent/subagent.go:390-393` | `deepai workflow` 与 `/workflow` 接入边界清晰，全链路天然非阻塞自治 |

---

## 3. 核心架构取舍

### 3.1 `.dwf.js`（顶层同步声明 + `workflow(fn)` + `workflow.d.ts`）vs `.dwf.ts`（TS 编译降级）

| 维度 | `.dwf.ts` + `ask<ReviewResult>()` | **`.dwf.js` + `defineSchema`/`defineAgent` + `workflow(fn)`（采用）** |
|---|---|---|
| 运行时依赖 | 需内置 TS 编译器或宿主装 Node.js 做类型擦除 + interface→JSON Schema 降级 | **零外部依赖**，直接进进程内 `go-quickjs` 执行 |
| 全流程静态校验 | 编译期靠 `ts.TypeChecker` 遍历 AST | **零 AST 解析器实现 100% 静态触达**：`workflow_validate` 在禁用异步 I/O 的校验态 VM 中跑完整个顶层模块，所有 `defineSchema` 与 `defineAgent` 同步触发 Go 校验器，`workflow(fn)` 仅登记 `fn` 不执行——第 4 阶段的坏 Schema 或拼错的工具名在 1 毫秒内立判（§4.1、§6.2） |
| 编辑器体验 | 原生 TS 类型推导 | 自动写出 `.deepai/workflows/workflow.d.ts`，脚本顶部配 `// @ts-check` 与 JSDoc 即可在 VS Code / Cursor / Zed 获得完整参数与原语类型检查 |

### 3.2 事件日志 + 外部世界幂等 vs AST 站点确定性重放 VM

外部 `.zcode` 运行时把每次调用改写为 `__host.ask("ask#3", ...)` 并禁用 `Date.now()` / `Math.random()` 以支持崩溃后按站点序号重放。**本设计明确不采纳 AST 站点重放 VM**：

1. 一旦脚本在排障后微调一行分批或分支条件，基于 AST 站点序号的 journal 立即整体作废。
2. 工程长任务的可靠恢复靠**外部幂等**与**可观测产物**：开单前拉取开放 Issue 查重、`git.worktreeAdd` 支持 `reuse` 策略、宿主实时刷盘 `.deepai/workflows/runs/<run-id>/events.jsonl` 并在退出时汇总 `summary.json`。

### 3.3 独立顶层执行器 vs 侵入 `react.go`

遵循 [LONG_TASK_LOOP_DESIGN.md](LONG_TASK_LOOP_DESIGN.md) 与极简原则：**对 `pkg/agent/react.go` 零行改动**。
- CLI `deepai workflow run` 直接驱动 `workflow.Runner`；
- REPL `/workflow run` 在主聊天回合外执行 `workflow.Runner`，流式向 TUI 输出阶段、看板与子代理状态，结束后仅向会话追加一条精简总结消息（主结论 + 报告路径），主对话上下文零膨胀。

---

## 4. 脚本结构与宿主原语契约

### 4.1 两阶段模块结构与头部元数据

查找优先级（同名时项目级覆盖全局）：
1. 显式文件路径（如 `./my-flow.dwf.js`）
2. 项目级：`<workDir>/.deepai/workflows/<name>.dwf.js`
3. 用户全局：`~/.deepai/workflows/<name>.dwf.js`

每个 `.dwf.js` 由 **头部元数据注释 + 顶层同步声明区 + `workflow(async () => { ... })` 执行体** 组成：

```javascript
// @ts-check
/// <reference path="./workflow.d.ts" />
/* deepai-workflow
description: 四视角审查组件源码，独立复核确认后开 Issue、独立 worktree 修复过门禁并提 PR
args:
  area:
    type: string
    default: all
    enum: [ui, headless, all]
    description: 审查范围
  maxIssues:
    type: number
    default: 8
    description: 本次运行最多开几个 Issue
  maxFixes:
    type: number
    default: 3
    description: 本次运行最多走完几条修复+PR
  dryRun:
    type: boolean
    default: false
    description: 只审查复核出报告，不开 Issue、不建 worktree、不提 PR
*/

// 1. 顶层同步声明区：workflow_validate 在此阶段 100% 校验全部 Schema、角色、工具白名单与看板结构
const ConfirmationSchema = defineSchema("Confirmation", {
  type: "object",
  required: ["confirmed", "severity", "evidence", "verdict"],
  properties: {
    confirmed: { type: "boolean" },
    severity:  { type: "string", enum: ["low", "medium", "high"] },
    evidence:  { type: "string" },
    verdict:   { type: "string" },
  },
});

const VerifierRole = defineAgent("verifier", {
  tools: ["read_file", "grep", "glob", "code_map"],
  system: "你是独立复核员：只信源码，不信原报告推理...",
});

artifact.board("findings", {
  title: "发现与修复看板",
  key: "id",
  status: "status",
  columns: ["已确认", "仅开Issue", "已提PR", "修复未过验证", "查重跳过", "未确认", "仅记录"],
  cardTitle: "title",
});

// 2. 异步工作流执行体：所有副作用与异步原语只能在 workflow(fn) 内部调用
workflow(async () => {
  // ...
});
```

启动与校验规则：
- **参数预检**：解析 `/* deepai-workflow */` YAML，校验 `--arg k=v`（及 `--dry-run` 映射 `dryRun=true`）；未知参数名、类型不符、`enum` 越界直接报错退出。`globalThis.args` 与 `globalThis.run`（`{ id, shortId, name, workDir, outDir, startedAt }`）均经 `Object.freeze` 冻结。
- **两阶段栅栏**：在 `workflow(fn)` 的 `fn` 开始执行之前，调用任何异步 I/O 原语（`files.*`、`git.*`、`world.run`、`actor.ask`、`artifact.markdown/json`）一律同步抛错拒绝；`workflow(fn)` 必须且只能注册一次。而在 `fn` 开始执行之后，禁止再调用 `defineSchema` / `defineAgent` / `artifact.board`——从机制上保证**静态声明与动态执行彻底分离，`workflow_validate` 对所有阶段的 Schema 和角色配置具备 100% 静态可见性**。

### 4.2 宿主原语全集（6 组绑定）

VM 内无原生 `fs` / `net` / `process` / `require`，所有外部能力严格经以下 6 组宿主原语进出：

#### (1) 进度与日志：`phase(name)` / `log(message)`
- 同步调用。`phase(name)` 切换阶段标题并计量阶段耗时；`log(message)`（及 `console.log`）输出带时间戳日志并写入 `events.jsonl`。

#### (2) 只读仓库文件：`files`
- `await files.glob(pattern, { root?, includeHidden = false, maxResults = 10_000 }) -> string[]`
  - **路径基准**：始终在主仓 `<workDir>` 内检索（拒绝逃逸 `<workDir>` 的 `root`/`pattern`），统一返回字典序排序的 **相对 `<workDir>` 的 POSIX 路径**（如 `"src/ui/dialog.tsx"`，无 `./` 前缀）。该相对路径可直接传给主仓只读审查员或任意 worktree 内的修复员，绝不泄漏主仓绝对路径。
  - **截断硬失败**：沿用 `globSkipDir` 忽略目录清单；零命中返回 `[]`。若匹配总数超过 `maxResults`（默认 `10,000`）或触及遍历安全上限，**直接 reject `GlobTruncatedError`**（提示收窄 `pattern`/`root` 或调大 `maxResults`），不做返回类型多态，更不静默截断漏审。
- `await files.read(path, { startLine?, endLine? }) -> string`
  读取 `<workDir>` 或 `<outDir>` 内的原始 UTF-8 文本（无行号前缀）。

#### (3) Git 与 Worktree 管理：`git`
- `await git.status({ cwd? }) -> { branch: string, head: string, clean: boolean, staged: string[], unstaged: string[], untracked: string[] }`
- `await git.worktreeAdd(relPath, { branch, base = "HEAD", reuse = false }) -> { path: string, relPath: string, branch: string }`
  - **严格参数校验**：
    - `relPath` 必须匹配 `^\.worktrees/[A-Za-z0-9._-]+$`（仅允许 `<workDir>/.worktrees/` 下的单层安全目录名，彻底杜绝 `..`、空格或嵌套斜杠路径穿越）；
    - `branch` 必须通过 `git check-ref-format --branch <branch>` 校验，非法分支名立即 reject。
  - **零污染忽略保护**：宿主创建 `.worktrees/` 前先执行 `git check-ignore -q .worktrees`；若目标仓库尚未忽略 `.worktrees`，则通过 `git rev-parse --git-path info/exclude` 定位本地私有排除文件并幂等追加 `/.worktrees/`——**绝不在工作区内新建未追踪的 `.worktrees/.gitignore`**，确保主仓 `git.status().clean` 不受任何污染。
  - **并发安全**：内部持 `Runner.gitMu` 互斥锁串行执行 `git worktree add -b <branch> <absPath> <base>`（当 `reuse: true` 且该目录已是检出同名分支的合法 worktree 时直接返回），消除多路并发建 worktree 时的 `.git/config.lock` 竞争。
- `await git.worktreeRemove(relPath, { force = false }) -> void`
  同样校验 `^\.worktrees/[A-Za-z0-9._-]+$` 并持 `Runner.gitMu` 移除 worktree。

#### (4) 确定性外部命令与门禁：`world.run`
- `await world.run(cmd, argv = [], { cwd?, env?, mutex?, timeoutMs = 300_000, tail = 16_384 }) -> { exitCode: number, stdout: string, stderr: string, timedOut: boolean, durationMs: number }`
  - **安全执行**：直调 `exec.CommandContext(vmCtx, cmd, argv...)`（**不经 `sh -c`**；跑脚本时显式写 `world.run("bash", ["scripts/verify.sh"], { cwd: wt.path })`），设置进程组并在超时或取消时强杀整组孙进程 + `WaitDelay` 防后台管道挂死。
  - **环境变量合并语义**：`opts.env`（`Record<string, string | null>`）在继承当前进程 `os.Environ()` 基础上做键值覆盖（值为 `null` 时剔除该键），自动更新 `PWD=<resolvedCwd>`，保留 `PATH`、`HOME`、凭据套接字与工具链环境。
  - **并发与命名互斥锁（`mutex`）**：所有调用受 `Runner.worldSem`（默认并发 8）节流；当传入非空 `mutex`（如 `mutex: "heavy-verify"`）时，同名 `mutex` 在宿主侧额外持命名互斥锁串行执行，避免多个 worktree 同时跑重型编译打爆内存或争抢构建缓存锁，而不同名/未设 `mutex` 的快档测试仍并行推进。
  - **错误契约**：进程成功拉起后的非 0 退出码与命令自身超时**均正常 resolve**（由脚本判 `exitCode === 0` / `timedOut`）；仅当可执行文件不存在、`cwd` 越界非法或整个工作流被取消时才 reject。`tail` 对 `stdout`/`stderr` 按 UTF-8 边界截取尾部（默认 16 KiB，上限 256 KiB）。

#### (5) 静态角色模板与隔离/有状态子 Agent：`defineSchema` + `defineAgent`
```javascript
const FixOutcomeSchema = defineSchema("FixOutcome", {
  type: "object", // 顶层必须为 "object"（对齐 ExtractJSON 契约）
  required: ["fixed", "summary", "regressionTest"],
  properties: {
    fixed:          { type: "boolean" },
    summary:        { type: "string" },
    regressionTest: { type: "string" },
  },
});

const FixerRole = defineAgent("fixer", {
  type: "coder",            // 可选，默认 general-purpose；经 resolveAgentTypeConfigResolved 校验
  system: "你是修复工程师...", // 可选，角色系统提示词
  tools: ["bash", "read_file", "write_file", "edit_file", "glob", "grep", "code_map", "run_code"],
  confineWrites: true,      // 设为 true 时，spawn 必须提供 cwd 且物理禁止写 cwd 之外或任何 .git 路径
  model: "smart",           // 可选，模型别名覆盖
  effort: "high",           // 可选，推理强度覆盖
  maxToolCalls: 50,         // 可选，默认单次 ask 工具调用上限
  tokenBudget: 250_000,     // 可选，默认单次 ask Token 预算上限
});

// 在 workflow(async () => { ... }) 内实例化调用：
const fixer = FixerRole.spawn(`修复员·${slotId}`, {
  cwd: wt.path,             // 运行期动态绑定的物理工作目录（相对主仓或绝对路径，须在主仓根下）
  maxToolCalls: 40,         // 可选，收紧或覆盖角色默认预算
  tokenBudget: 200_000,     // 可选
});

const fix = await fixer.ask("修复 issue #123 ...", {
  schema: FixOutcomeSchema, // 传入 defineSchema 返回的句柄 -> 返回解析后的对象；省略 -> 返回 string
  contextFiles: ["AGENTS.md"],
  timeoutMs: 600_000,
});
```

六条硬契约：
1. **权限静态封顶**：影响安全边界与静态可检性的字段（`type`、`tools`、`system`、`confineWrites`、`model`、`effort`）只能在顶层 `defineAgent` 中声明；运行期 `.spawn(label, runtimeOpts)` 仅接受实例标签、`cwd` 与数值预算覆盖（且 `confineWrites: true` 的角色在 `.spawn` 未传有效 `cwd` 时立即抛错）。不暴露绕过 `defineAgent` 的裸 `agent()` 函数。
2. **直调执行器、有状态多轮续接与原子提交**：宿主不经 `subagent.Pool`，直接调用 `SubagentExecutor.Execute`（经 `emit` 桥接 `subagent.EmitEvent`），以便直接消费 `ExecutionResult.{SchemaErr, RawOutput, Messages, Usage, Stats}`。同一 `actor` 实例在 Go 侧持有 `messages []models.Message` 与专属 `*tools.ReadTracker`（调用 `Execute` 前由宿主执行 `ctx = tools.WithReadTracker(ctx, actor.readTracker)` 注入，不污染 `pkg/subagent` 包依赖）。**仅当本次 `.ask()` 完全成功（`err == nil && SchemaErr == ""`）时，才将 `execRes.Messages` 原子提交回 `actor.messages`**；若发生超时、模型错误或 `SchemaValidationError` 被脚本 `catch`，`actor.messages` 保持在上一轮干净边界，绝不把半截工具调用或坏输出带入下一轮重试。
3. **同实例并发重入保护**：有状态 `actor` 内部持 `busy atomic.Bool`；若脚本误写 `Promise.all([fixer.ask(a), fixer.ask(b)])` 对**同一** `actor` 实例并发调用 `.ask()`，第 2 个调用立即 reject `ActorBusyError`（不同 `.spawn()` 实例之间完全无锁并发，统一受 `Runner.agentSem` 节流）。
4. **Profile Schema 隔离与硬校验失败**：Workflow 调用子代理一律置 `IgnoreProfileSchema: true`。传了 `schema`（必须是由 `defineSchema` 注册的对象 Schema）则挂载 `OutputSchema{ Strict: true, MaxRetries: 2 }`，通过后返回反序列化后的 JS 对象，重试耗尽仍失败则直接 **reject `SchemaValidationError`**（携带 `err.violations` 与 `err.finalText`）；未传 `schema` 则不挂载任何 `OutputSchema`，原样返回文本 `string`。
5. **总 Token 预算优雅熔断（`--max-tokens-budget`）**：配置了工作流级总预算（`> 0`）时，每次 `actor.ask` 启动前由宿主计算 `remaining = maxTokensBudget - totalTokensSpent.Load()`；若 `remaining <= 0`，宿主将该 `actor.ask()` **直接 reject `TokenBudgetExceededError`，但不强杀 JS VM**（脚本的 `try/catch` 可优雅收尾并继续执行 `artifact.markdown("report", ...)` 落盘已有成果）；若 `remaining > 0`，则显式将 `SubagentConfig.TokenBudget` 设为 `minPositive(actorTokenBudget, remaining)` 传入 `SubagentExecutor.Execute`（直通 `AgentConfig.MaxTokensBudget`）。
6. **无状态零串味**：链式调用 `VerifierRole.spawn(\`复核员·\${id}\`).ask(...)` 每次新建独立 `actor`，历史消息与 `ReadTracker` 彻底隔离。

#### (6) 看板与产物：`artifact` / `report`
- `artifact.board(id, { title, key, status, columns, cardTitle, detail })`：在顶层声明区注册状态看板。
- `report(item, boardId)`：在执行体内按主键 `item[key]` 幂等插入或更新卡片状态，TUI 实时刷新各列计数，CLI 打印状态流转行。
- `await artifact.markdown(id, content, { title?, description?, primary? }) -> string`：落盘 `<outDir>/<id>.md` 并返回绝对路径（`primary: true` 标记为主报告）。
- `await artifact.json(id, value) -> string`：落盘 `<outDir>/<id>.json` 并返回绝对路径。

---

## 5. VM 异步事件循环、Worker 回收与防死锁（解决 F2–F4）

`pkg/workflow/vm.go` 采用 **单协程 QuickJS 事件循环 + 流式完成通道 `settledCh` + 结构化生命周期回收**：

```mermaid
flowchart TD
    JS["QuickJS 单驱动协程 (vmCtx)\n1. 跑顶层声明注册 workflow(fn)\n2. 调用 fn() + RunJobsContext"] -->|"__wfHostAsync(op, payload)"| Q["登记 pending[id], inFlight++\nworkersWG.Go 启动 Worker"]
    Q --> W1["agent_ask Worker\n获取 agentSem (默认 4)"]
    Q --> W2["world_run Worker\n获取 worldSem (默认 8) + 可选 namedMu"]
    Q --> W3["git / files / artifact Worker\ngit 写操作持 gitMu"]
    W1 -->|"select 发送或 vmCtx.Done"| CH["settledCh (buffered)"]
    W2 -->|"select 发送或 vmCtx.Done"| CH
    W3 -->|"select 发送或 vmCtx.Done"| CH
    CH -->|"唤醒驱动协程"| SETTLE["settleOne(id, value/err)\ninFlight--\nrt.RunJobsContext(vmCtx)"]
    SETTLE -->|"产生新异步请求"| Q
    SETTLE -->|"!done && inFlight==0 && !HasPendingJobs"| STALL["判 OutcomeStalled"]
    STALL --> EXIT["严格收尾序:\n1. vmCancel()\n2. workersWG.Wait()\n3. 关 events.jsonl + 写 summary.json"]
```

四条并发与生命周期硬保证：
1. **无队头阻塞（No Head-of-Line Blocking）**：`Promise.all` 中多条修复流水线各自按完成事件流式推进，快分支绝不等慢分支的同波次请求。
2. **零 Goroutine 泄漏与零幽灵写入**：`Runner.Run(parentCtx)` 派生 `vmCtx, vmCancel := context.WithCancel(parentCtx)` 并维护 `var workersWG sync.WaitGroup`（使用 Go 1.25+ `workersWG.Go`）。所有 worker 回传结果时均走 `select { case settledCh <- item: case <-vmCtx.Done(): }`；无论脚本正常 `return`、抛未捕获异常、命中 `OutcomeStalled` 还是用户 `Ctrl+C`，驱动退出的 `defer` 严格按 **`vmCancel()` → `workersWG.Wait()` → 刷盘关闭 `events.jsonl` 与 `summary.json`** 顺序执行，杜绝后台残留 worker 在 `Run` 返回后继续写日志或改动 worktree。
3. **确定性停滞检测（Stall Detection）**：每轮 `RunJobsContext` 排空微任务并派发完新队列后，若脚本未完成且 `inFlight == 0`，立即在 `<1ms` 内判 `OutcomeStalled` 终止，永不死等。
4. **全量 Token 账单汇总**：包括失败重试、超时或中途取消的子 Agent 在内，每次 `Execute` 返回的 `Usage` 与 `Stats` 均原子累加进 `WorkflowRunSummary` 并上报遥测。

---

## 6. 核心能力：`deepai workflow new` 如何自己生成高质量脚本

### 6.1 探针驱动的四步生成闭环（`pkg/workflow/author.go`）

`deepai workflow new "<任务意图>"` 启动专用的 **Workflow Authoring Agent**，挂载常规只读检索工具（`read_file`、`glob`、`grep`、`code_map`）、通过 `WriteRoot` 限制在 `<workDir>/.deepai/workflows/` 下的文件写入工具，以及两个专用硬校验工具：

| 工具名 | 作用 | 硬约束与实现原理 |
|---|---|---|
| **`workflow_probe`** | 在真实 `pkg/workflow` QuickJS VM 中试跑一段**只读探针脚本**（无需 `workflow(fn)` 包装），返回 `logs` 与 `result` | 仅开放 `args`、`files.glob`、`files.read`、`git.status`、`world.run`；**物理禁用 `defineAgent`/`spawn`、`git.worktreeAdd/Remove`、写产物**；总超时 60s，`world.run` 次数上限 10 |
| **`workflow_validate`** | 对落盘的 `.dwf.js` 做 **100% 全阶段静态与契约校验** | ① 解析顶部 `/* deepai-workflow */` YAML 校验 `args` 类型/默认值/`enum`；② 在**校验态 QuickJS VM** 中同步求值顶层代码：所有 `defineSchema` 触发 `jsonschema.Schema.Resolve` 与顶层 `type == "object"` 校验，所有 `defineAgent` 触发 `resolveAgentTypeConfigResolved` 与 `SelectSubagentTools` 存在性校验，`artifact.board` 校验列定义，`workflow(fn)` 登记入口函数**但不调用 `fn`**；③ 断言 `workflow(fn)` 恰好注册 1 次且无顶层非法异步调用 |

Authoring Agent 必须走完以下 4 步（未过 `workflow_probe` 与 `workflow_validate` 禁止收尾）：

1. **勘探仓库契约（Recon）**：并行读取仓库根 `AGENTS.md` / `DEEPAI.md`、`.claude/skills/` 或 `.deepai/skills/` 领域规范、`Makefile` / `scripts/` / 构建配置，摸清源码目录、测试命名、快档测试与强档门禁命令。
2. **探针实测（Probe）**：调用 `workflow_probe` 实测 `files.glob` 分批结果（确保每批 `<= 10` 个文件且批名唯一）、`git.status()` 主分支状态、快档基线测试命令退出码与真实耗时、以及 `gh` CLI 可用性。
3. **编排落盘与全量静态校验（Author & Validate）**：自动生成/更新 `.deepai/workflows/workflow.d.ts`，写入 `.deepai/workflows/<slug>.dwf.js` 并调 `workflow_validate` 直至零错误。
4. **交付运行指令**：输出脚本路径、参数表与推荐的首条 `--dry-run` 试跑命令。

### 6.2 标杆场景固化：“找 Bug → 查重 → 独立复核 → Worktree 修复 → 提 PR”五道工程铁律

在 `author.go` 的系统提示词中固化以下五道工程铁律与标准 `.dwf.js` 骨架（所有跨阶段 Schema 与角色均在顶层同步声明）：

```javascript
// @ts-check
/// <reference path="./workflow.d.ts" />
/* deepai-workflow
description: 多视角审查源码找真 bug，独立复核与在案查重后开 Issue，在隔离 worktree 修复过双档门禁并提 PR
args:
  area:      { type: string,  default: all,   description: "审查子目录范围" }
  maxIssues: { type: number,  default: 8,     description: "最多开几个 GitHub Issue" }
  maxFixes:  { type: number,  default: 3,     description: "最多走完几条 Worktree 修复+PR" }
  dryRun:    { type: boolean, default: false, description: "只审查与独立复核出报告，不开单不改代码" }
*/

const READ_ONLY_TOOLS = ["read_file", "grep", "glob", "code_map"];

const Schemas = {
  ReviewResult: defineSchema("ReviewResult", { /* reviewedFiles, findings[] */ type: "object", required: ["reviewedFiles", "findings"], properties: { reviewedFiles: { type: "integer" }, findings: { type: "array" } } }),
  Triage:       defineSchema("Triage",       { /* ranked[], dropped[] */       type: "object", required: ["ranked", "dropped"],       properties: { ranked: { type: "array" }, dropped: { type: "array" } } }),
  Confirmation: defineSchema("Confirmation", { /* confirmed, severity, ... */  type: "object", required: ["confirmed", "severity", "evidence", "verdict"], properties: { confirmed: { type: "boolean" }, severity: { type: "string" }, evidence: { type: "string" }, verdict: { type: "string" } } }),
  IssueOutcome: defineSchema("IssueOutcome", { /* duplicateOf, issueNumber */  type: "object", required: ["duplicateOf", "issueNumber", "title"], properties: { duplicateOf: { type: "integer" }, issueNumber: { type: "integer" }, title: { type: "string" } } }),
  FixOutcome:   defineSchema("FixOutcome",   { /* fixed, summary, test */      type: "object", required: ["fixed", "summary", "regressionTest"], properties: { fixed: { type: "boolean" }, summary: { type: "string" }, regressionTest: { type: "string" } } }),
  Publish:      defineSchema("Publish",      { /* published, prNumber, url */  type: "object", required: ["published", "prNumber", "prUrl"], properties: { published: { type: "boolean" }, prNumber: { type: "integer" }, prUrl: { type: "string" } } }),
};

const Roles = {
  reviewer:  defineAgent("reviewer",  { tools: READ_ONLY_TOOLS, system: "只读源码评审员：先读 AGENTS.md 与领域规范，只报有明确代码引文与触发路径的真 bug。" }),
  // 铁律 2：开放 Issue 列表由宿主 world.run("gh", ...) 确定性拉取喂入，分诊员保持 100% 物理只读（零 bash 权限）
  triager:   defineAgent("triager",   { tools: READ_ONLY_TOOLS, system: "谨慎的分诊员：依据代码证据合并同根因项，对照传入的在案开放 Issue 列表淘汰已知问题。" }),
  verifier:  defineAgent("verifier",  { tools: READ_ONLY_TOOLS, system: "零信任独立复核员：怀疑原报告推理，自己读源码重推；引文失实或行为有其他代码/文档保证则判 confirmed=false。" }),
  issuer:    defineAgent("issuer",    { tools: ["bash"],        system: "只负责 gh issue list 二次核对与 gh issue create 开单，不碰任何文件或 git 分支。" }),
  fixer:     defineAgent("fixer",     { type: "coder", confineWrites: true, system: "在绑定的独立 git worktree 内做最小修复并补回归测试，完成后本地 git commit，严禁 git push。" }),
  publisher: defineAgent("publisher", { tools: ["bash", "read_file"], system: "在指定 worktree 内执行 git push 与 gh pr create（带 Fixes #N），不 merge、不动主分支。" }),
};

function slugify(s) {
  return String(s || "item").toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "").slice(0, 24) || "item";
}

workflow(async () => {
  const batches = await buildBatches(args.area); // files.glob 盘点非测试源码，按目录贪心打包 <= 10 文件/批

  // 铁律 1：纯代码分批 + 物理只读权限扇出审查
  phase("逐批只读审查");
  const reviews = await Promise.all(batches.map(async (b) => {
    try {
      return await Roles.reviewer.spawn(`审查员·${b.name}`)
        .ask(buildReviewPrompt(b.files), { schema: Schemas.ReviewResult });
    } catch (e) {
      log(`批次 ${b.name} 跳过: ${e.message}`);
      return { reviewedFiles: 0, findings: [] };
    }
  }));
  const rawFindings = reviews.flatMap((r) => r.findings);

  // 铁律 2：宿主确定性拉取开放 Issue + 纯只读分诊去重
  phase("汇总去重与在案查重");
  const openIssues = await world.run("gh", ["issue", "list", "--state", "open", "--limit", "200", "--json", "number,title"]);
  const triage = rawFindings.length > 0
    ? await Roles.triager.spawn("分诊员")
        .ask(buildTriagePrompt(rawFindings, openIssues.stdout), { schema: Schemas.Triage })
    : { ranked: [], dropped: [] };

  // 铁律 3：零信任独立复核（全新无历史只读实例，逐条独立重推）
  phase("零信任独立复核");
  const CONFIRM_CAP = 12;
  const checked = await Promise.all(triage.ranked.slice(0, CONFIRM_CAP).map(async (f, i) => {
    const slotId = `f${i + 1}`;
    const c = await Roles.verifier.spawn(`复核员·${slotId}`)
      .ask(JSON.stringify(f), { schema: Schemas.Confirmation });
    return { slotId, f, c };
  }));
  const kept = checked.filter((x) => x.c.confirmed);

  if (!args.dryRun && kept.length > 0) {
    // 铁律 4a：解耦 maxIssues 与 maxFixes 配额——先为前 maxIssues 条确认项查重开单（超出修复配额的确认 bug 也入案留存）
    phase("查重与创建 Issue");
    const toIssue = kept.slice(0, Math.max(0, Math.floor(args.maxIssues)));
    const issued = await Promise.all(toIssue.map(async (k) => {
      const issue = await Roles.issuer.spawn(`开单员·${k.slotId}`)
        .ask(buildIssuePrompt(k, run.id), { schema: Schemas.IssueOutcome });
      return { ...k, issue };
    }));
    const actionable = issued.filter((x) => x.issue.duplicateOf === 0 && x.issue.issueNumber > 0);
    const toFix = actionable.slice(0, Math.max(0, Math.floor(args.maxFixes)));
    // actionable.slice(maxFixes) 标记为 "仅开Issue"，留待后续认领

    // 铁律 4b：每条待修项用脚本安全序号 + slug 建独立 Worktree（物理锁死 cwd + confineWrites）+ 宿主双档门禁循环
    phase("隔离 Worktree 修复、门禁验收并提 PR");
    const MAX_ROUNDS = 3;
    await Promise.all(toFix.map(async (k) => {
      const slug = slugify(k.f.component);
      const wt = await git.worktreeAdd(`.worktrees/wf-${run.shortId}-${k.slotId}`, {
        branch: `fix/${slug}-issue-${k.issue.issueNumber}`,
        base: "main",
      });
      const fixer = Roles.fixer.spawn(`修复员·${k.slotId}`, { cwd: wt.path });

      let fix = await fixer.ask(buildFixPrompt(k, k.issue.issueNumber), { schema: Schemas.FixOutcome });
      if (!fix.fixed) return;

      let passed = false;
      for (let round = 1; round <= MAX_ROUNDS; round++) {
        const fast = await world.run("make", ["test-tsx"], { cwd: wt.path, timeoutMs: 600_000 });
        if (fast.exitCode !== 0) {
          // 末轮失败直接退出标记“修复未过验证”，绝不再白跑一次无验证的昂贵修复回合
          if (round < MAX_ROUNDS) {
            fix = await fixer.ask(`快档测试未过（第 ${round}/${MAX_ROUNDS} 轮）：\n${fast.stdout}\n${fast.stderr}`, { schema: Schemas.FixOutcome });
          }
          continue;
        }
        const strong = await world.run("bash", ["scripts/verify.sh"], { cwd: wt.path, mutex: "verify", timeoutMs: 1_800_000 });
        if (strong.exitCode === 0) { passed = true; break; }
        if (round < MAX_ROUNDS) {
          fix = await fixer.ask(`强档门禁未过（第 ${round}/${MAX_ROUNDS} 轮）：\n${strong.stdout}\n${strong.stderr}`, { schema: Schemas.FixOutcome });
        }
      }
      if (!passed) return;

      // 铁律 5：仅宿主门禁全绿才放行发布，且提 PR 后由宿主 gh pr view 二次核验
      const pub = await Roles.publisher.spawn(`提交员·${k.slotId}`, { cwd: wt.path })
        .ask(buildPublishPrompt(wt, k, fix), { schema: Schemas.Publish });
      if (pub.published && pub.prNumber > 0) {
        await world.run("gh", ["pr", "view", String(pub.prNumber), "--json", "url,state"], { cwd: wt.path });
      }
    }));
  }

  await artifact.markdown("report", renderReportMarkdown(checked, triage), { primary: true });
});
```

---

## 7. CLI 与 TUI/REPL 交互契约

### 7.1 CLI 子命令（`pkg/commands/workflow.go`）

```text
deepai workflow new <需求描述> [-o <path>] [-m <model>] [--dry-run-after]
deepai workflow run <name|path> [--arg key=val ...] [--dry-run] [--concurrency 4] [--max-tokens-budget 0] [-m <model>]
deepai workflow validate <name|path>
deepai workflow list
deepai workflow clean [--all] [--older-than 168h] [--force]
```

- `--max-tokens-budget <N>`（`0` = 不限）：工作流级总 Token 护栏；耗尽后优雅拒绝新 `actor.ask()`（抛 `TokenBudgetExceededError`），放行脚本完成收尾报告落盘（§4.2(5)）。
- `deepai workflow clean`：清理已合并/废弃的工作流托管 worktree（`.worktrees/wf-*`）及早于 `--older-than`（默认 7 天，`--all` 清理全部非运行中记录）的 `.deepai/workflows/runs/*` 历史产物；对存在未推送本地提交的 worktree 默认跳过并打印提示，除非显式传 `--force`。
- 无头输出（非 TTY / CI / 后台运行）：按行打印结构化进度（`[phase]`、`[agent:start/done]`、`[board]`、`[world.run]`），退出码 `0` 表示脚本正常完成，非 `0` 表示抛错/停滞/校验失败，末尾输出主报告路径与 `summary.json` 路径。
- 落盘产物目录：`<workDir>/.deepai/workflows/runs/<YYYYMMDD-HHMMSS-shortid>/`
  - `events.jsonl`：全量时间线（阶段切换、每次 `actor.ask` 输入摘要/结果/耗时/Token、每次 `world.run` 命令/退出码/耗时、看板变更）
  - `report.md`（及脚本产出的其他 `artifact`）
  - `summary.json`：`{ run_id, workflow, args, outcome, budget_exhausted, duration_ms, total_tokens, agent_calls, world_calls, primary_artifact }`

### 7.2 REPL 斜杠命令（`pkg/chat/workflow.go`）

```text
/workflow                                           列出当前可用工作流（同 /workflow list）
/workflow new <需求描述>                             在当前仓库勘探、探针实测并生成 .deepai/workflows/<name>.dwf.js
/workflow validate <name|path>                      静态校验全阶段 Schema、角色与工具契约
/workflow run <name|path> [k=v ...] [--dry-run]     在 TUI 内实时展示阶段、看板计数与并发子代理状态，完成后将结论写入对话
/workflow clean [--all] [--older-than 168h] [--force] 清理历史运行产物与已完结的托管 worktree
```

---

## 8. 分阶段实施计划与验收门禁

按依赖自底向上拆为 4 个可独立评审、独立测试的阶段（总计新增生产代码约 1,050~1,200 行，**对 `pkg/agent/react.go` 零行改动**）：

### Phase 0 — `ctx` 级 `WorkDir` / `WriteRoot` 隔离、跨轮 `ReadTracker` 与结构化 Schema 结果（前置地基，约 190 行）

- **改动文件**：
  - `pkg/tools/context.go`：
    - 新增 `WithWorkDir` / `WorkDirFromContext`、`WithWriteRoot` / `WriteRootFromContext`。
    - 新增 `CheckWritePath(writeRoot, targetPath string) error`：① 拦截任何路径段或文件名等于 `.git` 的目标（同时覆盖常规仓库 `.git/` 目录与 **git worktree 下的 `.git` 普通文件**）；② 当 `writeRoot != ""` 时，对 `writeRoot` 做 `filepath.EvalSymlinks`（处理 macOS `/var` → `/private/var`），对尚不存在的 `targetPath` 向上回溯至最近已存在的祖先目录做 `EvalSymlinks`（若 `targetPath` 本身已存在且为软链接则一并解析最终目标）再拼回剩余段，校验 `filepath.Rel(canonRoot, canonTarget)` 不越界。
  - `pkg/tools/builtin/file.go`、`edit.go`、`grep.go`、`codemap.go`：
    - `ReadFileHandler` / `WriteFileHandler` / `EditFileHandler` / `GrepHandler` / `CodeMapHandler` 在路径非绝对时锚定 `WorkDirFromContext(ctx)`（`GrepHandler` 在调用方传入相对路径时还原相对前缀输出）；
    - **`GlobHandler` 顺序修正**：先展开虚拟路径/`~` 并完成相对 `root` 与相对 `pattern` 的 `filepath.Join(root, pattern)`，最后再将相对路径锚定到 `WorkDirFromContext(ctx)`，且在调用方传相对路径时将匹配结果还原为相对路径；
    - `WriteFileHandler` 与 `EditFileHandler` 无条件执行 `.git` 路径段拦截，并在 `WriteRootFromContext(ctx) != ""` 时强制过 `CheckWritePath`。
  - `pkg/sandbox/sandbox.go`、`pkg/tools/builtin/bash.go`：新增 `ExecDirectInDir(ctx, dir, cmd, timeout)`（`dir != ""` 时设置 `execCmd.Dir = dir` 并覆盖环境 `PWD=dir`），`BashHandler` 自动读取 `WorkDirFromContext(ctx)`。
  - `pkg/agent/toolexec.go`：
    - `runOneTool` 在 `tools.WorkDirFromContext(toolCtx) == ""` 且 `a.workDir != ""` 时注入 `tools.WithWorkDir(toolCtx, a.workDir)`；
    - 第 303 行改为 `if tools.ReadTrackerFromContext(toolCtx) == nil { toolCtx = tools.WithReadTracker(toolCtx, a.readTracker) }`，保留外层预注入的跨轮 `ReadTracker`。
  - `pkg/agent/output.go`、`pkg/subagent/types.go`、`pkg/agent/subagent.go`、`pkg/agent/subagent_context.go`：
    - `output.go` 导出 `ExtractJSON(text string) string` 与 `SchemaFromJSON(raw []byte, opts ...SchemaOption) (*OutputSchema, error)`；
    - `SubagentConfig` 增加 `WorkDir string`、`ConfineWrites bool`、`PriorMessages []models.Message`、`OutputSchemaJSON []byte`、`IgnoreProfileSchema bool`（保持 `pkg/subagent` 仅依赖 `pkg/models`，不引入 `pkg/tools`）；
    - `ExecutionResult` 增加 `SchemaErr string` 与 `RawOutput string`；
    - `SubagentExecutor.Execute` 实现双锚点（`.deepai/agents/` 与 `LoadProjectMemoryNote` 锚定主仓 `e.workDir`；`AgentConfig.WorkDir`、`buildContextFilesBlock` 与 `ConfineWrites` 对应的 `WithWriteRoot` 锚定 `effectiveWorkDir`），并将第 568 行 Schema 重试剩余工具数计算改为 `maxToolCalls - stats.ToolCalls`（对 `PriorMessages` 和上下文压缩双重免疫）。
- **可证伪验收测试**：
  - `go test -race ./pkg/tools/... ./pkg/sandbox/... ./pkg/agent/...`
  - 专项测试覆盖：① 同进程 3 个并发 worktree 子 Agent（含**子 Agent 内通过 `run_code` 嵌套调用 `read_file` / `edit_file` / `write_file` / `glob` / `bash`**）读写零串扰；② `WriteRoot` 下新建深层不存在子目录放行、软链接逃逸拒绝、worktree `.git` 文件改写拒绝；③ `GlobHandler` 在 `WorkDir` 注入下传 `root: "pkg", pattern: "**/*.go"` 正确命中子目录且保持相对路径；④ 调用方经 `tools.WithReadTracker(ctx, tracker)` 跨轮共享 `ReadTracker` 在第 2 轮直接 `edit_file` 放行、外部篡改后精准报 `StaleReadError`；⑤ `TestBuildSystemPrompt_GoldenBytesUnchangedByRefactor` 保持全绿。

### Phase 1 — `pkg/workflow` 核心运行时（约 520 行）

- **新增文件**：
  - `pkg/workflow/header.go`：`/* deepai-workflow */` 元数据解析、参数类型转换、默认值与 `enum` 校验。
  - `pkg/workflow/vm.go`：两阶段栅栏（顶层声明区 vs `workflow(fn)` 执行区）、单协程 QuickJS 事件循环、`settledCh` 流式结算、`vmCtx + workersWG.Go` 严格回收序、`inFlight == 0` 停滞立判（`OutcomeStalled`）、栈行号偏移还原。
  - `pkg/workflow/host.go`：6 组宿主原语实现（`phase`/`log`、`files.glob` 相对 POSIX 路径与 `GlobTruncatedError`、`git.worktreeAdd` 正则/分支名校验 + `.git/info/exclude` 零污染写入 + `gitMu`、`world.run` 环境合并与命名 `mutex`、`defineSchema`/`defineAgent` + 直调 `SubagentExecutor.Execute`（`ctx` 直注 `actor.readTracker`，显式计算 `SubagentConfig.TokenBudget = minPositive(actorBudget, remainingWorkflowBudget)`）+ `actor` 原子历史提交 + `ActorBusyError` 重入保护 + `TokenBudgetExceededError` 优雅熔断、`artifact`/`report`）。
  - `pkg/workflow/runstore.go`：`runs/<id>/events.jsonl` 与 `summary.json` 落盘及 Token 账单汇总。
- **可证伪验收测试**：
  - `go test -race ./pkg/workflow/...`
  - 覆盖：① `Promise.all` 快慢双分支流水线无队头阻塞；② `await new Promise(() => {})` `<50ms` 内判 `OutcomeStalled` 且在飞慢 worker 被 `vmCancel() + workersWG.Wait()` 完整回收零泄漏；③ 有状态 `actor.ask()` 成功轮续接历史、失败轮（`SchemaValidationError`）原子回滚历史、同实例并发 `.ask()` 抛 `ActorBusyError`；④ `--max-tokens-budget` 耗尽后拒绝新 `ask` 但放行脚本写完 `artifact.markdown`；⑤ `git.worktreeAdd` 在未配置 `.gitignore` 的真实临时 git 仓库上写 `.git/info/exclude`，断言主仓 `git.status().clean == true`。

### Phase 2 — `workflow new` 探针驱动自生成闭环（约 240 行）

- **新增文件**：
  - `pkg/workflow/dts.go`：内嵌并按需写出 `.deepai/workflows/workflow.d.ts`。
  - `pkg/workflow/validate.go`：`ValidateFile` 校验态 VM（同步跑完整个顶层模块，100% 校验全流程所有 `defineSchema`、`defineAgent`、`artifact.board` 与 `workflow(fn)` 唯一性，零 I/O 执行）。
  - `pkg/workflow/author.go`：`workflow_probe` 只读探针工具、`workflow_validate` 工具封装、固化五道工程铁律的 Authoring System Prompt 与生成循环。
- **可证伪验收测试**：
  - 单元测试覆盖：① `workflow_validate` 100% 检出第 4/5 阶段角色中的未知工具名、未知 `agent_type`、非 `object` 顶层 Schema、顶层偷调异步 I/O、遗漏/重复调 `workflow(fn)`；② `workflow_probe` 拦截越权调用。

### Phase 3 — CLI `deepai workflow` 与 REPL `/workflow` 接入 + 端到端验证（约 270 行）

- **改动/新增文件**：
  - `pkg/commands/workflow.go`、`pkg/commands/commands.go`：注册 `deepai workflow new|run|validate|list|clean`。
  - `pkg/chat/workflow.go`、`pkg/chat/slashcommands.go`、`pkg/chat/repl.go`：注册 `/workflow` 斜杠命令与 TUI 进度/看板事件桥接。
- **端到端验收**：
  - `go build ./... && go vet ./... && go test -race ./...`
  - 在真实仓库上用 `deepai workflow new` 自动勘探并生成组件 Bug 猎杀工作流，通过 `workflow validate` 并以 `--dry-run` 跑通完整“盘点 → 扇出审查 → 宿主拉 Issue + 纯只读分诊 → 零信任独立复核 → 产出 `report.md`”链路。

---

## 9. 风险自审与边界说明

| # | 潜在失效模式 | 设计对策 |
|---|---|---|
| **R1** | 修复员虽然 `edit_file`/`write_file`（含嵌套 `run_code`）被 `WriteRoot` 锁在 worktree 内，但通过 `bash` 执行 `cd ../.. && ...` 修改主工作区 | Phase 0 `ExecDirectInDir` 将 `cmd.Dir` 与 `PWD` 锚定到 worktree；`git.worktreeAdd` 走 `.git/info/exclude` 保持主仓干净，宿主门禁阶段可通过 `git.status()` 核查主仓未新增意外脏改动，与 `RUN_CODE_DESIGN.md` F4 口径一致 |
| **R2** | 脚本把模型输出拼进命令、worktree 路径或分支名触发非法引用或路径穿越 | `world.run(cmd, argv)` 直调 `exec.CommandContext` 无 shell 解析；`git.worktreeAdd` 强制校验 `^\.worktrees/[A-Za-z0-9._-]+$` 与 `git check-ref-format --branch`；标杆骨架使用脚本自增槽位号（`f1`、`f2`）+ `slugify` |
| **R3** | 多个并发 worktree 同时跑重型构建争抢缓存锁或打爆内存 | `Runner` 分离 `agentSem`（默认 4）与 `worldSem`（默认 8），并在 `world.run` 提供 `mutex: "<name>"` 命名互斥锁供重型门禁串行化（§4.2(4)） |
| **R4** | `Strict` JSON Schema 过严导致模型附带诊断字段时整轮作废 | `google/jsonschema-go` 默认不封闭 `additionalProperties`（沿用 `pkg/agent/output.go:189` 经验）；`author.go` 指引只将下游控制流消费的核心字段列入 `required` |
| **R5** | 大仓扇出过多批次耗尽 Token，强杀脚本导致前面已审完的结果一并丢失 | `--max-tokens-budget` 超限时仅对后续新 `actor.ask()` 抛 `TokenBudgetExceededError` 而不杀 VM，放行脚本在收尾阶段正常写出 `report.md`（§4.2(5)、§7.1） |
| **R6** | 历史运行记录与未过门禁的 worktree 堆积磁盘 | 未过门禁的 worktree 刻意保留供人工接手排障；提供 `deepai workflow clean`（默认保护含未推送提交的 worktree，支持 `--older-than` 与 `--all`）统一回收到期运行目录与已完结 worktree（§7.1） |

---

## 10. 评审修订记录

### v1 → v2（2026-12-15，响应 PR #97 首轮评审）

| 评审项 | 级别 | 处置与落点 |
|---|---|---|
| **#1 `ReadTracker` 跨轮透传、`WriteRoot` 注入链路与主仓/worktree 双锚点** | High | 采纳方式 A（真正零改 `react.go`）：调用方经 `ctx` 直注 `WithReadTracker`（v3 移出 `SubagentConfig` 以免循环导入），`SubagentExecutor.Execute` 向 `ctx` 注入 `WithWriteRoot`，`toolexec.go:303` 仅在 `ctx` 未携带 `ReadTracker` 时回落 `a.readTracker`；明确 `.deepai/agents/` 与 `MEMORY.md` 锚定主仓 `e.workDir`，工具目录与 `context_files` 锚定 `effectiveWorkDir`（§2 F1b、§8 Phase 0） |
| **#2 `GlobHandler` 拼接顺序陷阱、`files.glob` 截断契约与 `CheckWritePath` 边界** | High | ① `GlobHandler` 先拼接相对 `root` 与 `pattern` 再锚定 `WorkDir` 并保留相对路径回显；② `files.glob` 明确返回相对 `<workDir>` 的 POSIX `string[]`（默认上限 `10,000`），超限硬 reject `GlobTruncatedError`；③ `CheckWritePath` 对不存在目标回溯最近已存在祖先做 `EvalSymlinks`（含目标软链接检查），并拦截任意路径段等于 `.git` 的写入以覆盖 worktree `.git` 普通文件（§2 F1/F9、§4.2(2)、§8 Phase 0） |
| **#3 `Strict` Schema 结构化失败、Profile Schema 优先级、`stats.ToolCalls` 与失败历史回滚** | High | ① `pkg/agent` 导出 `ExtractJSON` / `SchemaFromJSON`，`ExecutionResult` 增加 `SchemaErr` 与 `RawOutput`；② `SubagentConfig` 增加 `IgnoreProfileSchema`，未传 `schema` 恒返回 `string`；③ Schema 重试工具预算改为 `maxToolCalls - stats.ToolCalls`（免疫 `PriorMessages` 与 compaction）；④ 有状态 `actor.messages` 仅在成功轮原子提交（§2 F5/F6、§4.2(5)、§8 Phase 0/1） |
| **#4 `workflow_validate` 对顶层 `await` 后置阶段无法静态触达** | High | 采纳方案 A：引入“顶层同步声明（`defineSchema` / `defineAgent` / `artifact.board`）+ `workflow(async () => { ... })` 执行体”两阶段结构，校验态 VM 零 I/O 跑完整个顶层声明区即可 100% 静态校验全流程所有阶段（§0、§3.1、§4.1、§4.2(5)、§6.1） |
| **#5 VM 退出时在飞 Worker 回收与同实例 `actor` 并发重入** | Medium | 引入 `vmCtx + workersWG.Go`，worker 经 `select` 回传或随 `vmCtx.Done()` 退出，收尾严格遵循 `vmCancel() → workersWG.Wait() → 关日志写 summary.json`；同一 `actor` 并发调 `.ask()` 立即 reject `ActorBusyError`（§4.2(5)、§5） |
| **#6 §4.2 / §7.1 与 §9 契约对齐（`mutex`、`--max-tokens-budget`、`clean`）** | Medium | §4.2(4) `world.run` 补齐 `mutex?: string`；§7.1/§7.2 补齐 `--max-tokens-budget` 与 `workflow clean` 子命令；明确 Token 预算耗尽仅 reject 后续 `actor.ask()` 而不杀 VM，保住收尾报告写出（§4.2(4)/(5)、§7.1/7.2、§9 R3/R5/R6） |
| **#7 `.worktrees/.gitignore` 污染主仓状态与 `world.run` `env` 语义** | Medium | `git.worktreeAdd` 改为先 `git check-ignore -q .worktrees`，未忽略时写入 `$(git rev-parse --git-path info/exclude)` 零污染主仓；`world.run` `opts.env` 明确为在 `os.Environ()` 上合并覆盖（`null` 删除键）（§4.2(3)/(4)） |
| **#8 §6.3 标杆脚本骨架四处细节缺陷** | Medium | ① 由宿主 `world.run("gh", ["issue", "list", ...])` 拉取开放 Issue 喂给纯只读 `triager`（剥离 `bash`）；② 解耦 `maxIssues` 开单配额与 `maxFixes` 修复配额；③ 门禁循环仅在 `round < MAX_ROUNDS` 时调用 `fixer.ask`；④ 使用脚本自增 `slotId` + `slugify` 并在宿主强制校验 `^\.worktrees/[A-Za-z0-9._-]+$` 与 `git check-ref-format --branch`（§4.2(3)、§6.2） |
| **#9 Phase 0 并发隔离测试覆盖子 Agent 嵌套 `run_code`** | Low | 采纳，已补入 §2 F10 与 §8 Phase 0 专项并发隔离验收测试清单 |

### v2 → v3（2026-12-15，响应 PR #97 复审定稿）

| 评审项 | 级别 | 处置与落点 |
|---|---|---|
| **#1 `SubagentConfig.ReadTracker` 引发 `pkg/tools ↔ pkg/subagent` 循环导入** | Blocking | 移除 `SubagentConfig.ReadTracker` 字段（保持 `pkg/subagent` 仅依赖 `pkg/models`），改为由 `pkg/workflow/host.go` 在调 `SubagentExecutor.Execute` 前直接通过 `ctx = tools.WithReadTracker(ctx, actor.readTracker)` 注入，配合 `toolexec.go:303` 守卫透传（§2 F1b、§4.2(5)、§8 Phase 0/1） |
| **#2 `tools.WithRemainingTokenBudget` 绕过 `task` 工具时对 `SubagentExecutor.Execute` 不生效** | Medium | 改为由 `pkg/workflow/host.go` 在发起 `actor.ask` 前显式计算 `remaining = maxTokensBudget - totalTokensSpent.Load()`（`<= 0` 直接 reject `TokenBudgetExceededError`），并将 `minPositive(actorTokenBudget, remaining)` 直接赋给 `SubagentConfig.TokenBudget`（§2 F4、§4.2(5)、§8 Phase 1） |
| **#3 明确 `pkg/workflow` 直调 `SubagentExecutor.Execute` 而非经 `subagent.Pool`** | Low | 已在 §2 F4、§4.2(5) 第 2 条与 §8 Phase 1 明确直调 `SubagentExecutor.Execute`（同时经 `emit` 桥接 `subagent.EmitEvent`），直接消费 `ExecutionResult.{SchemaErr, RawOutput}` 而无需改 `Task.snapshot()` |
| **#4 `workflow clean` 命令原型补齐 `[--force]`** | Low | 已在 §7.1 与 §7.2 命令原型补齐 `[--force]`，与正文说明严格对齐 |

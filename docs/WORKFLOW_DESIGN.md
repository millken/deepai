# Workflow：脚本化多 Agent 自治工作流与自生成设计（供评审）

> 状态：**草案 v1（待评审）**。日期 2026-12-15。
> 目标：在 `deepai` 单二进制内实现 `deepai workflow` CLI 子命令与 `/workflow` REPL 命令，不仅能以纯 Go `go-quickjs` 确定性编排多阶段、多角色、带独立 worktree 与双重门禁的自治工作流，还能通过 **探针驱动的生成闭环（`workflow new`）** 针对任意代码仓自动生成生产级 `.dwf.js` 工作流脚本（核心标杆场景：**多视角找 Bug → 在案查重 → 零信任独立复核 → 隔离 Worktree 修复与回归测试 → 宿主门禁验收 → 自动提 PR**）。
> 前置与参照：`pkg/runcode` 纯 Go `go-quickjs` 引擎（[RUN_CODE_DESIGN.md](RUN_CODE_DESIGN.md)，PR #46/#93）；子代理与 `Strict` `OutputSchema` 校验重试（`pkg/agent/subagent.go`、`pkg/agent/output.go`）；旧确定性编排层移除教训（`87772b6` 删除 `pkg/orchestrator`，见 [AUTONOMOUS_MULTI_AGENT.md](AUTONOMOUS_MULTI_AGENT.md) 与 [LONG_TASK_LOOP_DESIGN.md](LONG_TASK_LOOP_DESIGN.md) §1.2）；外部对照样本 `zi-ui-bug-hunt.dwf.ts` 及其运行期编译/探针产物（`dwfrun-*.mjs` / `dwfeval-*.mjs`）。
> 不在本文范围：分布式跨机 Worker 调度、AST 降级确定性字节码重放 VM、引入外部 Node.js / TypeScript 编译工具链。

---

## 0. 结论（一句话）

新增独立的 `pkg/workflow` 包与 `workflow` 命令：以 **ES2023 脚本（`.dwf.js`，运行于 `github.com/go-quickjs/go-quickjs`）** 承载确定性控制流、分批扇出、worktree 生命周期与宿主门禁裁决（`world.run`），以 **物理隔离工作目录与工具白名单的 `agent(name, opts).ask(prompt, { schema })`** 承载代码理解与局部修复；同时为 **Workflow Authoring Agent（`workflow new`）** 配备 `workflow_probe`（沙箱实测 glob 分批与基线构建命令）和 `workflow_validate`（元数据、语法、JSON Schema、角色/工具存在性静态校验）两道硬工具门，使其能针对具体仓库自己探索并写出一次跑通的高质量工作流脚本。

四条核心不变量：

1. **控制流与裁判权归脚本，推理与局部修改归子 Agent**：分批大小、并发上限、重试轮数、测试门禁是否通过（`exitCode === 0`）、PR 是否真实创建，一律由脚本调宿主确定性原语裁决，**绝不采信子 Agent 自由文本的自评**。
2. **零外部运行时依赖**：纯 Go 单二进制（`CGO_ENABLED=0`），不引入 Node.js 或 `tsc`；用运行期显式 JSON Schema 对象（配合自动生成的 `workflow.d.ts` + `// @ts-check` 提供编辑器补全）替代 TypeScript `<T>` 编译期 AST 降级。
3. **物理级权限与目录隔离**：只读审查/复核角色在宿主层剥离 `bash` / `edit_file` / `write_file`；修复角色通过 `ctx` 级 `WorkDir` + `WriteRoot` 物理锁进独立 `.worktrees/wf-<id>`，消除并发子 Agent 误改主工作区 `main` 的隐患。
4. **先探针实测，后落盘脚本**：`workflow new` 生成脚本不是一次性模板填空，必须先经 `workflow_probe` 在真实仓库上验证文件匹配规模、分批唯一性与基线测试命令退出码/耗时，再经 `workflow_validate` 校验契约后落盘。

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

1. **JS 承载任意拓扑，子 Agent 按职责最小化**：盘点分批 → `Promise.all` 只读扇出审查 → 跨批汇总查重分诊 → **零信任独立复核**（全新无上下文只读 Agent 重推证据，砍掉幻觉误报）→ 按配额（`maxIssues` / `maxFixes`）在独立 worktree 中走 `修复 → 快门禁 → 强门禁 → 提 PR → 核实 PR`。
2. **契约化 JSON 通信**：每次 `agent(...).ask()` 都有严格的 JSON Schema 约束与字段说明，脚本直接消费结构化字段（`item.c.confirmed`、`issue.duplicateOf`、`fix.fixed`），不做脆弱的正则抠文本。
3. **无状态一次性 Actor 与有状态多轮 Actor 并存**：审查员、分诊员、复核员是“即用即弃”的无状态调用（防止跨条串味和确认偏误）；而 `fixer = agent("修复员·f1", ...)` 是**有状态句柄**，门禁失败退回时携带前序修改记忆继续修，无需重新摸索整个 worktree。
4. **生成期探针（`dwfeval`）**：生成该脚本的 Agent 在落盘前，先在沙箱里试跑了一段只读探针（实测 `src/ui` 与 `src/headless` 文件数、批名唯一性、以及 `make test-tsx` 基线退出码与耗时），确保写进脚本的 glob 与验证命令不是凭空猜测。

---

## 2. 现状约束（已对码核实）

本设计严格建立在 `deepai` 当前 `HEAD`（`673ee64`，Go `1.26.1`）的真实代码行为之上。对码核实暴露出 **4 个必须在实施中一并解决的底层缺口（F1、F3、F5、F6）**：

| # | 代码事实 | 位置 | 对 Workflow 设计的影响 |
|---|---|---|---|
| **F1** | **`AgentConfig.WorkDir` 目前不改变工具的实际工作目录**：`a.workDir` 仅注入系统提示词（`"Working directory: ..."`）并用于 `initPlanFile`；`ReadFileHandler` / `WriteFileHandler` / `EditFileHandler` / `GlobHandler` / `GrepHandler` / `CodeMapHandler` 的相对路径全部直接落到进程全局 `os.Getwd()`，`ReadTracker.absKey` 也调 `filepath.Abs`（基于 `os.Getwd()`）；`BashHandler` 调 `sandbox.ExecDirect`，`execCmd.Dir` 为空，同样继承进程全局 `os.Getwd()` | `pkg/agent/promptbuild.go:56,164`、`pkg/tools/builtin/file.go:34,515-521`、`pkg/tools/builtin/edit.go:32`、`pkg/tools/readtracker.go:94`、`pkg/tools/builtin/bash.go:33`、`pkg/sandbox/sandbox.go:479-490` | **P0 前置项**：同进程并发跑 3 个 worktree 修复员时绝不能调 `os.Chdir`。必须在 `ctx` 中引入 `WorkDir` 与可选 `WriteRoot`（Phase 0），让 `FileTools` 相对路径解析与 `ExecDirect` 的 `cmd.Dir` 绑定到子 Agent 自己的 `WorkDir`；未设置时保持现有 `os.Getwd()` 行为零变更 |
| **F2** | `go-quickjs` 已完成纯 Go 接入：无 CGO、无 WASM，冷启动 `p50=335µs`，`WithMemoryLimit(256 MiB)`，`EvalFileContext` / `RunJobsContext` 原生支持 `ctx` 抢占退出且零 goroutine 泄漏；但单个 `*quickjs.Runtime` 非并发安全，只能在单一驱动 goroutine 内访问 | `go.mod:13`、`pkg/runcode/qjs.go:20-21,295-387` | Workflow 引擎可直接采用 `go-quickjs`，严格保持“单 VM 驱动 goroutine + 工作池 goroutine 执行宿主异步调用、通过 channel 回传结算”模型 |
| **F3** | `pkg/runcode/qjs.go` 当前采用**波次栅栏（wave-barrier）**且无停滞检测：① `executeBatch` 等当前微任务排出的整批 `reqs` **全部完成**后才统一 `settleOne` + `RunJobsContext`；② 当 `len(reqs) == 0 && !rt.HasPendingJobs()` 且未完成时，`qjs.go:371` 直接阻塞等待 `<-callCtx.Done()` | `pkg/runcode/qjs.go:363-385`、`pkg/runcode/schedule.go:65-128` | ① 多分支多阶段流水线（`Promise.all(toFix.map(...))`）会被最慢分支按波次锁步拖慢；② 长时无全局短超时的 Workflow 若脚本 `await` 了永不兑现的 Promise 会**永久挂死**。`pkg/workflow/vm.go` 必须改用流式完成通道 `settledCh` + `inFlight == 0` 停滞立判（§5） |
| **F4** | `subagent.Pool` 无本地并发上限（`NewPool` 刻意不设信号量） | `pkg/subagent/pool.go:24-33` | 若脚本对 20 个批次调 `Promise.all(batches.map(... agent().ask()))`，无节流会瞬间并发 20 个子 Agent 触发 429 或打满本地资源。Workflow 宿主必须内置独立的 `agentSem`（默认并发 4，可通过 `--concurrency` 覆盖） |
| **F5** | `pkg/agent/output.go` 的 `extractJSON` 从首个 `'{'` 开始扫描平衡括号，**仅支持顶层 JSON Object**（不支持顶层数组或裸标量）；且 `SubagentExecutor.Execute` 在 `Strict` `OutputSchema` 重试耗尽后走 **fail-soft**，返回 `err == nil` 且 `Result` 带 `"WARNING: output failed schema validation: ..."` 前缀 | `pkg/agent/output.go:111-165`、`pkg/agent/subagent.go:534-669,730` | ① `ask(prompt, { schema })` 规定顶层 `schema.type` 必须为 `"object"`（无 `schema` 时直接返回原始文本字符串）；② 在确定性 JS 脚本中，fail-soft 返回警告字符串会导致下游解构出 `undefined` 静默走错分支，因此 Workflow 宿主检测到校验失败时**必须 reject Promise**（抛出带 `.violations` 与 `.finalText` 的结构化 Error） |
| **F6** | `SubagentExecutor.Execute` 当前总是从单条 `RoleHuman` 种子消息起跑，并在 Schema 重试预算扣减时用 `countToolResultMessages(result.Messages)` 统计**全部历史**中的 `RoleTool` 消息数 | `pkg/agent/subagent.go:493-501,566-573,694-702` | 支持有状态多轮 `actor.ask()` 传入 `PriorMessages` 时，重试扣减必须减去进入本轮前的 `priorToolResults`，否则第 2 轮门禁修复的 `MaxToolCalls` 会被第 1 轮已消耗的调用数错误扣光 |
| **F7** | `google/jsonschema-go v0.4.3` 已是直接依赖，`jsonschema.Schema` 原生支持从任意 JSON Schema 字节反序列化并 `Resolve(nil)` 校验任意 `any` 值；未显式写 `additionalProperties: false` 时默认允许模型附带额外字段 | `go.mod:100`、`pkg/agent/output.go:8,65-73` | JS 脚本传入的 JSON Schema 对象可直接序列化后用 `jsonschema.Schema` 编译并复用 `OutputSchema` 注入与校验链路，零新依赖 |
| **F8** | `SelectSubagentTools` 已导出：支持按工具名或组名（如 `file_ops`）过滤、自动剔除 `"task"` 防止无限递归，且选择器零命中时硬报错而非静默放权 | `pkg/agent/subagent.go:752-754,798-820` | `agent(name, { tools })` 与静态校验器 `workflow_validate` 直接复用 `SelectSubagentTools` |
| **F9** | CLI 顶层命令集中在 `pkg/commands/commands.go`（`AddCommands`）；REPL 内置斜杠命令表在 `pkg/chat/slashcommands.go`（`slashCommands`），且 `LoadCommands` 会自动拦截与内置命令同名的 `.deepai/commands/*.md` | `pkg/commands/commands.go:5-13`、`pkg/chat/slashcommands.go:10-33`、`pkg/chat/command.go:38-41,59-62` | 新增 `deepai workflow` 子命令与 `/workflow` 斜杠命令接入点清晰 |
| **F10** | 子代理默认剥离 `UserInteraction`（`tools.WithUserInteraction(ctx, nil)`），`ask_clarification` 自动走非阻塞最佳判断，永不卡死等待人工输入 | `pkg/agent/subagent.go:390-393` | 天然契合全程无人值守的自治 Workflow 运行契约 |

---

## 3. 核心架构取舍

### 3.1 `.dwf.js`（ES2023 + 显式 JSON Schema）vs `.dwf.ts`（TypeScript 编译期降级）

| 维度 | `.dwf.ts` + `ask<ReviewResult>()` | **`.dwf.js` + `ask(prompt, { schema })` + `workflow.d.ts`（采用）** |
|---|---|---|
| 运行时依赖 | 需内置 TS 编译器或宿主装 Node.js 做类型擦除 + interface→JSON Schema 降级 | **零依赖**，直接进进程内 `go-quickjs` 执行 |
| Schema 可见性 | 藏在 TS 类型与 JSDoc 注释里，泛型擦除稍有复杂联合/引用就降级失败 | Schema 就是普通 JS 对象字面量（可复用、可组合、`workflow_validate` 可直接校验） |
| 编辑器体验 | 原生 TS 类型推导 | `workflow new` 自动在 `.deepai/workflows/workflow.d.ts` 生成宿主类型声明，脚本顶部加 `// @ts-check` 与 JSDoc `@typedef` 即可在 VS Code / Cursor / Zed 获得同等补全与静态检查 |
| `.dwf.ts` 兼容 | 原生 | 不鼓励手写 `<T>` 隐式提取；若用户传入 `.dwf.ts` 文件而未装外部转换器，明确报错指引使用显式 `schema` 的 `.dwf.js` |

### 3.2 事件日志 + 脚本层幂等 vs AST 站点确定性重放 VM

外部 `.zcode` 运行时把每次调用改写为 `__host.ask("ask#3", ...)` 并禁用 `Date.now()` / `Math.random()` 以支持进程崩溃后按站点序号重放。**本设计明确不采纳 AST 站点重放 VM**，理由：

1. 一旦工作流脚本在失败后需要微调一行分批或提示词逻辑，基于 AST 站点序号的 journal 立即全部失效，投入产出比极低。
2. 真实工程长任务的恢复靠的是**外部世界幂等**与**落盘产物**：
   - 开单前查 `gh issue list --state open` 查重；
   - `git.worktreeAdd` 若目标分支/目录已存在且干净可直接复用或按策略重建；
   - 宿主实时向 `.deepai/workflows/runs/<run-id>/events.jsonl` 追加每次 `phase`、`agent.ask`（含耗时、token、结构化返回值）、`world.run` 与 `report`，并支持 `artifact.json("checkpoint", data)` 供脚本按需设计 `--arg resumeRun=<id>`。

### 3.3 独立顶层执行器 vs 塞进 `react.go`

遵循 [LONG_TASK_LOOP_DESIGN.md](LONG_TASK_LOOP_DESIGN.md) 与极简原则：**绝不修改 `pkg/agent/react.go` 主循环**。
- 在 CLI 下，`deepai workflow run` 直接启动 `workflow.Runner`，不创建主聊天 ReAct Agent；
- 在 REPL 下，`/workflow run` 作为斜杠命令在当前回合外运行 `workflow.Runner`，将阶段/子代理进度流式渲染到 TUI，运行完毕后仅向会话历史追加一条紧凑的总结消息（主结论 + 产物路径），主会话上下文零中间噪声污染。

---

## 4. 脚本格式与宿主原语契约

### 4.1 目录约定与头部元数据（Frontmatter Comment）

查找优先级（同名时项目级覆盖全局）：
1. 显式文件路径（如 `./my-flow.dwf.js`）
2. 项目级：`<workDir>/.deepai/workflows/<name>.dwf.js`
3. 用户全局：`~/.deepai/workflows/<name>.dwf.js`

脚本文件顶部可声明 `/* deepai-workflow ... */` YAML 元数据块（可选，无声明则 `args` 为透传键值）：

```javascript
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
```

宿主在启动 VM 前解析元数据：
- 校验 `--arg k=v`（及 `--dry-run` 快捷映射 `dryRun=true`）：未知参数名、类型不匹配、`enum` 越界直接报错退出，不启动任何子 Agent。
- 注入 VM 内的 `globalThis.args` 与 `globalThis.run`（`{ id, name, workDir, outDir, startedAt }`）均经 `Object.freeze` 冻结。

### 4.2 宿主原语全集（仅 6 组全局绑定）

VM 内与 `run_code` 一样无原生 `fs` / `net` / `process` / `require`，所有外部能力严格经以下 6 组宿主原语进出：

#### (1) 进度与日志：`phase(name)` / `log(message)`
- 同步无阻塞调用。
- `phase(name)` 切换当前阶段标题并记录阶段耗时；`log(message)`（及 `console.log`）输出带时间戳的运行日志，落盘 `events.jsonl`。

#### (2) 只读仓库文件：`files`
- `await files.glob(pattern, { root?, includeHidden?, maxResults? }) -> string[]`
  复用 `builtin.GlobHandler` 的目录过滤契约（恒返回纯字符串数组，零命中返回 `[]`）。
- `await files.read(path, { startLine?, endLine? }) -> string`
  读取原始文本（不带行号前缀，便于脚本直接解析配置或清单），路径限制在仓库根或当前运行产物目录内。

#### (3) Git 与 Worktree 管理：`git`
- `await git.status({ cwd? }) -> { branch: string, head: string, clean: boolean, staged: string[], unstaged: string[], untracked: string[] }`
- `await git.worktreeAdd(relPath, { branch, base = "HEAD", reuse = false }) -> { path: string, relPath: string, branch: string }`
  - **路径约束**：`relPath` 必须位于 `<workDir>/.worktrees/` 下（禁止逃逸到仓库外或覆盖源码目录），宿主自动确保 `.worktrees/` 存在并写入 `.worktrees/.gitignore`（或校验已忽略）。
  - **并发安全**：内部持 `Runner.gitMu` 互斥锁串行执行 `git worktree add -b <branch> <absPath> <base>`（`reuse: true` 且该 worktree 已检出同名分支时直接复用），彻底消除 `Promise.all` 多路修复同时建 worktree 时的 `.git/config.lock` 竞争。
- `await git.worktreeRemove(relPath, { force = false }) -> void`
  同样持 `Runner.gitMu` 清理 worktree。

#### (4) 确定性外部命令与门禁：`world.run`
- `await world.run(cmd, argv = [], { cwd?, env?, timeoutMs = 300_000, tail = 16_384 }) -> { exitCode: number, stdout: string, stderr: string, timedOut: boolean, durationMs: number }`
  - **安全执行**：直调 `exec.CommandContext(ctx, cmd, argv...)`（**不经 `sh -c`**，杜绝参数拼接注入；确需管道/脚本时显式写 `world.run("bash", ["scripts/verify.sh"])`），复用 `pkg/sandbox` 的进程组清理（超时强杀整组孙进程 + `WaitDelay` 防后台管道挂死）。
  - **错误契约（对齐 `run_code` F2b）**：进程启动成功但返回非 0 退出码或超时，**均正常 resolve**（由脚本判 `res.exitCode === 0` 或 `res.timedOut`）；仅当可执行文件不存在、`cwd` 非法或父 `ctx` 被用户 Ctrl+C 取消时才 reject。
  - `tail` 对 `stdout` / `stderr` 按 UTF-8 安全字节截断保留尾部（默认 16 KiB，上限 256 KiB），避免大编译日志撑爆 QuickJS 256 MiB 堆。

#### (5) 隔离与有状态子 Agent：`agent(name, opts)`
```javascript
const reviewer = agent("审查员·ui-1", {
  type: "researcher",                              // 可选，默认 general-purpose；复用项目/插件/内置角色配置
  system: "你是资深组件评审员...",                   // 可选，覆盖或追加角色系统提示词
  tools: ["read_file", "grep", "glob", "code_map"],// 可选，硬白名单（经 SelectSubagentTools 校验）
  cwd: ".worktrees/wf-f1",                         // 可选，绑定子 Agent 的物理工作目录
  confineWrites: true,                             // 可选，设为 true 时禁止 write_file/edit_file 写 cwd 之外或 .git
  model: "smart",                                  // 可选，模型别名覆盖
  effort: "high",                                  // 可选，推理强度覆盖
  maxToolCalls: 40,                                // 可选，单次 ask 的工具调用上限
  tokenBudget: 200_000,                            // 可选，单次 ask 的总 Token 预算上限
});

const res = await reviewer.ask("审查以下文件...", {
  schema: ReviewSchema,       // 可选，顶层 type:"object" 的 JSON Schema；省略则返回 string
  contextFiles: ["AGENTS.md"],// 可选，首轮自动打包注入 <context-files>
  timeoutMs: 600_000,         // 可选，单次 ask 超时
});
```

关键行为契约：
1. **同步构造句柄，异步按需执行**：`agent(name, opts)` 仅在宿主登记 `actorID` 并立即校验 `type`/`tools`/`cwd` 合法性（非法参数当场同步抛 JS Error）；真正的 LLM 与工具调用发生在 `await actor.ask(...)`，受 `Runner.agentSem` 并发信号量节流。
2. **多轮有状态续接**：同一 `actor` 实例在 Go 侧持有 `messages []models.Message` 与独立的 `*tools.ReadTracker`（使第 1 轮 `read_file` 读过的文件在第 2 轮门禁回退 `edit_file` 时依然保有有效读印记，若期间宿主 `world.run` 改了该文件则 `CheckEdit` 精确拦截提示重读！）。第 2 次调 `actor.ask(feedback)` 时，在既有 `messages` 尾部追加新的 `RoleHuman` 消息继续运行。
3. **无状态零串味**：每次调 `agent(...).ask(...)` 新建不同实例时，`messages` 与 `ReadTracker` 完全隔离。
4. **Schema 强校验与硬失败**：传入 `schema` 时构造 `OutputSchema{ Strict: true, MaxRetries: 2 }`。校验通过后将提取出的 JSON 反序列化为 JS 对象返回；若重试耗尽仍不满足 Schema，**直接 reject Promise**（`err.name = "SchemaValidationError"`，附带 `err.violations` 与 `err.finalText`），绝不静默返回残缺对象或警告字符串。

#### (6) 看板与产物：`artifact` / `report`
- `artifact.board(id, { title, key, status, columns, cardTitle, detail })`：声明状态看板。
- `report(item, boardId)`：按主键 `item[key]` 幂等插入或更新卡片状态（如 `"已确认" → "仅开Issue" → "已提PR"`），TUI 实时刷新各列计数，CLI 打印状态变更行。
- `await artifact.markdown(id, content, { title?, primary? }) -> string`：落盘 `<outDir>/<id>.md` 并返回绝对路径（`primary: true` 作为本次运行的最终主报告）。
- `await artifact.json(id, value) -> string`：落盘 `<outDir>/<id>.json` 并返回绝对路径。

---

## 5. VM 异步事件循环与防死锁（解决 F3 & F4）

`pkg/workflow/vm.go` 不复用 `pkg/runcode` 的波次栅栏 `executeBatch`，而是采用 **单协程 VM 事件循环 + 流式结算通道**：

```mermaid
flowchart TD
    JS["QuickJS 单驱动协程\nEvalFileContext / RunJobsContext"] -->|"__wfHostAsync(op, payload)"| Q["登记 pending[id], inFlight++\n立即向 JS 返回未决 Promise"]
    Q --> W1["agent_ask Worker\n获取 agentSem (默认 4)"]
    Q --> W2["world_run Worker\n获取 worldSem (默认 8)"]
    Q --> W3["git / files / artifact Worker\ngit 写操作持 gitMu"]
    W1 -->|"完成任意 1 条"| CH["settledCh (buffered)"]
    W2 -->|"完成任意 1 条"| CH
    W3 -->|"完成任意 1 条"| CH
    CH -->|"唤醒驱动协程"| SETTLE["settleOne(id, value/err)\ninFlight--\nrt.RunJobsContext(ctx)"]
    SETTLE -->|"产生新异步请求"| Q
    SETTLE -->|"!done && inFlight==0 && !HasPendingJobs"| STALL["立即判 OutcomeStalled\n拒绝永久挂起"]
```

三条硬保证：
1. **无队头阻塞（No Head-of-Line Blocking）**：`Promise.all` 中 3 条修复流水线各自独立推进——`f1` 5 秒开完 Issue 立刻进入 `worktreeAdd` 和 `fixer.ask`，无需等 `f2` 的开单完成。
2. **确定性停滞检测（Stall Detection）**：VM 内无 `setTimeout` / 网络套接字，唯一能唤醒挂起脚本的只有 `settledCh`。因此在每轮 `RunJobsContext` 排空微任务且派发完新队列后，若脚本尚未完成（`__wfDone == null`）且 `inFlight == 0`，说明脚本 `await` 了永远不会 settle 的死锁 Promise，宿主在 `<1ms` 内以 `OutcomeStalled` 报错终止。
3. **优雅取消与账单汇总**：用户按 `Ctrl+C` 取消父 `ctx` 时，所有在飞子 Agent 与 `world.run` 进程组同步终止；每个子 Agent（无论成功、失败或中途取消）消耗的 `TokenUsage` 与 `RunStats` 均原子累加进 `WorkflowRunSummary`，写入 `runs/<id>/summary.json` 并上报 `TurnMetrics`。

---

## 6. 核心能力：`deepai workflow new` 如何自己生成高质量脚本

### 6.1 为什么不能靠“单轮提示词直接吐脚本”

让大模型盲写工作流脚本有三大高频翻车点：
1. **路径与规模失真**：猜错源码目录（例如漏掉子包或把 `*_test.*` / 生成代码算进去），或者 120 个文件只分 2 批导致审查员走马观花。
2. **门禁命令失真**：猜 `npm test` 或裸 `zig build` / `go test ./...`，实际上仓库 `AGENTS.md` 规定必须跑 `make test-tsx` + `bash scripts/verify.sh`，或基线本身就有特定前置条件。
3. **运行期晚发错误**：拼错 `agent_type` / `tools` 名称，或者写出不合法的 JSON Schema，跑了 15 分钟到第 4 阶段才报错中断。

### 6.2 探针驱动的四步生成闭环（`pkg/workflow/author.go`）

`deepai workflow new "<任务意图>"` 启动专用的 **Workflow Authoring Agent**，除了常规只读检索工具（`read_file`、`glob`、`grep`、`code_map`）和受限于 `.deepai/workflows/` 目录的写文件权限外，额外挂载两个专用工具：

| 工具名 | 作用 | 硬约束 |
|---|---|---|
| **`workflow_probe`** | 在真实的 `pkg/workflow` QuickJS VM 中试跑一段**只读探针脚本**，返回 `logs` 与 `result` | 仅开放 `args`、`files.glob`、`files.read`、`git.status`、`world.run`；**禁用 `agent()`、`git.worktreeAdd/Remove`、写产物**；总超时 60s，命令数上限 10 |
| **`workflow_validate`** | 对落盘的 `.dwf.js` 做全量静态与契约校验 | ① 解析顶部 `/* deepai-workflow */` YAML 校验 `args` 定义；② `go-quickjs` 语法编译通过；③ 干跑顶层声明或提取校验所有 Schema（`jsonschema.Schema.Resolve` 通过且顶层 `type == "object"`）；④ 校验所有 `agent()` 的 `type` 与 `tools` 选择器在当前仓库可解析（复用 `SelectSubagentTools`） |

Authoring Agent 被强制要求按以下 4 步收敛（未过 `workflow_probe` 与 `workflow_validate` 不得结束回合）：

1. **勘探仓库契约（Recon）**：并行读取仓库根 `AGENTS.md` / `DEEPAI.md`、`.claude/skills/` 或 `.deepai/skills/` 下的领域规范、`Makefile` / `scripts/` / 构建配置，摸清源码边界、测试写法、worktree 脚本与门禁分层（快档单测 vs 强档全量门禁）。
2. **探针实测（Probe）**：调用 `workflow_probe` 实跑脚本中的盘点分批代码与基线快档测试命令，核实：① 待审文件总数与每批文件数（强制 `<= 10` 个文件/批，批名唯一）；② 快档验证命令真实可执行、耗时可控且基线状态明确；③ `gh` CLI 登录态与默认主分支名（`main` / `master`）。
3. **编排落盘与契约校验（Author & Validate）**：确保 `.deepai/workflows/workflow.d.ts` 已就绪，写入 `.deepai/workflows/<slug>.dwf.js` 并调用 `workflow_validate` 直至零错误。
4. **交付运行指令**：输出脚本路径、支持的参数表，以及推荐的首条 `--dry-run` 试跑命令。

### 6.3 标杆场景固化：“找 Bug → 确认 → 修复 → 提 PR”五道工程铁律

在 `author.go` 的系统提示词中，将代码审查与自动修复提 PR 类工作流固化为五道不可省略的结构化关卡（以下展示 `deepai` 标准 `.dwf.js` 形态的核心骨架）：

```javascript
// @ts-check
/// <reference path="./workflow.d.ts" />
/* deepai-workflow
description: 多视角审查源码找真 bug，独立复核与查重后开 Issue，在隔离 worktree 修复过双档门禁并提 PR
args:
  area:      { type: string,  default: all,   description: "审查子目录范围" }
  maxIssues: { type: number,  default: 8,     description: "最多开几个 Issue" }
  maxFixes:  { type: number,  default: 3,     description: "最多走完几条修复+PR" }
  dryRun:    { type: boolean, default: false, description: "只审查与独立复核出报告，不开单不改代码" }
*/

const READ_ONLY_TOOLS = ["read_file", "grep", "glob", "code_map"];

// 铁律 1：纯代码盘点分批（每批 <= 10 文件）+ 物理只读权限扇出审查
phase("逐批只读审查");
const reviews = await Promise.all(batches.map(async (b) => {
  try {
    return await agent(`审查员·${b.name}`, {
      tools: READ_ONLY_TOOLS,
      system: reviewerSystemPrompt,
    }).ask(buildReviewPrompt(b.files), { schema: ReviewResultSchema });
  } catch (e) {
    log(`批次 ${b.name} 审查异常跳过: ${e.message}`);
    return { reviewedFiles: 0, findings: [] };
  }
}));

// 铁律 2：跨批根因去重 + GitHub 在案开放 Issue 查重（防重复报单）
phase("汇总去重与在案查重");
const triage = rawFindings.length > 0
  ? await agent("分诊员", {
      tools: [...READ_ONLY_TOOLS, "bash"],
      system: "只依据代码证据合并同一根因，并用 gh issue list --state open 查重；绝不修改任何文件或创建 Issue。",
    }).ask(JSON.stringify(rawFindings), { schema: TriageSchema })
  : { ranked: [], dropped: [] };

// 铁律 3：零信任独立复核（全新无历史只读 Agent，怀疑原报告，独立读源码重推）
phase("零信任独立复核");
const checked = await Promise.all(triage.ranked.slice(0, 12).map(async (f) => {
  const c = await agent(`复核员·${f.id}`, {
    tools: READ_ONLY_TOOLS,
    system: "只信源码不信报告推理；行号/引文不符或行为有其他代码/文档保证则判 confirmed=false。",
  }).ask(JSON.stringify(f), { schema: ConfirmationSchema });
  return { f, c };
}));
const kept = checked.filter((x) => x.c.confirmed);

// 铁律 4：每条确认的 Bug 绑定独立 Worktree（cwd + confineWrites）+ 宿主 world.run 双档门禁反馈环
if (!args.dryRun && kept.length > 0) {
  phase("隔离 Worktree 修复、门禁验收并提 PR");
  await Promise.all(kept.slice(0, Math.min(args.maxIssues, args.maxFixes)).map(async (k) => {
    const issue = await openOrDedupIssue(k, run.id);
    if (issue.duplicateOf > 0) return;

    const wt = await git.worktreeAdd(`.worktrees/wf-${k.f.id}`, {
      branch: `fix/${k.f.component}-${k.f.id}`,
      base: "main",
    });
    const fixer = agent(`修复员·${k.f.id}`, {
      type: "coder",
      cwd: wt.path,
      confineWrites: true,
    });

    let fix = await fixer.ask(buildFixPrompt(k, issue.issueNumber), { schema: FixOutcomeSchema });
    if (!fix.fixed) return;

    let passed = false;
    for (let round = 1; round <= 3; round++) {
      // 门禁命令与路径完全由宿主脚本定死，绝不取自子 Agent 返回的自由文本
      const fast = await world.run("make", ["test-tsx"], { cwd: wt.path, timeoutMs: 600_000 });
      if (fast.exitCode !== 0) {
        fix = await fixer.ask(`快档测试未过（第 ${round} 轮）：\n${fast.stdout}\n${fast.stderr}`, { schema: FixOutcomeSchema });
        continue;
      }
      const strong = await world.run("bash", ["scripts/verify.sh"], { cwd: wt.path, timeoutMs: 1_800_000 });
      if (strong.exitCode === 0) { passed = true; break; }
      fix = await fixer.ask(`强档门禁未过（第 ${round} 轮）：\n${strong.stdout}\n${strong.stderr}`, { schema: FixOutcomeSchema });
    }
    if (!passed) return;

    // 铁律 5：仅宿主门禁全绿才放行发布，且提 PR 后由宿主 gh pr view 二次核验
    const pub = await publishPR(wt, k, issue.issueNumber, fix);
    if (pub.published) {
      await world.run("gh", ["pr", "view", String(pub.prNumber), "--json", "url,state"], { cwd: wt.path });
    }
  }));
}
```

---

## 7. CLI 与 TUI/REPL 交互契约

### 7.1 CLI 子命令（`pkg/commands/workflow.go`）

```text
deepai workflow new <需求描述> [-o <path>] [-m <model>] [--dry-run-after]
deepai workflow run <name|path> [--arg key=val ...] [--dry-run] [--concurrency 4] [-m <model>]
deepai workflow validate <name|path>
deepai workflow list
```

- 无头输出（非 TTY / CI / 后台运行）：按行打印结构化进度（`[phase]`、`[agent:start/done]`、`[board]`、`[world.run]`），退出码 `0` 表示脚本正常完成，非 `0` 表示脚本抛错/停滞/校验失败，最后一行输出主报告路径与 JSON 摘要路径。
- 落盘产物目录：`<workDir>/.deepai/workflows/runs/<YYYYMMDD-HHMMSS-shortid>/`
  - `events.jsonl`：全量时间线（阶段切换、每次 `agent.ask` 的输入摘要/输出/耗时/Token、每次 `world.run` 的命令/退出码/耗时、看板变更）
  - `report.md`（及脚本注册的其他 `artifact`）
  - `summary.json`：`{ run_id, workflow, args, outcome, duration_ms, total_tokens, agent_calls, world_calls, primary_artifact }`

### 7.2 REPL 斜杠命令（`pkg/chat/workflow.go`）

```text
/workflow                       列出当前可用工作流（同 /workflow list）
/workflow new <需求描述>         在当前仓库勘探、探针实测并生成 .deepai/workflows/<name>.dwf.js
/workflow validate <name|path>  静态校验工作流脚本
/workflow run <name|path> [k=v] 在 TUI 内实时展示阶段、看板计数与并发子代理状态，完成后将结论摘要写入对话
```

---

## 8. 分阶段实施计划与验收门禁

按依赖自底向上拆为 4 个可独立评审、独立测试的阶段（总计新增生产代码约 950~1,100 行，对 `pkg/agent/react.go` 零改动）：

### Phase 0 — `ctx` 级 `WorkDir` / `WriteRoot` 隔离与多轮子代理扩展（前置地基，约 150 行）

- **改动文件**：
  - `pkg/tools/context.go`：新增 `WithWorkDir` / `WorkDirFromContext`、`WithWriteRoot` / `WriteRootFromContext`（含基于 `filepath.EvalSymlinks` 的边界校验辅助函数 `CheckWritePath`，同时拦截对 `.git/` 内部元数据文件的直接编辑/覆写）。
  - `pkg/tools/builtin/file.go`、`edit.go`、`grep.go`、`codemap.go`：相对路径在 `WorkDirFromContext(ctx) != ""` 时拼接到该目录；`WriteFileHandler` 与 `EditFileHandler` 在 `WriteRootFromContext(ctx) != ""` 时强制校验写入目标未越界。
  - `pkg/sandbox/sandbox.go`、`pkg/tools/builtin/bash.go`：新增 `ExecDirectInDir(ctx, dir, cmd, timeout)`（`dir != ""` 时设置 `execCmd.Dir = dir` 与 `PWD=dir`），`BashHandler` 自动读取 `WorkDirFromContext(ctx)`。
  - `pkg/agent/toolexec.go`：`runOneTool` 在 `a.workDir != ""` 时注入 `tools.WithWorkDir(toolCtx, a.workDir)`。
  - `pkg/subagent/types.go`、`pkg/agent/subagent.go`：`SubagentConfig` 增加可选 `WorkDir`、`ConfineWrites`、`PriorMessages []models.Message`、`OutputSchemaJSON []byte`；修复多轮 `PriorMessages` 下 `countToolResultMessages` 的增量差值计算（§2 F6）。
- **可证伪验收测试**：
  - `go test -race ./pkg/tools/... ./pkg/sandbox/... ./pkg/agent/...`
  - 专项并发测试：同一进程内 3 个 goroutine 分别绑定 `TempDir` A/B/C 并发运行子 Agent 执行相对路径 `read_file` → `edit_file` → `bash("pwd && ls")`，断言零交叉写入；越界绝对路径写入触发 `WriteRoot` 拒绝；`TestBuildSystemPrompt_GoldenBytesUnchangedByRefactor` 保持全绿。

### Phase 1 — `pkg/workflow` 核心运行时（约 480 行）

- **新增文件**：
  - `pkg/workflow/header.go`：`/* deepai-workflow */` 元数据解析、参数类型转换、默认值与 `enum` 校验。
  - `pkg/workflow/vm.go`：基于 `go-quickjs` 的单协程事件循环 + `settledCh` 流式结算 + `inFlight == 0` 停滞立判（`OutcomeStalled`）+ 栈行号偏移还原。
  - `pkg/workflow/host.go`：6 组宿主原语实现（`phase`/`log`、`files`、`git` 含 `gitMu` worktree 锁、`world.run` 进程组超时管控、有状态/无状态 `agent` 含 `agentSem` 节流与 `Strict` JSON Schema reject 契约、`artifact`/`report`）。
  - `pkg/workflow/runstore.go`：`runs/<id>/events.jsonl` 与 `summary.json` 落盘及 Token 账单汇总。
- **可证伪验收测试**：
  - `go test -race ./pkg/workflow/...`
  - 覆盖：① `Promise.all` 快慢双分支流水线不发生波次队头阻塞（用时间戳/通道栅栏断言快分支提前进入第 2 步）；② `await new Promise(() => {})` 在 `<50ms` 内以 `OutcomeStalled` 失败而非挂死；③ 有状态 `actor.ask()` 跨 2 轮保留历史消息与 `ReadTracker`；④ `Strict` Schema 重试耗尽后脚本 `try/catch` 捕获 `SchemaValidationError`（含 `.violations` 与 `.finalText`）；⑤ 并发 `git.worktreeAdd` 在真实临时 git 仓库上零锁冲突创建独立分支。

### Phase 2 — `workflow new` 探针驱动自生成闭环（约 240 行）

- **新增文件**：
  - `pkg/workflow/dts.go`：内嵌并按需写出 `.deepai/workflows/workflow.d.ts` 类型声明。
  - `pkg/workflow/validate.go`：`ValidateFile` 静态校验器（元数据 + QuickJS 编译 + JSON Schema `Resolve` 与顶层 `object` 检查 + `agent` 角色与工具白名单核验），同时供 CLI `validate` 与 Authoring 工具调用。
  - `pkg/workflow/author.go`：`workflow_probe` 只读沙箱探针工具、`workflow_validate` 工具封装、以及固化五道工程铁律的 Authoring System Prompt 与生成驱动循环。
- **可证伪验收测试**：
  - 单元测试覆盖 `workflow_probe` 拦截越权调用（调 `agent()` 或 `git.worktreeAdd` 立即拒绝）、`workflow_validate` 检出坏 Schema / 未知工具名 / 非对象顶层 Schema / JS 语法错。

### Phase 3 — CLI `deepai workflow` 与 REPL `/workflow` 接入 + 真实仓库端到端验证（约 250 行）

- **改动/新增文件**：
  - `pkg/commands/workflow.go`、`pkg/commands/commands.go`：注册 `deepai workflow new|run|validate|list`。
  - `pkg/chat/workflow.go`、`pkg/chat/slashcommands.go`、`pkg/chat/repl.go`：注册 `/workflow` 斜杠命令与 TUI 进度/看板事件桥接。
- **端到端验收**：
  - `go build ./... && go vet ./... && go test -race ./...`
  - 在真实仓库上用 `deepai workflow new` 生成组件 Bug 猎杀工作流，通过 `workflow validate` 并以 `--dry-run` 跑通完整“盘点 → 扇出审查 → 分诊查重 → 零信任独立复核 → 产出 `report.md`”链路。

---

## 9. 风险自审与边界说明

| # | 潜在失效模式 | 设计对策 |
|---|---|---|
| **R1** | 修复员虽然 `edit_file` 被 `WriteRoot` 锁在 worktree 内，但通过 `bash` 执行 `cd ../.. && ...` 逃逸修改主工作区 | Phase 0 `ExecDirectInDir` 将 `cmd.Dir` 设为 worktree 并在 `fixer` 系统提示词写明物理边界；同时在宿主门禁阶段执行 `git.status()` 检查主仓未新增意外脏改动，与 `RUN_CODE_DESIGN.md` F4（macOS 本地 CLI 不宣称内核级容器隔离）口径一致 |
| **R2** | 脚本把子 Agent 返回的不可信字符串拼进 `world.run` 的命令路径导致意外执行 | `world.run(cmd, argv)` 强制参数数组直调 `exec.CommandContext`（无 shell 解析）；Authoring 铁律明确规定门禁命令与脚本路径由工作流脚本常量定义，不取自子 Agent 输出 |
| **R3** | 多个并发 worktree 同时跑编译（如 Zig 缓存或 Go module cache）争抢锁或打爆内存 | `Runner` 将 `agentSem`（默认 4）与 `worldSem`（默认 8，脚本可在 `world.run` 传 `mutex: "verify"` 按命名互斥锁串行重型编译门禁）分开控制，兼顾高并发轻测试与互斥重构建 |
| **R4** | `Strict` JSON Schema 写了过于死板的约束导致子 Agent 附带额外诊断字段时整轮作废 | `google/jsonschema-go` 默认 `additionalProperties` 不封闭（沿用 `pkg/agent/output.go:189` PR #5 经验）；`author.go` 明确指引 Schema 只约束下游代码真正读取的 `required` 核心字段 |
| **R5** | 大规模仓库 `files.glob` 命中上千文件，脚本一次性扇出 100 个批次耗尽 Token | `Runner` 支持总 Token 预算护栏（`--max-tokens-budget`，可选）与 Ctrl+C 即时优雅终止；`author.go` 铁律要求生成脚本始终暴露 `area` 范围参数、`CONFIRM_CAP` 复核上限、`maxIssues` 与 `maxFixes` 配额闸门 |
| **R6** | 留下的失败 worktree 堆积磁盘 | **刻意保留未过门禁的 worktree**（方便人工接手现成代码与回归测试排查），状态记入看板与 `report.md`；已成功提 PR 的 worktree 可由脚本配置自动 `git.worktreeRemove` 或由 `deepai workflow clean` 统一清理 |

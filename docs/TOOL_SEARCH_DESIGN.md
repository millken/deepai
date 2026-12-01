# tool_search：工具按需加载 — 设计稿

> 状态：**已实现**（2026-12-01），默认关，`DEEPAI_TOOL_SEARCH=1` 或 `config.yaml` `tool_search: true` 开启，仅 CLI 主代理。PR #70 评审 6 条已修（2 High / 1 Medium / 3 Low），六包回归绿。A/B 基线待真实模型跑出（判据同 run_code Phase 3）。
> 目标：新增一个 `tool_search` 工具，让主代理每轮只携带**核心工具集**的 schema，其余工具由模型**按需搜索加载**——与 run_code（§1.3）配合，一个砍「每轮重发的 schema」，一个砍「中间结果进上下文」，两者正交叠加。
> 不在本文范围：向量/语义检索（v1 词级匹配）、子代理 / eval / bot 接入（§7）。

---

## 0. 结论（一句话）

`a.tools` 的语义从「全部注册工具」变为「**本轮已加载的工具**」：`New()` 在 `ToolSearch` 开启时把它收窄为核心集 ∪ `tool_search`，全量保留在 `a.allTools`；`tool_search` 对全量做词级匹配、把命中项 `Register` 回 `a.tools`，下一轮请求的 schema 自然带上它们。`react.go` 的 `reqTools = a.tools.List()` **一行不改**——它发什么，模型就看到什么。

三条不变量：

1. **能力不扩**：`tool_search` 只能发现 `a.allTools` 里已有的工具。plan mode / allowlist 的限制在 `a.allTools` 构造时就已生效，搜索不会绕过任何一道门。
2. **prompt 不说谎**：system prompt 显式点名的工具（file-op rule、todo 引导、`enter_plan_mode`）全在核心集；prompt 的各段 gate 按 `a.tools`（已加载集）探测，描述与可调用集自动一致。
3. **run_code 零改动**：run_code 的 Dispatch 在**调用时**从 `a.tools` 取镜像（RUN_CODE_DESIGN F5），所以脚本内 `tools.X` 的可见性 = 已加载集；`tool_search` 刚加载的工具，下一轮脚本立即可用。

---

## 1. 问题

### 1.1 schema 是每轮重发的固定成本

`react.go:861` 每轮 `reqTools = a.tools.List()`，把**全部**注册工具的 name + description + JSON schema 送进 `ChatRequest.Tools`。工具数随 MCP server 数量线性增长，而绝大多数轮次只用其中 3–5 个。

| 成本 | 来源 | 现有缓解 | 本文处理 |
|---|---|---|---|
| 输入 token | 全量 schema 每轮重发 | offload / aging / compact 都作用在**结果**进上下文之后 | 砍的是**请求侧**的 schema 本身：未用到的工具根本不进请求 |
| 注意力稀释 | 几十个候选工具里挑一个，弱模型选错率上升 | system prompt 的 file-op rule / search tips 做路由 | 候选集缩到十几个，路由规则也只需覆盖核心集 |

### 1.2 与 run_code 的关系

run_code 让模型用一段 JS 编排多次工具调用，**只把返回值送回上下文**。它假设脚本里能调的工具 = `a.tools`。本文把 `a.tools` 收窄后，这个假设依然成立——只是脚本可见的也是已加载集。两者叠加的路径：

```
tool_search("github")  →  下一轮 schema 带 mcp__github__*  →  run_code 里 tools["mcp__github__search"](...)
```

一次搜索、一段脚本，MCP 的几十个 schema 与几十次中间结果都不进上下文。

### 1.3 适用与不适用

适用：工具多（MCP server ≥ 2）、任务跨域（写代码 + 查 Figma + 搜网页）、长会话（schema 成本每轮累积）。

不适用：工具集本来就小的场景——子代理（按 role 收窄到 5–15 个）、eval harness（4–5 个）、bot。这些**不接** tool_search（§7）。

---

## 2. 现状约束（已对码核实）

| # | 事实 | 位置 | 对设计的影响 |
|---|---|---|---|
| T1 | 每轮请求 `reqTools = a.tools.List()`，全量 schema 每轮重发 | `pkg/agent/react.go:861` | token 账**唯一出口**：发「已加载子集」即可，该行不改 |
| T2 | `Registry` 有 `Clone / Subset(通配) / RestrictTo(精确) / ValidateAllowlist`；`Register` 重名报错；`Register/List` 自带 RWMutex | `pkg/tools/registry.go:115-455` | 加载态直接用 Registry 原语表达，不新建状态类型；handler 加载前须跳过已加载项 |
| T3 | plan mode 用 `a.fullTools = a.tools; a.tools = restricted` 做子集替换，exit 还原；串行保证 | `pkg/agent/plan.go:39-55` | **现成先例**：按需加载是同一机制的逐轮累加版，无新锁 |
| T4 | run_code Dispatch **调用时**从 `a.tools` 取镜像 | `pkg/agent/toolexec.go:290-294` | run_code 零改动（§0 不变量 3） |
| T5 | 三家 provider 对空 `Tools` 均有 `len(req.Tools) > 0` 保护 | `anthropic.go:124`、`gemini.go:161`、`openai_compat.go:130` | 核心集永远非空，不依赖此保护 |
| T6 | 子代理注册表由 `selectSubagentTools` 从 `[]models.Tool` 选中列表**重建**，零匹配硬失败 | `pkg/agent/subagent.go:185-192` | 「搜索发现」与「零匹配硬失败」语义冲突 → 子代理不接（§7） |
| T7 | eval：`evalToolCandidates` 仅 bash / ask_clarification / (run_code) / FileTools；注册表名集硬断言 == candidates ∪ {task} | `agent_eval.go:352`、`agent_eval_test.go:1479` | eval 不接 tool_search，断言不破 |
| T8 | skill Registry：`Descriptions()` 索引 + `LoadBody(name)` 按需加载正文 | `pkg/skill/registry.go:207/583` | 「目录 → 按需取正文」模式直接比照，模型已有先验 |
| T9 | `toolSchemaBytes` 也走 `a.tools.List()` | `pkg/agent/streaming.go:309` | 与 T1 同源，token 估算自动按已加载集算，无需改 |
| T10 | MCP 工具名 `<server>__<tool>`，`Groups` 含 `"mcp"` | `pkg/mcp/client.go:156` | 词级匹配按 `server` 前缀天然聚合；MCP 是 schema 体积大户 |
| T11 | system prompt 各段按 `toolReg.Get(name)` 探测决定是否注入（file-op rule / search tips / todo / delegation） | `pkg/agent/promptbuild.go:122-151` | `BuildSystemPrompt` 传 `a.tools` → gate 与可调用集自动一致 |
| T12 | 注册点 `registerChatTools` 全走 `mustRegisterTool`；run_code 用 `runCodeEnabled()` 读 `DEEPAI_RUN_CODE` | `pkg/commands/chat.go:416-491` | 开关比照同款；但 tool_search **不是注册项**（见 §4） |
| T13 | REPL 每轮 `Tools: r.cfg.ToolRegistry` 直接传**进程级**注册表；`New()` 对交互式 agent 会 `a.tools = a.tools.Clone()` 再注册 plan tools | `pkg/chat/repl.go:1682`、`pkg/agent/react.go:390-395` | 加载态必须在 Agent 内（`a.allTools`），不能改进程级注册表；**收窄必须在 Clone 之后**（§4.1） |
| T14 | eval 候选集 4–5 个，子代理 5–15 个 | T6/T7 | 只有 CLI 主代理有 schema 压力 → 仅挂主代理 |

---

## 3. tool_search 工具契约

`pkg/tools/builtin/tool_search.go`，`ToolSearchTool(all, loaded *tools.Registry) models.Tool`。

| 项 | 值 | 理由 |
|---|---|---|
| 名称 | `tool_search` | 与 T8 的 skill 加载、Claude Code 同名工具对齐，模型有先验 |
| 输入 | `query: string`（必填） | 按空白 / 逗号 / 斜杠切成词；**OR 语义**：任一词命中即候选，命中词数越多排越前（Phase 2 实测推翻了 v1 的 AND 设计：模型天然写多词查询 `"web fetch search navigate url"`，AND 让 50% 的调用零命中，「细化查询」提示从未被遵循） |
| 匹配 | 切词后 **`normalizeTerms`**：去重、丢单字符与英文虚词（a/an/the/to/in/on/of/for/or/and/with/from/by/at/is/as）、多词时丢泛限定词 `mcp`（单搜 `mcp` 保留）；`groupsContain` 跳过内部标签 `builtin`。对 name / Groups / description 做大小写不敏感子串匹配；单词得分 name=3 > group=2 > description=1，总分排序后 **`trimTailNoise`**：最高分 ≥4 时丢掉 `score×2 < max` 的尾项 | OR 下停用词/单字符会子串命中每个 name（+3），`builtin` 标签让 `in`/`ui` 命中全部内置（+2），`mcp` 让缺目标的 `"mcp github"` 加载 8 个无关 MCP 工具——三者都会借 #70 的 carry 持久化变成整场会话污染；尾噪截断防 1 分 description 擦边凑满 8 槽（#71 评审 M1/M2） |
| 候选 | `all.List()` 减去 `loaded.List()` | 已加载的工具不重复出现、不重复加载（T2：Register 重名报错） |
| 加载 | 命中项 `Register` 进 `loaded`，每次最多 `ToolSearchMaxLoad = 8` 个 | 防一次 `"mcp"` 把几十个 MCP 工具全拉回；超出只列名，提示细化 |
| 输出 | `Loaded N of M matching tools` + 每项 `name: 首句 description`；零命中返回**未加载工具的 group 清单** | 零命中时给模型一个「有哪些类别」的锚点，而不是空手 |
| `ParallelSafe` | `false` | 它改注册表；与 plan tools 同一串行路径（T3） |
| `Groups` | `["builtin"]` | 与 bash 等一致 |

v1 不做向量：工具数量级（几十到一两百）下词级匹配足够；向量检索引入嵌入依赖与冷启动，与「砍 token」的目标不成比例。

---

## 4. 加载态模型

### 4.1 构造顺序（T13 是这里的关键）

```
New(cfg):
    registry = cfg.Tools（含 present_file 克隆）
    a.tools = registry
    if !NonInteractive:
        a.tools = a.tools.Clone()        // ← plan tools 的隔离克隆
        registerPlanTools()              // enter_plan_mode 进 a.tools
    if cfg.ToolSearch:                   // ← 必须在 Clone 之后、PlanMode 之前
        a.allTools = a.tools             // 全量：含 plan tools
        a.tools = a.narrowToCoreTools()  // 核心集 + 回放 carry.loadedTools
    if !NonInteractive && cfg.PlanMode:
        enterPlanMode()                  // fullTools 存下的是核心集
```

`narrowToCoreTools` 是 Agent 方法：返回 `a.allTools.RestrictTo(coreToolNames)` 再 `Register(ToolSearchTool(a.allTools, loaded, onLoad))`——闭包捕获的 `loaded` **就是**返回值本身。两条顺序约束都是评审 #70 实测踩出来的：

- **必须在 Clone 之后**：Clone 产生副本后 `a.tools` 与闭包里的 `loaded` 分离，搜索命中全部注册进孤儿对象。症状 `Loaded 1 of 1` 但 `a.tools.Get(...) == nil`。
- **必须在 `enterPlanMode()` 之前**：`PlanMode: true` 构造（REPL `/plan`、跨轮延续、`/mission` 设计阶段）时，`enterPlanMode` 把 `a.fullTools = a.tools` 存为 fullTools、再按 `planToolNames` 收窄。若收窄在其后，`allTools` 只剩 10 个 plan 工具（`bash`/MCP 全丢），`write_plan`/`exit_plan_mode` 被 `coreToolNames` 裁掉，而 `exitPlanMode` 还原回**未收窄**全量。顺序正确时 fullTools 存的就是核心集，进出 plan mode 都在核心集语义上。`TestToolSearch_PlanModeStartKeepsPlanToolsAndCoreOnExit` 钉住。

`enter_plan_mode`/`skill`/`task`/`run_code` 列入 `coreToolNames` 但按条件注册（交互式 / `skillReg.Count() > 0` / 主代理 / `runCodeEnabled()`），`RestrictTo` 只保留 base 中**存在**的名字——未注册时自然为空，不需要手动补注册。

### 4.2 生命周期

- **跨 Run 持久（评审 #70 Medium-3）**：REPL 每条用户消息新建 Agent，`a.tools` 会回到核心集，但会话历史仍保留上一轮 `Loaded N of M matching tools`——模型看到「已加载」证据却调不到，要么踩 `not found`，要么每轮重搜（直接冲击「轮数不升」判据）。解法与 `todos` 同款：`SessionCarry.loadedTools []string` 镜像每次加载，`New()` 收窄后按名从 `allTools` 回放进 `a.tools`；`/clear` 替换整个 carry 自然重置。`TestToolSearch_LoadedNamesCarryAcrossRuns` 钉住。
- **token 锚点随加载失效**：`estimateContextTokens` 的 `lastInputTokens` 锚点假设 schema 集不变；加载后 schema 变大，锚点会低估；跨轮重置后锚点仍含已卸载 schema，会高估并误触发压缩。`onLoad` 回调里 `setTokenAnchor(0, 0)`（与 compaction 同一失效语义），下一次成功请求重建。
- **plan mode**：`enterPlanMode` 从 `a.tools`（已加载集）按 `planToolNames` 收窄，`exitPlanMode` 还原回已加载集（核心集 ∪ carry 回放）而非全量；`planToolNames` 是精确白名单、不含 `tool_search` → plan mode 下自动禁用（只读探索，合理）。`a.allTools` 全程不动。
- **进程级注册表不可变**：`narrowToCoreTools` 返回新 Registry，`cfg.Tools` 零污染（`TestToolSearch_NarrowsToCoreSet` 钉住）。

### 4.3 核心集（D1）

```
bash read_file edit_file write_file glob grep find list_dir
code_map recall_output ask_clarification present_file enter_plan_mode
todo_write skill task run_code
```

选取标准：**system prompt 点名的 + 每轮几乎必用的**。`skill`/`todo_write`/`task` 三把编排工具是评审 #70 High-2 补进的——它们与 prompt 直接绑定：

- `skill`：REPL 无条件把 `SkillRegistry.Descriptions()`（含磁盘绝对路径）拼进 system prompt，没有 `Get("skill")` gate。缺它而有 `read_file` 时，模型会直接读 `SKILL.md`，绕过 `skill` 工具的 `IsFork()` 隔离边界与 `activeSkill` 追踪。
- `todo_write`：`hasTodoTool(a.tools)` 为 false 时 `todoUsagePrompt` 不注入，M5 规划静默失效；且 `a.todos` 经 carry 跨轮，下一轮 `formatTodoNote(hasTodoTool(a.tools), a.todos)` 返回空串，进行中的清单被藏掉。
- `task`：主代理**无条件**注册（`chat.go:440`，并非按开关——本文 v1 的表述有误）。不在核心集时 `renderDelegationPrompt` 不注入，主代理看不到子代理目录；且中途搜出 `task`/`todo_write` 会在下一轮改写 `BuildSystemPrompt()`，打碎 M4-2 的同 Run 前缀缓存。这也是为什么**凡是影响 prompt 段落的工具都必须在核心集**。

`run_code` 同样列入核心集（v2 曾刻意留给搜索路径，#70 复审备忘推翻）：它是编排优化而非缺失能力，system prompt 零提及、`RunCodeDescription` 是唯一可发现性来源，模型没有动机主动 `tool_search("run_code")`。按开关注册，`RestrictTo` 对未注册名自动跳过——默认关闭时零成本，显式开启时立即可见。

---

## 5. system prompt 引导

`promptbuild.go` 新增一段，gate 在 `toolReg.Get("tool_search") != nil`——**挂在工具注册上而非配置开关上**，与 file-op rule / delegation 的 gate 同构：

> Tool loading: only a core set of tools is loaded by default. If a task needs a tool that is not in your current tool list (e.g. web search, document editing, Figma, or any MCP tool), call tool_search with a short keyword first — matching tools are then loaded and callable on the next turn. Do not guess a tool's existence; search before reporting that something cannot be done.

末句针对弱模型的「没有这个工具所以我做不了」——它不知道有 tool_search 时会直接放弃；有这句，放弃之前至少搜一次。

实现期实测踩中：gate 最初被插在 `if !nonInteractive && toolReg.Get("task")` 块**内部**，没有 `task` 工具的 agent 永远看不到引导句。`TestToolSearch_PromptFollowsRegistration` 钉住「有工具则有句、无工具则无句」。

---

## 6. 失败语义

| 情形 | 行为 |
|---|---|
| `query` 空 / 全空白 / 纯分隔符（`,,///`） | handler 返回 error（`query is required`），走工具层失败 |
| 零命中，有非 builtin 的未加载 group | **正常完成**，`No unloaded tool matched. Unloaded groups: document, web, ...` |
| 零命中，剩余未加载工具仅有 `builtin` 组或已全部加载 | **正常完成**，`No unloaded tool matched.`（省略 groups 尾巴，不留悬空前缀） |
| `query` 全是虚词/单字符（`a to in`） | `normalizeTerms` 后 `terms` 为空 → 同 `query is required` |
| 多词查询含泛词 `mcp` 但目标缺失（`mcp github` 无 GitHub） | 零命中——`mcp` 在多词时被丢弃，让模型确认「不存在」而非加载 8 个无关 MCP 工具 |
| 多词查询有明确主命中（max ≥ 4） | 1 分 description 擦边被 `trimTailNoise` 截掉，不占 8 槽、不进 carry；单词查询（max ≤ 3）保留 description 兜底 |

---

## 7. 启用与可见性

| 入口 | 是否接入 | 机制 |
|---|---|---|
| CLI 主代理 | ✅ 唯一接入点 | `DEEPAI_TOOL_SEARCH=1` 或 `config.yaml` `tool_search: true`（`setup.go` `applyTokenEfficiencyEnv` 桥接，env 优先，与 `run_code` 同款）→ `chat.go` `toolSearchEnabled()` → `ReplConfig.ToolSearch` → `agentCfg.ToolSearch` → `New()` 收窄 |
| 子代理 | ❌ | `SubagentExecutor` 从不设 `ToolSearch`；且 T6 的零匹配硬失败与「搜索发现」冲突 |
| eval harness | ❌ | 候选集 4–5 个无 token 压力；T7 名集断言不破 |
| bot | ❌ | `cmd/deepai-bot/runtime.go` 不设 `ToolSearch`，与 run_code 同款策略 |

`tool_search` 不走 `registerChatTools` 注册——它是 `New()` 收窄时由 `narrowToCoreTools` 注入的，闭包绑定到该 agent 的 `allTools`/`tools`，天然不可跨 agent 共享。

---

## 8. 风险

| # | 风险 | 缓解 |
|---|---|---|
| R1 | 模型首轮不知道某工具存在就不去搜 | 核心集覆盖 prompt 点名工具 + §5 引导句；与 skill catalog「描述 → 按需加载」同构，模型有先验 |
| R2 | 多轮累加后 `a.tools` 膨胀回全量 | 每次 ≤8 + 跨 Run 重置；若实测仍膨胀，v2 加总量上限（如 40，LRU 卸载） |
| R3 | 词级匹配召回不足（ synonyms：`git` 搜不到 `git_auto_commit` 之外的 PR 工具） | 零命中返回 group 清单引导；description 兜底得分；v2 可考虑 Groups 别名 |
| R4 | 弱模型把 `tool_search` 当万能工具每轮先搜一次 | 引导句措辞是「需要且不在列表里时才搜」；eval 双臂会暴露，判据含轮数不升 |
| R5 | 收窄点被未来重构挪到 Clone 之前 | `TestToolSearch_LoadedToolJoinsNextRequest` 端到端钉住「搜到即在下轮 schema 里」 |

---

## 9. 测试

| 文件 | 用例 | 钉住的不变量 |
|---|---|---|
| `pkg/tools/builtin/tool_search_test.go` | `LoadsMatchesAndSkipsLoaded` | 已加载项不重复出现；二次搜索零命中 |
| | `NameOutranksDescription` | name 命中排 description 命中之前 |
| | `CapsLoadsPerCall` | 11 命中只加载 8，其余列名 |
| | `PartialTermsStillHit` | OR 语义：部分词命中仍加载，未命中词不拉无关工具（Phase 2） |
| | `MoreTermsHitRanksHigher` | 多词查询命中多的工具排前，钉 c4 实测查询 `"web fetch search navigate url"`（Phase 2） |
| | `ZeroHitListsUnloadedGroups` | 零命中给 group 锚点 |
| | `RequiresQuery` | 空查询报错 |
| | `ZeroHitWithoutGroupsOmitsHint` | 剩余仅 builtin 组时零命中省略 groups 尾巴（Low-4） |
| | `TabAndNewlineSplitTerms` | `unicode.IsSpace` 切词：tab/newline 分隔的三个词各自命中对应工具（Low-4，#71 后改为真正验证切词） |
| | `GenericMcpQualifierIgnoredInMultiWordQuery` | 多词查询丢泛限定词 mcp："mcp github" 无 GitHub 时零命中；单搜 "mcp" 仍可枚举（#71 M1） |
| | `BuiltinGroupAndStopWordsDoNotHit` | builtin 组标签与停用词/单字符不产生假命中（#71 M1） |
| | `DuplicateTermsDoNotDoubleCount` | 重复词去重不计双分（#71 M1） |
| | `TailNoiseTrimmedBehindClearHit` | max≥4 时 1 分 description 擦边被截断；单词查询保留兜底（#71 M2） |
| | `OnLoadReceivesLoadedNames` | onLoad 收到加载名列表，零命中不触发（Medium-3 的钩子） |
| `pkg/agent/toolsearch_test.go` | `NarrowsToCoreSet` | `a.tools` 只含核心集 + tool_search；`allTools` 含全部 + plan tools；进程级 base 零污染 |
| | `OffLeavesRegistryWhole` | 默认关：所有现有调用方看到的就是它注册的 |
| | `LoadedToolJoinsNextRequest` | 端到端：搜到 → `a.tools` 有 → 下轮 schema 有（R5） |
| | `PromptFollowsRegistration` | 引导句 gate 在工具注册上，不在开关上（§5） |
| | `PlanModeDropsSearchAndRestoresLoaded` | plan mode 隐藏 tool_search，退出还原已加载集而非全量 |
| | `PlanModeStartKeepsPlanToolsAndCoreOnExit` | `PlanMode: true` 构造：write_plan/exit_plan_mode 存活，allTools 保全量，退出回核心集（High-1） |
| | `LoadedNamesCarryAcrossRuns` | 加载镜像到 carry + 锚点失效；下一 Run 回放进 a.tools 且不重复；plan mode 退出也回放（Medium-3） |
| | `RunCodeRidesCoreSet` | run_code 已注册→进核心集且 tool_search 不可重搜；未注册→RestrictTo 自动跳过零成本（#70 复审备忘） |
| `pkg/commands/setup_test.go` | `ApplyTokenEfficiencyEnv_ToolSearch` | `tool_search: true` 桥接 env，env 优先，默认不设（Low-5） |

回归：`go build ./... && go vet ./...`，`go test ./pkg/tools/... ./pkg/agent/... ./pkg/runcode/... ./pkg/chat/... ./pkg/commands/...`。

---

## 10. 分期

- **Phase 1（本次）**：核心集 + 词级 tool_search + prompt 引导 + CLI 开关。已完成。
- **Phase 2**：eval 双臂 A/B（比照 run_code Phase 3 harness）。判据：完成率不降、输入 token 降 ≥25%、轮数不升。默认开启与否由数据决定。
- **Phase 3（按需）**：总量上限 + LRU 卸载（R2）；Groups 别名（R3）；子代理接入若实测子代理 schema 成为瓶颈再议。

---

## 修订记录


- 2026-12-01 v5（#70 复审备忘落地）：**`run_code` 入核心集**，推翻 v2「刻意留给搜索路径」的设计。理由：run_code 是编排优化而非缺失能力，system prompt 零提及、`RunCodeDescription` 是唯一可发现性来源，模型没有动机 `tool_search("run_code")`——与 tool_search 叠加时调用率会掉零。按开关注册，`RestrictTo` 对未注册名自动跳过：默认关闭零成本，显式开启立即可见。新增 `RunCodeRidesCoreSet` 钉住两态。

- 2026-12-01 v4（PR #71 评审响应，2 Medium + 1 Low 全修）：OR 语义的两处副作用被 #70 的 `SessionCarry.loadedTools` 持久化放大。**M1** 泛词/停用词假命中——`groupsContain` 跳过内部标签 `builtin`（`in`/`ui` 子串命中全部内置 +2）；`normalizeTerms` 去重、丢单字符与英文虚词（`parse a pdf` 的 `a` 子串命中每个 name +3）、多词时丢泛限定词 `mcp`（schema 示例 `"mcp github"` 无 GitHub 时给全部 MCP 工具 +2，灌满 8 槽永久进 carry；单搜 `mcp` 保留枚举）。**M2** 1 分尾噪凑满上限——`trimTailNoise`：最高分 ≥4 时丢 `score×2 < max` 的 description 擦边项，单词查询（max ≤3）保留兜底；c2 实测 `"web search"` 15 命中加载前 8 → 只加载 ≥3 分的 4 个。**L3** 设计稿 §9 `ZeroHitWithoutGroupsOmitsHint` 行被误覆盖已恢复；`TabAndNewlineSplitTerms` 改用 `"docx\tfigma\nweb"` 真正验证切词（OR 下原用例只靠首词即可通过）。新增 5 用例钉住。
- 2026-12-01 v3（Phase 2 实测纠偏）：**匹配语义 AND → OR**。4 case × 2 臂实测：输入 token −54.9%（判据 ≥25% 大胜）、完成率 4/4、但 6 次 tool_search 调用 **3 次零命中**——全是多词查询，`"web fetch search navigate url"` 这类天然表达在 AND 下必然撞墙。v1「宁可零命中让模型细化」的假设被实测推翻。§3 输入行与 §9 测试表同步。
- 2026-12-01 v2（PR #70 评审响应，6 条全修）：**High-1** 收窄必须在 `enterPlanMode()` 之前——`PlanMode: true` 构造会把 `write_plan`/`exit_plan_mode` 裁掉、`allTools` 困在只读集、退出还原成未收窄全量（§4.1，新增 `PlanModeStartKeepsPlanToolsAndCoreOnExit`）；**High-2** `skill`/`todo_write`/`task` 入核心集——三者与 prompt 直接绑定，纠偏 v1「task 按开关注册」的错误表述（§4.3）；**Medium-3** 已加载名随 `SessionCarry` 跨轮保留 + 加载时失效 token 锚点，v1「不跨 Run 持久」的设计被评审推翻（§4.2，新增 `LoadedNamesCarryAcrossRuns`）；**Low-4** `unicode.IsSpace` 切词、纯分隔符报错、零命中无 group 时省略尾巴；**Low-5** `config.yaml` `tool_search: true` 桥接；**Low-6** 缩进/注释截断/重复断言。

- 2026-12-01 v1：实现期两处实测纠偏记入正文——§4.1 收窄必须在 Clone 之后（T13），§5 gate 必须独立于 task 块。

# tool_search：工具按需加载 — 设计稿

> 状态：**已实现**（2026-12-01），默认关，`DEEPAI_TOOL_SEARCH=1` 开启，仅 CLI 主代理。六包回归绿。A/B 基线待真实模型跑出（判据同 run_code Phase 3）。
> 目标：新增一个 `tool_search` 工具，让主代理每轮只携带**核心工具集**的 schema，其余工具由模型**按需搜索加载**——与 run_code（§1.3）配合，一个砍「每轮重发的 schema」，一个砍「中间结果进上下文」，两者正交叠加。
> 不在本文范围：向量/语义检索（v1 词级匹配）、跨 Run 持久化加载态、子代理 / eval / bot 接入（§7）。
> 体例与背景：比照 `docs/RUN_CODE_DESIGN.md`；两份文档的 F/T 表都是「对码核实的事实」，任何一条变化都要回来改本文。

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
| 输入 | `query: string`（必填） | 按空白 / 逗号 / 斜杠切成词；**所有词都必须命中**（AND），部分命中不加载——宁可零命中让模型细化，不可把一堆模糊命中塞进下一轮 schema |
| 匹配 | 对 name / Groups / description 做大小写不敏感子串匹配；单词得分 name=3 > group=2 > description=1，总分排序 | name 命中几乎一定是目标；description 命中噪声大，仅作兜底 |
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
    if cfg.ToolSearch:                   // ← 必须在 Clone 之后
        a.allTools = a.tools             // 全量：含 plan tools
        a.tools = narrowToCoreTools(a.allTools)
```

`narrowToCoreTools` 返回 `base.RestrictTo(coreToolNames)` 再 `Register(ToolSearchTool(base, loaded))`——闭包捕获的 `loaded` **就是**返回值本身。若在 Clone 之前收窄，Clone 产生副本后 `a.tools` 与闭包里的 `loaded` 分离，搜索命中全部注册进孤儿对象。实现期实测踩中：`Loaded 1 of 1` 但 `a.tools.Get(...) == nil`。

`enter_plan_mode` 列入 `coreToolNames`，但 `RestrictTo` 只保留 base 中**存在**的名字——NonInteractive / DisableEnterPlan 时 base 没有它，自然为空，不需要手动补注册。

### 4.2 生命周期

- **跨轮持久、不跨 Run**：REPL 每轮新建 Agent（T13），`a.tools` 自然回到核心集；同一 Run 内多轮累加。
- **plan mode**：`enterPlanMode` 从 `a.tools`（已加载集）按 `planToolNames` 收窄，`exitPlanMode` 还原回已加载集而非全量；`planToolNames` 是精确白名单、不含 `tool_search` → plan mode 下自动禁用（只读探索，合理）。`a.allTools` 全程不动。
- **进程级注册表不可变**：`narrowToCoreTools` 返回新 Registry，`cfg.Tools` 零污染（`TestToolSearch_NarrowsToCoreSet` 钉住）。

### 4.3 核心集（D1）

```
bash read_file edit_file write_file glob grep find list_dir
code_map recall_output ask_clarification present_file enter_plan_mode
```

选取标准：**system prompt 点名的 + 每轮几乎必用的**。`run_code` 与 `task` 刻意不在核心集——它们按开关注册、不是每个部署都有，让 `tool_search` 的匹配自然处理「有没有」比在核心集里写死更稳。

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
| `query` 空 / 全空白 | handler 返回 error（`query is required`），走工具层失败 |
| 零命中 | **正常完成**，Content 为 `No unloaded tool matched. Unloaded groups: document, web, ...` |
| 命中数 > 8 | 前 8 个加载，剩余只列名，`Not loaded (refine the query to load a specific one):` |
| `Register` 失败 | 仅在 `loaded` 已有同名时发生——候选集已排除已加载项，理论不可达；若发生返回 error 不吞 |
| 所有工具都已加载 | 候选集为空 → 零命中分支，group 清单也为空 |

---

## 7. 启用与可见性

| 入口 | 是否接入 | 机制 |
|---|---|---|
| CLI 主代理 | ✅ 唯一接入点 | `DEEPAI_TOOL_SEARCH=1` → `chat.go` `toolSearchEnabled()` → `ReplConfig.ToolSearch` → `agentCfg.ToolSearch` → `New()` 收窄 |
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
| | `AllTermsMustHit` | AND 语义：部分命中不加载 |
| | `ZeroHitListsUnloadedGroups` | 零命中给 group 锚点 |
| | `RequiresQuery` | 空查询报错 |
| `pkg/agent/toolsearch_test.go` | `NarrowsToCoreSet` | `a.tools` 只含核心集 + tool_search；`allTools` 含全部 + plan tools；进程级 base 零污染 |
| | `OffLeavesRegistryWhole` | 默认关：所有现有调用方看到的就是它注册的 |
| | `LoadedToolJoinsNextRequest` | 端到端：搜到 → `a.tools` 有 → 下轮 schema 有（R5） |
| | `PromptFollowsRegistration` | 引导句 gate 在工具注册上，不在开关上（§5） |
| | `PlanModeDropsSearchAndRestoresLoaded` | plan mode 隐藏 tool_search，退出还原已加载集而非全量 |

回归：`go build ./... && go vet ./...`，`go test ./pkg/tools/... ./pkg/agent/... ./pkg/runcode/... ./pkg/chat/... ./pkg/commands/...`。

---

## 10. 分期

- **Phase 1（本次）**：核心集 + 词级 tool_search + prompt 引导 + CLI 开关。已完成。
- **Phase 2**：eval 双臂 A/B（比照 run_code Phase 3 harness）。判据：完成率不降、输入 token 降 ≥25%、轮数不升。默认开启与否由数据决定。
- **Phase 3（按需）**：总量上限 + LRU 卸载（R2）；Groups 别名（R3）；子代理接入若实测子代理 schema 成为瓶颈再议。

---

## 修订记录

- 2026-12-01 v1：实现期两处实测纠偏记入正文——§4.1 收窄必须在 Clone 之后（T13），§5 gate 必须独立于 task 块。

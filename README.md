# DeepAI

一个基于 Go 的 AI 编码助手，采用 ReAct（Reasoning + Acting）模式，内置多 LLM 提供商支持、子代理（subagent）编排、工具调用、技能（skill）系统、MCP 集成、会话持久化与长期记忆。

DeepAI 在终端中以交互式 REPL 运行，也可作为 HTTP 网关服务对外提供会话能力。它把"大模型 + 工具 + 沙箱 + 记忆"组合成一个可扩展、可插拔的智能体运行时。

---

## 目录

- [核心特性](#核心特性)
- [架构总览](#架构总览)
- [快速开始](#快速开始)
- [配置](#配置)
- [命令行参考](#命令行参考)
- [LLM 提供商](#llm-提供商)
- [工具](#工具)
- [子代理（Subagent）](#子代理subagent)
- [对抗式自审](#对抗式自审)
- [技能（Skill）](#技能skill)
- [插件系统](#插件系统)
- [MCP 集成](#mcp-集成)
- [会话与记忆](#会话与记忆)
- [沙箱与安全](#沙箱与安全)
- [Token 效率](#token-效率)
- [API 代理（开发调试）](#api-代理开发调试)
- [项目结构](#项目结构)
- [开发](#开发)
- [文档](#文档)
- [许可证](#许可证)

---

## 核心特性

- **ReAct 智能体循环**：思考 → 工具调用 → 观察 → 再思考，支持并行与串行工具调用、流式输出、上下文压缩。
- **多 LLM 提供商**：OpenAI、Anthropic、Qwen、DeepSeek、Gemini、Groq、GLM、Ollama、Bedrock、OpenAI 兼容网关，统一抽象。
- **子代理编排**：通过 `task` 工具把任务委派给独立的专家代理（coder、researcher、architect 等 11 种内置类型），池化并发、超时控制、事件流回传。
- **对抗式自审**：可选的编辑后审查闭环——独立上下文的 correctness-reviewer 对改动出具结构化裁决，不通过则有界回注修复（最多 2 轮），审查者写树即弃裁决。
- **丰富的内置工具**：bash、文件读写编辑、代码地图、git 全家桶、web 搜索/抓取/图片搜索、图像查看、记忆等。
- **技能系统**：用 `SKILL.md` + YAML frontmatter 定义可复用工作流，支持动态注入、模型/effort 覆盖、路径匹配。
- **Claude 插件兼容**：发现并加载 Claude Code 风格的插件包（skills、agents、commands、MCP servers）。
- **MCP 集成**：通过 `.mcp.json` 连接任意外部 MCP 服务器（stdio / SSE / HTTP），自动注册为工具。
- **会话持久化**：SQLite 存储会话历史，支持恢复、续聊、导出、重命名、清理、统计。
- **项目记忆与扩展钩子**：CLI 通过 `.deepai/MEMORY.md`（`memory_file` 工具与 `/learn` 命令）记录可审计的项目知识并在每轮尾部注入上下文；`pkg/agent` 提供 `MemoryInject` / `MemoryFlush` 钩子供外部运行时（如 `deepai-bot`）接入长期记忆。
- **沙箱隔离**：Landlock → bubblewrap（bwrap）→ direct 三级降级，限制 bash 与文件操作的作用域。
- **Token 效率**：可选的工具结果老化（T1）、对话压缩（T4）、Phase 0 指标采集，用于优化长会话成本。
- **交互式 TUI**：基于 bubbletea 的终端界面，语法高亮、Markdown 渲染、斜杠命令、会话选择器。
- **常驻 Bot 服务**：`deepai-bot` 把 agent 作为后台服务运行，以 REST / SSE / NDJSON / WebSocket 提供会话、流式事件、断线续传、远程回答提问与打断，内置 Web 控制台；与 CLI 共享配置与技能，会话和记忆存放在独立的 `~/.deepai/bot/bot.db`（见 [`docs/BOT_DESIGN.md`](docs/BOT_DESIGN.md)）。

---

## 架构总览

```
┌─────────────────────────────────────────────────────────────┐
│                      用户入口                                │
│   deepai (REPL TUI)          deepai-bot (HTTP/SSE/WebSocket) │
└──────────────┬─────────────────────────────────────┬────────┘
               │                                     │
               ▼                                     ▼
┌──────────────────────────────────────────────────────────────┐
│                    pkg/agent (ReAct 引擎)                     │
│  系统提示构建 → LLM 调用 → 工具调用 → 上下文压缩 → 记忆注入    │
└──────┬────────────────┬───────────────┬──────────────┬───────┘
       │                │               │              │
       ▼                ▼               ▼              ▼
┌────────────┐  ┌──────────────┐ ┌────────────┐ ┌─────────────────┐
│ pkg/llm    │  │ pkg/tools    │ │ pkg/subagent│ │ 记忆注入与扩展   │
│ 多提供商抽象│  │ 内置+MCP+插件│ │ 子代理池    │ │ MEMORY.md/Hooks │
└────────────┘  └──────┬───────┘ └──────┬─────┘ └─────────────────┘
                       │                │
                       ▼                ▼
                ┌────────────┐  ┌────────────────┐
                │pkg/sandbox │  │ 新建独立 Agent  │
                │Landlock/bwrap│ │ (复用 ReAct)   │
                └────────────┘  └────────────────┘
```

**核心设计**：子代理不是简化版，而是新建一个完整的 `agent.New` 实例，拥有独立的工具子集、系统提示、模型与超时，复用同一套 ReAct 引擎。

---

## 快速开始

### 前置要求

- Go 1.26+（见 `go.mod`）
- Linux / macOS / Windows（沙箱完整功能推荐 Linux，支持 Landlock）
- 至少一个 LLM 提供商的 API Key

### 安装

```bash
git clone <repo-url>
cd deepai
make build          # 生成 ./bin/deepai
# 或安装到 ~/.local/bin
make install
```

### 首次配置

```bash
deepai setup
```

交互式向导会引导你完成：
1. 选择 LLM 提供商（openai / anthropic / qwen / deepseek / gemini / groq / glm / ollama / bedrock / openai-compat）
2. 填入 API Key（存入 `~/.deepai/.env`，与配置分离）
3. 选择模型
4. 可选：配置数据库连接

配置完成后，直接运行：

```bash
deepai                    # 启动交互式 REPL
deepai -m claude-sonnet-4-20250514   # 覆盖模型
```

---

## 配置

DeepAI 的配置分三层，按优先级从高到低：

### 1. 命令行参数

见[命令行参考](#命令行参考)。

### 2. 配置文件 `~/.deepai/config.yaml`

```yaml
provider: openai                    # LLM 提供商
model: gpt-4o                       # 默认模型
base_url: ""                        # 可选，自定义 API 端点
context_window: 192000              # 模型上下文窗口（token）
database_url: ""                    # 可选，Postgres 连接串
request_timeout: 30                 # agent 单次运行超时（分钟，0=无限）
mode: ""                            # "" 或 "interactive"（默认）；"autonomous" 跳过用户确认
reasoning_effort: ""                # 推理强度（也可写 effort）：low/medium/high/xhigh/max；空=模型或服务商默认

# Token 效率（可选，默认关闭）
token_metrics: ""                   # "1" 写入默认路径；或指定 JSONL 文件路径
token_aging: false                  # true 启用 T1 工具结果老化

# 对抗式自审（可选，默认关闭；详见 docs/ADVERSARIAL_REVIEW_DESIGN.md）
review_after_edit: false            # true 启用编辑后自动对抗式审查
review_token_budget: 0              # 单次审查 token 预算：0=默认 150000，负值=不限
review_timeout: 0                   # 单次审查超时（分钟，0=默认 10 分钟）
review_model: ""                    # reviewer 跑哪个模型（models[] 别名）；空=主模型（同源盲区）

# 长任务闭环（可选，默认关闭；详见 docs/LONG_TASK_LOOP_DESIGN.md）
mission_on_plan: false              # true 时进入 plan mode 的普通 turn 会升级为 /mission 闭环
```

### 3. 环境变量 `~/.deepai/.env`

API Key 等敏感信息存放于此，不会被提交：

```bash
OPENAI_API_KEY=sk-...
ANTHROPIC_API_KEY=sk-ant-...
DEEPSEEK_API_KEY=sk-...
# ... 其他提供商
```

**Token 效率环境变量**（优先级高于 config.yaml）：

| 变量 | 说明 |
|------|------|
| `DEEPAI_TOKEN_METRICS` | `1`/`true` 写入 `$TMPDIR/deepai-token-metrics.jsonl`；其他非空值作为输出路径；空=关闭 |
| `DEEPAI_TOKEN_AGING` | `1`/`true` 启用 T1 工具结果老化 |
| `DEEPAI_MAX_OUTPUT_TOKENS` | 覆盖主 agent 与所有 subagent 的单次回复最大输出 token 数（默认 16384）。非法值（非数字、空、0、负数，或远超合理范围）会被忽略并回退到默认值，绝不会把 0 传给 provider（0 会被 provider 当作"用它自己的默认值"，如 Anthropic 的 8192，从而重新出现截断问题） |

### 网络代理与超时

所有出网请求都遵循标准代理环境变量，无需额外配置项：

```bash
export HTTPS_PROXY=http://127.0.0.1:7890
export HTTP_PROXY=http://127.0.0.1:7890
export NO_PROXY=localhost,127.0.0.1,.internal   # 例外列表
```

覆盖范围：模型 API 请求（`pkg/llm`）、`web_search` / `image_search`、`web_fetch` /
`web_fetch_batch`、以及 `deepai proxy` 转发到上游的请求。`ALL_PROXY` 与小写形式同样生效。

网络慢或走代理时链路更长，默认超时可能不够：

| 变量 | 默认 | 说明 |
|------|------|------|
| `DEEPAI_WEB_TIMEOUT` | `20s` | web 工具单次请求总超时。接受 `45s`、`2m`，或纯数字（秒） |
| `DEEPAI_WEB_DIAL_TIMEOUT` | `10s` | web 工具 TCP 连接超时，同样格式 |

> **安全说明**：web 工具默认拒绝访问私网/回环/云元数据地址。配了代理之后，目标域名改由代理解析，
> 因此这层防护对「只能通过域名解析到私网」的目标不再生效——URL 里直接写私网 IP 仍然会被拒绝，
> 域名类目标则交由代理自身策略把关。不希望放宽的话，用 `NO_PROXY` 把内网域名排除在代理之外。

### 项目级指令 `DEEPAI.md`

在项目根目录放置 `DEEPAI.md`，内容会注入为系统提示，用于给 agent 项目特定的指令：

```markdown
# DEEPAI.md

## 规范
- 使用 Go 1.26
- 遵循现有项目约定
- 不要自动 commit
```

全局指令放在 `~/.deepai/DEEPAI.md`，项目指令覆盖全局。

---

## API Key 密封

API key 默认以明文存在 `~/.deepai/.env`。任何 CLI agent —— 包括 deepai 自己 —— 都能用 `read_file` 或 `grep` 读到它，然后把它送进远端模型的上下文与日志。密封把文件里的值换成绑定本机磁盘序列号的密文，让读取这个文件的收益归零。

```bash
deepai key seal            # 把 .env 里现存的明文密钥就地加密
deepai key set anthropic   # 录入新密钥并直接以密文存储
deepai key list            # 查看每个密钥是密文、明文还是缺失
deepai key check           # 查看本机的绑定来源与各密钥能否解密
```

密封后 `.env` 长这样：

```
ANTHROPIC_API_KEY=enc:v1:RFBLMQEBAWQ4ZDI3M2EwNmY0NGM5YjljOWM1YmM5...
```

解密发生在真正发出请求之前，所以进程环境变量里存的也是密文 —— `printenv` 和 `/proc/<pid>/environ` 同样看不到明文。

**绑定与容错。** 密钥绑定到本机固定磁盘的序列号，每块盘各封装一份，因此换掉多块盘中的一块不会锁死。密文拷到另一台机器则无法解密。云主机、WSL2 与部分虚拟机不报可用的磁盘序列号，此时自动降级绑定到 OS 安装 ID，再不行降级为纯混淆 —— 但绝不退回明文。`deepai key check` 会明确显示当前处于哪一级。

**这不是抗本地攻击者的密码学保护。** deepai 以你自己的身份运行，因此凡是它能无交互拿到的密钥材料，同用户的其他进程原理上也能拿到。它提供的是成本壁垒：意外泄露被完全阻断，而拿到明文需要刻意的多步操作。刻意没有提供打印已存密钥的命令。

**向后兼容。** 明文密钥永久可用，现有安装无需任何改动。CI 与容器环境可以继续用明文环境变量。

---

## 命令行参考

DeepAI 基于 cobra 构建。根命令直接进入 REPL，子命令提供管理功能。

### 交互模式（默认）

```bash
deepai                    # 启动 REPL
deepai -v                 # 启用调试日志
```

### 全局标志

| 标志 | 说明 |
|------|------|
| `-q, --query <text>` | **已废弃**：单次查询模式已移除，传入会直接报错；请使用交互式 REPL |
| `-r, --resume [id]` | 恢复会话；不带参数打开交互式选择器 |
| `-c, --continue` | 继续最近一次会话 |
| `-m, --model <name>` | 覆盖配置中的模型 |
| `--max-turns <n>` | 单次运行最大 agent 轮次（0=无限） |
| `-v, --verbose` | 启用调试日志 |

### `deepai setup`

交互式配置向导。子命令：

- `deepai setup provider` — 仅配置提供商
- `deepai setup model` — 仅配置模型
- `deepai setup database` — 仅配置数据库

### `deepai session`

管理会话历史（SQLite 存储）：

```bash
deepai session list              # 列出会话
deepai session show <id>         # 查看会话内容
deepai session rename <id> <title>
deepai session export <id>       # 导出为 JSON/Markdown
deepai session delete <id>       # 删除会话
deepai session prune             # 清理空/旧会话
deepai session stats             # 会话统计
```

### `deepai plugin`

管理 Claude 风格插件：

```bash
deepai plugin install <git-url> [--name N] [--subdir S] [--project] [--force]
deepai plugin add <path>         # 符号链接本地插件（开发用）
deepai plugin list               # 列出已安装插件
deepai plugin remove <name>      # 移除插件
```

`--project` 把插件装到 `<cwd>/.deepai/plugins` 而非全局 `~/.deepai/plugins`。

### `deepai version`

打印版本信息。

### REPL 内斜杠命令

在 REPL 中输入 `/` 触发：

| 命令 | 说明 |
|------|------|
| `/help` | 显示帮助 |
| `/clear` | 清空当前会话历史 |
| `/history` | 显示对话历史 |
| `/sessions` | 列出最近会话 |
| `/new` | 开启新会话 |
| `/title` | 设置会话标题 |
| `/save` | 保存会话元数据 |
| `/undo` | 撤销上一轮 |
| `/compact` | 立即压缩上下文 |
| `/plan` | 进入计划模式（只读探索） |
| `/grill-me [topic]` | 进入只读深度访谈，逐题追问对齐方案并落盘至 `.deepai/plans/` 供确认执行 |
| `/run` | 退出计划模式（完整工具权限） |
| `/review [on\|off\|status]` | 手动对抗式审查未提交改动；或切换本会话的自动审查开关 |
| `/model [name]` | 查看/切换模型 |
| `/status` | 显示已加载工具/插件与调用统计 |
| `/exit` | 退出 REPL |

---

## LLM 提供商

DeepAI 通过 `pkg/llm` 抽象所有提供商，统一为 `LLMProvider` 接口（`Chat` / `Stream`）。底层分为三种协议实现：`anthropic` 原生协议、`openai` 兼容协议与 `gemini` 原生协议。

| 提供商 | API Key 环境变量 | 协议 | 备注 |
|--------|------------------|------|------|
| `openai` | `OPENAI_API_KEY` | openai | 支持 `OPENAI_BASE_URL` 自定义端点 |
| `anthropic` | `ANTHROPIC_API_KEY` | anthropic | 支持 `ANTHROPIC_BASE_URL` |
| `qwen` | `QWEN_API_KEY` | openai | 通义千问 |
| `deepseek` | `DEEPSEEK_API_KEY` | openai | DeepSeek |
| `gemini` | `GEMINI_API_KEY` | gemini | Google Gemini，支持 `GEMINI_BASE_URL` |
| `groq` | `GROQ_API_KEY` | openai | Groq |
| `glm` | `GLM_API_KEY` | openai | 智谱 GLM |
| `ollama` | `OLLAMA_API_KEY` | openai | 本地 Ollama |
| `bedrock` | `BEDROCK_API_KEY` | openai | AWS Bedrock |
| `openai-compat` | `OPENAI_API_KEY` | openai | 任意 OpenAI 兼容网关 |

切换提供商只需修改 `config.yaml` 的 `provider` 字段或重新运行 `deepai setup provider`。

> **gemini 协议迁移说明**：`gemini` 现在走 Gemini 原生协议（`generateContent`）。此前 `gemini` 走 OpenAI 兼容协议，且几乎只能在配了 `base_url` 指向 OpenAI 兼容网关时才能工作——这类配置请把 `provider` 改为 `openai-compat`（沿用原网关地址与 key），否则同样的配置会以原生协议打到网关上。直连官方 API 则无需 base URL；如需覆盖，`GEMINI_BASE_URL` 填 API origin（如 `https://xxx.googleapis.com/`，SDK 自动拼接 `/v1` 等版本段），不要带 `/v1beta` 之类的版本路径，否则会拼出 `/v1beta/v1/models/...`。

---

## 工具

工具是 agent 感知与操作世界的接口，统一注册到 `tools.Registry`。每个工具声明 `Name`、`Description`、`Groups`、`InputSchema`（JSON Schema）与 `Handler`。

### 内置工具

| 分类 | 工具 | 说明 |
|------|------|------|
| **Shell** | `bash` | 执行 shell 命令，返回 stdout/stderr/exit_code |
| **文件** | `read_file` `write_file` `edit_file` `list_dir` `glob` `grep` `find` `code_map` | 代码地图按符号签名索引，避免读全文 |
| **Git** | `git_auto_commit` | AI 生成提交信息；其余 git 操作走 `bash` |
| **Web** | `web_search` `web_fetch` `web_fetch_batch` `image_search` | DuckDuckGo 搜索，SSRF 防护 |
| **展示** | `present_file` | 向用户展示文件内容 |
| **代理** | `task` | 委派子代理（见下节） |
| **交互** | `ask_clarification` | 向用户提问（autonomous 模式下走 best-judgment） |
| **技能** | `skill` | 调用已加载的技能 |
| **计划** | `enter_plan_mode` | 进入只读计划模式（非交互模式禁用） |

### 工具描述优化

工具描述经过精心裁剪（T3 策略）：文件操作路由规则集中在系统提示，避免在每个工具描述中重复，节省 token。

---

## 子代理（Subagent）

子代理是 DeepAI 的核心编排能力。主 agent 通过 `task` 工具把子任务委派给独立的专家代理，每个子代理拥有自己的工具子集、系统提示、模型与超时。

### 工作方式

1. 主 agent 调用 `task` 工具，传入 `description`、`prompt`、`agent_type`
2. `SubagentPool` 创建任务，经信号量限流后异步执行
3. `SubagentExecutor` 新建一个完整的 `agent.New` 实例（复用 ReAct 引擎）
4. 子代理独立运行，事件流回传给主 agent
5. 主 agent 阻塞等待结果，把最终输出作为工具返回值

### 内置 Agent 类型（11 种）

| 类型 | 用途 | 默认工具集 |
|------|------|-----------|
| `general-purpose` | 通用平衡助手 | 全部 |
| `coder` | 编码、调试、实现 | bash+文件+git+task+skill |
| `researcher` | 研究、阅读、综合 | 只读工具+task |
| `analyst` | 结构化分析 | 文件+分析工具 |
| `correctness-reviewer` | 正确性对抗审查（内部评审门专用，不公开广播） | 只读+bash+JSON OutputSchema |
| `product-manager` | 产品规划 | 只读+ask_clarification |
| `architect` | 系统设计 | 只读工具 |
| `bash` | 命令执行 | 仅 bash |
| `frontend` | 前端开发 | 全栈前端工具 |
| `ui-designer` | UI/UX 设计 | 设计+web 工具 |
| `news` | 新闻研究 | web 搜索+抓取 |

### 关键设计

- **递归防护**：子代理的工具集中自动剔除 `task`，防止无限嵌套。
- **用户交互隔离**：子代理剥离 `UserInteraction`，永不阻塞等待用户——计划自动批准，澄清走 best-judgment。
- **并发控制**：默认 4 个并发子代理，每个最长 15 分钟。
- **独立模型**：`SubagentConfig.Model` 支持为子代理指定不同模型（双模型路由基础）。

### 自定义 Agent 类型

在 `.deepai/agents/` 下放置 YAML 或 MD 文件即可定义新类型：

`.deepai/agents/my-reviewer.yaml`:
```yaml
type: my-reviewer
name: My Reviewer
description: 自定义代码评审
system_prompt: "你是一个代码评审专家..."
tools: ["read_file", "grep", "code_map"]
max_turns: 8
temperature: 0.2
```

解析优先级：**项目 YAML > 项目 MD > 插件 MD > 内置 > general 回退**。

详见 [`pkg/subagent/README.md`](pkg/subagent/README.md) 与 [`docs/MULTI_AGENT.md`](docs/MULTI_AGENT.md)。

---

## 长任务闭环（/mission）

> 完整设计与决策记录见 [docs/LONG_TASK_LOOP_DESIGN.md](docs/LONG_TASK_LOOP_DESIGN.md)。只经 `/mission` 进入；`mission_on_plan: true` 可让 plan mode 自动升级。

`/mission <任务>` 让一次长任务在无人逐步批准的情况下走完 **设计 → 设计评审 → 实施 → 实施评审**，并用落盘的**章程**（而不是对话记忆）防止跑偏：

```
/mission <任务>
   └─ DESIGN（plan mode，只读）──▶ design-reviewer 独立评审计划
         │ 不通过 → 带着 issue 重写计划（最多 3 轮）
         │ 通过   → 锁章程（scope_files + acceptance）
         ▼
      IMPLEMENT ──▶ 范围硬门（代码判定，不花 reviewer）
         │             越界 → 命令 revert（独立 2 轮，不占评审轮）
         ▼
      correctness-reviewer 评审（对照章程，不是对照最近的闲聊）
         │ 通过 → done ；计划本身有问题 → 升回 DESIGN（整任务 1 次）
         └ 轮次用尽 / 空转 / fail-soft → handed_over（明示未通过评审）
```

要点：

- **章程锁定**：设计通过时把 `scope_files`/`acceptance` 落盘为 `charter.lock.json`，此后每次请求的尾部注入都带上它 —— 压缩之后依然在。
- **范围是硬门**：越界文件由代码判定（对照实施相起点快照），不花 reviewer；`*_test.go` 与 `testdata/` 伴生自动在范围内。
- **只有评审通过才算完成**：空改动是 `idle`，fail-soft 是 `handed_over`，都不会被写成 `done`。
- **跨模型审查**：`review_model` 指向另一个 `models[]` 别名，设计评审与实施评审都跑在那个模型上，实施仍用主模型。reviewer 与实现者同模型时共享同一批盲区（同样的先验、同样的习惯、同样读错同一个边界），而计划阶段连编译器都没有。别名写错会在启动时被丢弃并警示，不会让每次审查静默失败。`/review status`、`/mission status` 都会报 reviewer 跑在哪个模型上。
- 状态落在 `.deepai/missions/<id>/`（`brief.md` / `design.md` / `charter.lock.json` / `state.json` / `reviews.jsonl`），`deepai -c` 续接同一会话的活动任务。
- 命令：`/mission <任务>` 开始、`/mission` 续跑、`/mission status` 查看、`/mission abort` 结束（不回滚已落地的编辑）。

---

## 对抗式自审

> 完整设计与决策记录见 [docs/ADVERSARIAL_REVIEW_DESIGN.md](docs/ADVERSARIAL_REVIEW_DESIGN.md)。默认关闭，`review_after_edit: true` 启用。

agent 完成代码编辑后，REPL 自动触发一次**独立上下文的对抗式审查**，不通过则把问题回注给 agent 修复，直到通过或达到轮数上限：

```
用户请求 → agent 编辑代码 → gate（改了什么文件？）
  → correctness-reviewer 子代理（只看需求+diff+文件，不看实现推理）
  → pass：放行  |  fail：回注修复（最多 2 轮）→ 重审  |  仍 fail：交人工裁决
```

关键机制：

- **触发是代码保证的**：改动归因 = `edit_file`/`write_file` 工具记录 ∪ turn 边界 `git status` 快照差集（后者捕获 `go fmt`、`sed -i` 等 bash 间接编辑）；不依赖模型自觉。
- **审查是独立的**：reviewer 拿到的是原始需求 + 范围限定 diff（`git diff -- <改动文件>`，untracked 新文件以 `--no-index` 拼入）+ 文件全文，看不到实现者的推理轨迹。
- **裁决是结构化的**：`ReviewResult` JSON schema 严格校验；每个 issue 必须附可复现失败场景（`scenario` 字段），给不出场景必须 pass——同时压制假阳性与空泛指控。
- **循环是有界的**：修复轮上限 2（硬编码常量），仍不过则原样呈给用户，不自动回滚。
- **失败是软着陆的**：审查超时/解析失败/改动过大，一律放行并明确警示"本次改动未经审查"，绝不阻断主流程。
- **审查者不可写**：审查前后快照比对，reviewer 的 bash 一旦写了工作树（无论恶意还是脚本副作用），裁决即被丢弃并警示。

手动入口：`/review` 立即审查未提交改动（自动开关关闭时也可用）；`/review on|off` 切换本会话的自动审查。

---

## 技能（Skill）

技能是可复用的、参数化的工作流，用 `SKILL.md` + YAML frontmatter 定义。技能可以由用户显式调用（`/skill-name`），也可以由 LLM 自动调用。

### 技能目录

技能从以下位置加载（后者覆盖前者）：
- `~/.deepai/skills/<name>/SKILL.md` — 全局
- `<project>/.deepai/skills/<name>/SKILL.md` — 项目
- `<plugin>/skills/<name>/SKILL.md` — 插件

### Frontmatter 字段

```yaml
---
name: my-skill
description: 做某件事
argument-hint: "<target>"
disable-model-invocation: false   # true 则只能用户调用
user-invocable: true              # nil/true 允许用户调用
allowed-tools: [Read, Grep, Bash] # 限制技能内可用工具
model: claude-sonnet-4-20250514   # 覆盖模型
effort: high                      # 推理强度
max-turns: 10                     # DeepAI 扩展
temperature: 0.1                  # DeepAI 扩展
paths:
  - "src/**/*.go"
shell: bash
---
技能正文（Markdown），支持 !`command` 动态注入与 $ARGUMENTS。
```

详见 [`docs/SKILL_DESIGN.md`](docs/SKILL_DESIGN.md)。

---

## 插件系统

DeepAI 兼容 Claude Code 插件包格式。一个插件是包含 `.claude-plugin/plugin.json` 清单的目录，可捆绑：

- **skills** — `<plugin>/skills/` 下的技能
- **agents** — `<plugin>/agents/` 下的自定义 agent 类型（MD 格式）
- **commands** — `<plugin>/commands/` 下的斜杠命令（注册为 `plugin:cmd`）
- **MCP servers** — 清单中的 `mcpServers` 配置

### 安装插件

```bash
# 从 git 仓库克隆
deepai plugin install https://github.com/user/my-plugin
deepai plugin install https://github.com/user/marketplace --subdir plugins/foo

# 本地开发（符号链接）
deepai plugin add ./my-plugin

# 列出 / 移除
deepai plugin list
deepai plugin remove my-plugin
```

插件发现顺序：全局 `~/.deepai/plugins` → 项目 `<cwd>/.deepai/plugins`。

插件包的加载与命令发现见 [`pkg/claudeplugin/README.md`](pkg/claudeplugin/README.md)，命令文件的写法见 [`docs/CLAUDE_PLUGIN_COMMANDS_GUIDE.md`](docs/CLAUDE_PLUGIN_COMMANDS_GUIDE.md)。

> 早前基于 `.so`/`.dll` 的原生工具插件加载（`pkg/plugin`）已移除，改用上述 Claude 插件包格式。

---

## MCP 集成

DeepAI 是 MCP（Model Context Protocol）客户端，可连接任意外部 MCP 服务器并将其工具注册到 agent。

### 配置

在项目根目录放置 `.mcp.json`（项目级）或 `~/.deepai/mcp.json`（全局）：

```json
{
  "mcpServers": {
    "filesystem": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "/tmp"]
    },
    "remote-server": {
      "type": "http",
      "url": "https://mcp.example.com/sse",
      "headers": { "Authorization": "Bearer ..." }
    }
  }
}
```

支持三种传输：`stdio`（默认）、`sse`、`http`。环境变量支持 `${VAR}` 展开。插件捆绑的 MCP servers 会自动合并。

启动时 DeepAI 会连接所有配置的服务器，调用 `tools/list`，把工具注册到 registry，并在启动报告中汇总状态。

详见 [`pkg/mcp/README.md`](pkg/mcp/README.md)。

---

## 会话与记忆

### 会话持久化

会话默认存储在 SQLite 数据库 `~/.deepai/deepai.db`（WAL 模式）。每次 REPL 运行自动创建/恢复会话。

- **恢复**：`deepai -r`（选择器）、`deepai -r <id>`、`deepai -c`（最近一次）
- **管理**：`deepai session list/show/rename/export/delete/prune/stats`
- **REPL 内**：`/sessions`、`/new`、`/undo`、`/clear`

可选配置 `database_url` 指向 Postgres，用于网关多用户场景。

### 项目记忆与扩展钩子

CLI 使用显式、Git 可审计的 `.deepai/MEMORY.md` 维护项目级持久知识（零后台 LLM 抽取开销）：

- **`/learn [message]`**：内置斜杠命令，将明确规则或当前会话中值得保留的构建/测试命令与经验沉淀到 `.deepai/MEMORY.md`。
- **`memory_file` 工具**：支持 `read` / `append` / `replace` / `write`，写入后在当前轮与后续子代理请求中通过尾部注入即时生效，不破坏系统提示前缀缓存。
- **Agent 记忆钩子**：`pkg/agent.AgentConfig` 暴露可选的 `MemoryInject` 与 `MemoryFlush` 回调，外部运行时（如独立仓库中的 `deepai-bot`）可按需接入 SQLite 长期记忆服务。

### 会话上下文

长会话发给主模型的不是整段记录。默认保留最近 10 个用户轮次；更早的轮次由一个便宜模型在后台合并成会话摘要。这 10 轮平时原样发送。估算超过上下文阈值时，发送前会裁短非当前轮的大块工具结果；当前轮仍放不下时，这一轮里较早的工具结果也会裁短，最近的一两组调用尽量保留。已保存的历史不动。大块工具输出写到 `~/.deepai/offload/`，提示词里只留短引用和尾部。`recall_output` 按 offset 分页读回，单次最多 64 KiB。

这和上面的长期记忆是两件事。细节见 [`docs/session-context.md`](docs/session-context.md)。

---

## 沙箱与安全

`pkg/sandbox` 为 bash 执行与文件操作提供隔离，按可用性降级：

1. **Landlock**（Linux 内核 5.13+）— 细粒度路径访问控制，无需外部依赖。
2. **bubblewrap**（`bwrap`）— 容器化隔离，需系统安装。
3. **direct** — 直接执行（无隔离，仅限可信环境）。

每个会话有独立的沙箱目录（`~/.deepai/sandbox/<session>/`）。bash 工具默认通过沙箱执行；`ExecDirect` 用于需要当前工作目录上下文的命令。

### Web 工具安全

`web_fetch` / `web_fetch_batch` 内置 SSRF 防护：
- DNS 解析时拒绝私有/回环/链路本地地址
- 拒绝云元数据地址（`169.254.169.254`）
- 重定向目标同样校验，阻止重定向到内网

---

## Token 效率

长会话的 token 成本是 agent 系统的核心挑战。DeepAI 提供可选的优化机制（默认关闭，需经 Phase 0 指标校准后启用）：

| 机制 | 说明 | 启用方式 |
|------|------|---------|
| **Phase 0 指标** | 每轮记录 provider token 数与各工具结果字节桶，输出为 JSONL | `token_metrics: "1"` 或 `DEEPAI_TOKEN_METRICS=1` |
| **T1 工具结果老化** | 历史工具结果按年龄压缩，age 以**用户轮次**计（上下文压力 >40% 时触发；当前请求内的工具结果永不压缩） | `token_aging: true` 或 `DEEPAI_TOKEN_AGING=1` |
| **T4 对话压缩** | 历史 AI 消息文本与 ToolCall 参数按年龄压缩 | 待校准（配置预留） |
| **上下文压缩** | 上下文窗口 75% 时自动压缩，保留最近 N 条 | 默认启用（需 `context_window > 0`） |

分层压缩的取舍与实测数据见 [`docs/context-compression-design.md`](docs/context-compression-design.md)。

---

## 常驻 Bot 服务

`cmd/deepai-bot` 是独立的可执行文件，把同一套 agent 运行时作为常驻后台服务运行，客户端（Web / GUI / App / IM 适配器）通过 HTTP、SSE、NDJSON 或 WebSocket 控制它：

```bash
make build-bot
./bin/deepai-bot start -w ~/code/proj   # 后台运行，打印 Web 控制台地址
./bin/deepai-bot status
./bin/deepai-bot stop
```

任务属于 bot 而非请求：客户端断开不会中断任务，重连后按 `seq` 续传事件；`ask_clarification` 会推送给客户端回答。bot 的会话和长期记忆存放在独立的 `~/.deepai/bot/bot.db`，与 CLI 的会话库互不相通。用法见 [`cmd/deepai-bot/README.md`](cmd/deepai-bot/README.md)，协议与设计见 [`docs/BOT_DESIGN.md`](docs/BOT_DESIGN.md)。

---

## API 代理（开发调试）

> 早前的 HTTP/SSE 网关服务（`pkg/gateway`）已移除（未接入主 CLI，无命令注册它）。

`cmd/proxy` 提供独立的 LLM API 反向代理，转发 OpenAI/Anthropic 请求并记录完整 JSONL 事件流，用于调试与性能分析：

```bash
go run ./cmd/proxy --openai-key sk-... --log-file /tmp/proxy.jsonl
```

---

## 项目结构

```
deepai/
├── cmd/
│   ├── deepai/              # 主 CLI 入口（REPL）
│   │   ├── main.go
│   │   └── help/            # 文档生成工具
│   ├── deepai-bot/          # 常驻 Bot 服务入口（serve/start/stop/status）
│   ├── proxy/               # LLM API 调试代理
│   └── mcp-example/         # MCP 服务器示例
├── pkg/
│   ├── agent/               # ReAct 引擎、子代理执行器、配置、老化、指标
│   ├── bot/                 # Bot 服务：会话编排、事件总线、HTTP/SSE/WS、Web 控制台
│   ├── chat/                # REPL TUI、会话、斜杠命令、渲染
│   ├── commands/            # cobra 命令（chat/setup/session/plugin/version）
│   ├── llm/                 # LLM 提供商抽象与实现（openai/anthropic）
│   ├── tools/               # 工具注册表、task 工具、present、git_auto_commit
│   │   └── builtin/         # 内置工具（bash/file/git/web/...）
│   ├── subagent/            # 子代理池、任务、事件、执行接口
│   ├── skill/               # 技能注册表、解析、渲染
│   ├── plugin/              # 原生 .so 插件加载（实验性）
│   ├── claudeplugin/        # Claude 插件发现与解析
│   ├── mcp/                 # MCP 客户端与配置加载
│   ├── models/              # 共享类型（Message/Session/Tool/...）
│   ├── sandbox/             # Landlock/bwrap/direct 沙箱
│   ├── clarification/       # ask_clarification 工具与交互
│   ├── checkpoint/          # Postgres 检查点（网关用）
│   ├── gateway/             # HTTP 网关服务
│   ├── proxy/               # API 代理实现
│   └── logs/                # 结构化日志（异步、fanout）
├── plugins/                 # 原生插件示例（echo/web_fetch/weather_rust）
├── docs/                    # 设计文档与规格说明
├── Makefile
├── go.mod
└── LICENSE
```

---

## 开发

### 构建

```bash
make build              # 构建 ./bin/deepai
make build-bot          # 构建 ./bin/deepai-bot
make build-proxy        # 构建 ./bin/proxy
make install            # 构建并安装到 ~/.local/bin
```

### 测试

```bash
make test               # 全部测试
go test ./pkg/agent/... # 单包测试
```

### 代码检查

```bash
make lint               # golangci-lint
```

### 调试

```bash
deepai -v               # 启用调试日志（写入 $TMPDIR/deepai-debug.log）
DEEPAI_TOKEN_METRICS=1 deepai   # 采集 token 指标
```

### 生成命令文档

```bash
go run ./cmd/deepai/help -d ./docs/cmd
```

---

## 文档

设计与规格文档位于 [`docs/`](docs/)：

| 文档 | 说明 | 状态 |
|------|------|------|
| [`MULTI_AGENT.md`](docs/MULTI_AGENT.md) | 子 agent 委派、内置角色 profile 一览 | 现状 |
| [`SUBAGENT_VISIBILITY_DESIGN.md`](docs/SUBAGENT_VISIBILITY_DESIGN.md) | 子代理进度块、任务模式、逐任务取消 | 已实现 |
| [`ADVERSARIAL_REVIEW_DESIGN.md`](docs/ADVERSARIAL_REVIEW_DESIGN.md) | 编辑后对抗式自审（`review_after_edit`） | 已实现 |
| [`LONG_TASK_LOOP_DESIGN.md`](docs/LONG_TASK_LOOP_DESIGN.md) | 长任务闭环 `/mission`：设计 → 评审 → 实施 → 评审 | 已实现 |
| [`REVIEW_EVAL_DESIGN.md`](docs/REVIEW_EVAL_DESIGN.md) | reviewer 的离线评测基线（检出率 / 假阳性率 / 成本） | 设计 |
| [`AGENT_CAPABILITY_DESIGN.md`](docs/AGENT_CAPABILITY_DESIGN.md) | 角色能力（M5）：可执行知识、产出契约、验证手段 | 设计 |
| [`SKILL_DESIGN.md`](docs/SKILL_DESIGN.md) | 技能系统设计 | 已实现 |
| [`BOT_DESIGN.md`](docs/BOT_DESIGN.md) | 常驻 Bot 服务 `deepai-bot`：架构、事件协议、REST/SSE/WS API、安全模型 | 已实现 |
| [`CLAUDE_PLUGIN_COMMANDS_GUIDE.md`](docs/CLAUDE_PLUGIN_COMMANDS_GUIDE.md) | Claude 风格 slash 命令的编写与安装 | 使用指南 |
| [`DOCX_TOOLS_DESIGN.md`](docs/DOCX_TOOLS_DESIGN.md) | `.docx` 读取 / 编辑 / 排版工具层 | 已实现 |
| [`REFINE_DESIGN.md`](docs/REFINE_DESIGN.md) | 记忆 refine：review gate、`/refine`、rollback | 已实现 |
| [`context-compression-design.md`](docs/context-compression-design.md) | 上下文分层压缩（迟滞阈值、分工具预算、源头防护） | 已实现 |
| [`PI_HARNESS_ADOPTION_DESIGN.md`](docs/PI_HARNESS_ADOPTION_DESIGN.md) | 吸纳 pi harness 优点的调研与设计 | 草案 |
| [`AUTONOMOUS_MULTI_AGENT.md`](docs/AUTONOMOUS_MULTI_AGENT.md) | 2026-06 的自治协同评估（§9 编排层已删除，见文首勘误） | 历史 |

---

## 许可证

[Apache License 2.0](LICENSE)

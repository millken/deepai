# cmd/deepai

`cmd/deepai` 是一个交互式命令行工具，提供完整的 AI 代理功能：

- 交互式提示符界面，支持多轮对话
- 集成工具系统（bash、文件操作、git、web、memory_file、session_search）
- 支持技能系统（skill system）扩展
- 支持从 DEEPAI.md 文件加载配置
- 支持调试日志记录
- 支持脚本化 provider（用于演示）和真实 LLM provider
- 支持基于 `.deepai/MEMORY.md` 的项目级持久记忆（`memory_file` 工具 + `/learn` 命令）

## 功能特性

### 1. 交互式对话
- 提供 `>` 提示符进行多轮对话
- 支持 `exit` 或 `quit` 命令退出
- 支持 Ctrl+D 结束会话

### 2. 工具系统
- **bash 工具**：执行 shell 命令
- **文件工具**：读取、写入、列出文件等操作
- **git 工具**：查看状态、提交变更
- **web 工具**：网页搜索、网页内容抓取
- **memory_file 工具**：读写项目级 `.deepai/MEMORY.md` 记忆文件（见下文）
- **澄清工具**：向用户请求澄清信息
- **任务工具**：启动子代理执行复杂任务

### 3. 技能系统
- 自动加载项目中的技能定义
- 支持动态注册技能工具
- 技能描述会添加到系统提示中

### 4. 项目记忆系统

CLI 通过项目目录下的 `.deepai/MEMORY.md` 提供显式、Git 可审计的持久记忆能力，自动通过尾部注入传给主 Agent 与子代理，且不破坏系统提示前缀缓存。

- **`/learn [message]`**：在 REPL 中记录明确的规范/命令，或不带参数从当前会话提炼可复用经验写入 `.deepai/MEMORY.md`。
- **`memory_file` 工具**：支持 `read`、`append`、`replace`（精准替换）、`write`（整文件重写，拒绝空白或意外截断），上限 64 KiB。
- **扩展钩子**：`pkg/agent.AgentConfig` 保留 `MemoryInject` / `MemoryFlush` 钩子，供外部运行时（如 `deepai-bot`）接入独立的跨会话记忆存储。

### 5. 配置系统
- 支持从 `~/.deepai/DEEPAI.md` 和 `./deepai/DEEPAI.md` 加载配置
- 支持环境变量配置（见下文）

### 6. 调试功能
- 支持异步写入调试日志
- 记录工具调用、结果、文本块和错误
- 可配置日志文件路径

## 配置

### 环境变量

| 变量 | 说明 | 默认值 |
|------|------|--------|
| `DEEPAI_PROVIDER` | LLM 提供者（openai / anthropic / siliconflow / openai-compat） | 无（脚本演示模式） |
| `DEEPAI_MODEL` | 模型名称 | demo-model |
| `DEEPAI_DATABASE_URL` | 记忆存储数据库连接串 | 空（禁用记忆） |
| `DEEPAI_CONTEXT_WINDOW` | 上下文窗口大小 | 0（不限制） |
| `DEEPAI_DEBUG_FILE` | 调试日志文件路径 | - |
| `DEEPAI_DEBUG` | 启用调试日志（默认输出到临时文件） | - |

### 记忆存储后端

| `DEEPAI_DATABASE_URL` 格式 | 存储后端 |
|------|------|
| `postgres://user:pass@host/db` | PostgreSQL |
| `sqlite:///path/to/file.db` | SQLite |
| 文件路径（`.db` / `.sqlite` 后缀） | SQLite |
| 不设置 | 禁用记忆系统 |

## 运行方式

### 基础运行（无记忆、演示模式）

```bash
go run ./cmd/deepai
```

### 启用记忆 + 真实 LLM

```bash
export DEEPAI_PROVIDER=openai
export OPENAI_API_KEY=your-api-key
export DEEPAI_MODEL=gpt-4o
export DEEPAI_DATABASE_URL=postgres://user:pass@localhost/deepai

go run ./cmd/deepai
```

### 启用调试日志

```bash
export DEEPAI_DEBUG_FILE=/tmp/deepai-debug.log
go run ./cmd/deepai

# 或使用默认临时文件
export DEEPAI_DEBUG=1
go run ./cmd/deepai
```

## 输出说明

运行后你会看到以下输出：

- `[tool call]`：工具调用信息，显示工具名称和 ID
- `[tool result]`：工具执行结果（超过 200 字符会截断显示）
- `[subagent]`：子代理任务事件
- `[error]`：错误信息
- `[usage]`：token 使用统计（输入、输出、总计）
- `[memory nudge]`：记忆审查触发（连续 10 轮未主动保存时）

## 交互示例

```
deepai interactive mode — type your prompt, Ctrl+D or 'exit' to quit

> 我叫 Alice，喜欢用 Go 写后端服务
[tool result] ...

> 帮我查看当前目录的文件
[tool call] bash(call-123)
[tool result] go.mod  main.go  ...
> 退出
bye.
```

下次启动时，Agent 会记住 "用户叫 Alice，喜欢 Go，做后端"。

## 配置文件示例

### DEEPAI.md 文件示例
```markdown
# 项目配置
- 项目名称：deepai-demo
- 开发语言：Go
- 主要功能：AI 代理系统

# 使用指南
1. 使用 bash 工具执行命令
2. 使用文件工具操作文件
3. 使用 memory 工具记住重要信息
```

### 环境变量配置
```bash
# .env 文件
DEEPAI_PROVIDER=openai
DEEPAI_MODEL=gpt-4o
OPENAI_API_KEY=sk-your-key
DEEPAI_DATABASE_URL=postgres://user:pass@localhost/deepai
DEEPAI_DEBUG_FILE=/tmp/deepai.log
```

## 相关文件

- [pkg/tools/builtin/memory_file.go](../pkg/tools/builtin/memory_file.go) — 项目记忆文件工具（`.deepai/MEMORY.md`）与尾部注入加载
- [pkg/chat/learn.go](../pkg/chat/learn.go) — `/learn` 内置斜杠命令
- [pkg/agent/react.go](../pkg/agent/react.go) — Agent 执行逻辑（`MemoryInject` / `MemoryFlush` 钩子与压缩前刷新）
- [pkg/tools/builtin/](../pkg/tools/builtin/) — 内置工具（`memory_file`、`bash`、文件、git 等）

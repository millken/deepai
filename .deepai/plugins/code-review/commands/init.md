---
description: Read-only scan to draft a <=25-line AGENTS.md project baseline (/code-review:init [focus-notes])
argument-hint: "[focus-notes]"
---
只读扫描本仓库（严禁修改文件），为 `AGENTS.md` 生成一段 **不超过 25 行** 的项目底图草稿并输出给用户确认（补充关注点：`$ARGUMENTS`）：
1. **并行采集**：构建配置（`Makefile`/`build.zig`/`go.mod` 等）、核心入口与共享状态/锁/对象池定义、以及最近 40 条修复提交（`git log -n 40 --oneline --grep="fix"`）。
2. **严禁输出**：目录树介绍、模块功能百科、通用编码规范（已有全局规则）。
3. **仅提炼 4 项硬约束**（每条一句话，指明关键类型或文件）：
   - **Build & Test**：精确的单包验证与竞态/合规测试命令
   - **Trust Boundary**：哪些入口接收不可信外部输入，内部契约假设了什么前置校验
   - **Concurrency & Lifecycle**：核心锁序红线、严禁跨 I/O 持有的锁、Arena/池/句柄所有权归属
   - **State & Protocol Invariants**：从代码断言和历史 fix 提交中提炼出的状态机/协议边界铁律
4. **防洗白隔离**：若某处现状疑似漏校验或无锁保护、无法确认是刻意设计还是存量隐患，单独列在草稿外的「待确认项」向用户提问，严禁直接写进不变量。

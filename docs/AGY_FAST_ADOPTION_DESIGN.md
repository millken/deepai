# agy-fast 优点吸纳设计(草案 v5)

> 状态:**待终审**,未合入。各项决策已逐轮评审,待评审问题清零;合入后按第五节分阶段实施。v1 → v2:`rg` 加速由部分采纳升为采纳项(F9);F1 `bash` 输出卫生经评审移入不采纳。v2 → v3:F3 定为扩展 `edit_file`,不新增工具(评审决定)。v3 → v4:F2 启动快照由采纳降为待定(评审质疑成立:收益未被测量)。v4 → v5:F9 `--no-ignore` 经评审确认,待评审问题清零。
> 调研对象:[INK-Q/agy-fast](https://github.com/INK-Q/agy-fast)(MIT,Google Antigravity 的本地 MCP 加速插件:TypeScript 零依赖,5 个合并工具 + 1 个 `SessionStart` 钩子 + 路由规则)。
> 参考资料:其 `README.zh-CN.md`、`docs/ANALYSIS_REPORT.zh-CN.md`(55 会话 / 8,446 轮轨迹分析)、`rules/AGENTS.md`、`src/tools/*.ts`、`src/utils/{output-filter,snapshot}.ts`。

## 一、背景与目标

agy-fast 与 deepai 是同类问题域的不同解法:它不改 agent 循环,而是在**工具粒度**上做合并——把 N 次串行的搜索、编辑、检查压成 1 次调用。其价值分两部分:**轨迹分析的结论**(慢在哪)和**据此设计的工具**(怎么解)。

本文只取**能在 deepai 现有架构上落地、且 deepai 确有差距**的部分,逐项给出采纳 / 部分采纳 / 不采纳决策与理由。目标不是复刻插件,而是补齐 deepai 在"减少模型轮次"与"工具返回体积"两个方向上的结构性开销。

## 二、agy-fast 的核心论点(调研摘要)

1. **每轮固定开销是主因**:每轮 TTFT 中位 `~6.1s`,占中位轮次约 79%;`68.1%` 的轮次输出 `<700` tokens。**减少轮次数的收益远大于提升解码速度**。
2. **细粒度工具放大轮次**:`52.5%` 的 `edit_file` 是同轮同文件拆分调用;`46.3%` 的 shell 调用是只读检索(`rg` 本地 2.1ms,走 shell 中位却 2.0s);约 52% 的轮次只调 1 个工具。
3. **串行审查乘数**:Antigravity 每次写/执行都触发远端安全审查(`~1.6s`)且最大并发为 1;N 次操作合并为 1 次即把延迟与审查次数压成 `1/N`。
4. **整文件读取撑爆上下文**:`read_file` 占工具返回体积的 `81.9%`;两轮间隔 `>60s` 使缓存失效率从 `1.4%` 升到 `15.9%`,`>600s` 达 `93.8%`。
5. **冷启动探索**:会话前 3 轮平均花 `49.2s` 看目录结构、git 状态和构建脚本。
6. **输出卫生**:全工具 `≤8.8 KB` 内联上限避免溢盘二次读取;通过的检查折叠成 1 行;失败日志头尾折叠保留首条根因与末尾汇总;清理 ANSI 与 `\r` 进度覆写。

其实测(自报数据,10 天轨迹):每 10 操作模型轮次 `-33.7%`,折算 Token `-31.5%`,子代理轮次 `-58.8%`,工具返回字节 `-39.7%`。

## 三、deepai 现状对照(关键论断均已对码核实)

| 维度 | agy-fast | deepai 现状 |
|---|---|---|
| 搜索批处理 | `batch_search`:1 次调用并发 ≤20 条 `text/regex/glob/fuzzy/git` 混合查询 | 无。`grep`、`glob` 均为单查询工具(`grep.go`、`file.go:259`);只读 git 走 `bash`。同轮多个只读调用可经 `ParallelSafe` 段并发(`react.go:1243`),但**每个调用仍是一份独立参数与一份独立工具结果** |
| 搜索后端 | 优先本地 `rg`(进程内一次探测并缓存,`rg --version` 2 秒超时),缺失或任何异常自动回退 Node 遍历;`--no-config` 隔离用户配置 | 纯 Go `filepath.WalkDir` 逐文件全量读入再正则(`grep.go:171-255`),无 `rg` 加速;支持 `include_hidden`、`glob` 过滤、`context` 行、虚拟路径展示与读门槛盖章 |
| 编辑范围 | `apply_edits`:≤50 个文件,单文件多 hunk | 仅单文件。`edit_file` 已有原子多 hunk(`edits[]`,`edit.go:62` → `edit_hunks.go:30`),但 `path` 是顶层参数,**跨文件必须多次调用** |
| 编辑保真 | 保留 CRLF/混合换行、UTF-8 BOM、文件权限、工作区内软链接;原子写;拒绝写 `.git` | 保留权限(`filePerm`)、换行容错**匹配**;但写路径为 `os.WriteFile`(非原子),无 CRLF/BOM/UTF-16 处理,无 `.git` 写保护 |
| 大文件导航 | `quick_outline`:1 次调用 ≤40 个文件的符号大纲(15 种格式) | `code_map` 已覆盖且更强(并行安全、预算受控、`include_content`),但语言集窄(10 种,`codemap.go:65`),无 HTML/Vue/Svelte/CSS/Markdown/JSON/YAML |
| 多区间读取 | `read_slices`:大纲 + 多文件多区间切片合一 | `read_file` 仅单文件 `start_line/end_line`;跨文件切片需多次调用 |
| 并发检查 | `run_checks`:≤12 条命令并发 + 头尾折叠 + ANSI 清理 | 无。`bash` 单命令;输出有 50 KB 上限与头 70% 尾 30% 截断(`bash.go:16,178`) |
| 编辑后校验 | `apply_edits` 内联 `verify`,编辑与校验一步完成 | 编辑与 `bash` 校验分离,至少多 1 轮 |
| 启动快照 | `SessionStart` 钩子一次注入 ≤1.5 KB 的 git/目录/构建脚本快照 | 无。但目录结构可由一次 `code_map`、git 状态可由一次 `bash` 在同一轮并行取得,本身就是 1 轮(见 F2 待定说明) |
| 输出折叠 | 通过项 1 行摘要;失败去噪声行 + 头尾折叠 | 无。已有 50 KB 上限 + 头尾截断,超过 24 KB 即 offload(引用 + 末 15 行预览),完整输出经 `recall_output` 取回 |

## 四、采纳决策

### 采纳(构成第五节的实施阶段)

| # | 项 | 理由 |
|---|---|---|
| F3 | **跨文件原子编辑**:扩展 `edit_file`,增加 `files[]` 多文件形态,**不新增工具**(评审决定) | deepai 已有单文件原子多 hunk、读门槛(read tracker)、行窗口与纠偏提示,缺的只是"多文件一次调用";在其上加一层即可全部复用。 |
| F4 | **编辑保真**:CRLF/BOM/权限/软链接保留、临时文件 + rename 原子写、`.git` 写保护 | `apply_edits` 的亮点不只是合并,还有**无损**;deepai 当前非原子写有截断文件风险。 |
| F5 | **编辑后内联校验**(`verify`) | 直接消灭"编辑 → bash 校验"的固定一轮往返。 |
| F6 | **批量只读检索**:1 次调用并发执行多条 `text/regex/glob/fuzzy/git 只读` 查询 | 对应 `batch_search`。合并后可做统一输出预算,避免单个大结果挤占上下文。 |
| F7 | **并发检查执行器**:≤N 条独立命令并发 + 每条超时 + 共享预算 | 对应 `run_checks`。`go vet` + `go test` + `lint` 类检查合并省轮次,共享预算避免一条卡死拖住整批。 |
| F8 | **多文件多区间切片** + 语言覆盖扩展(CSS/HTML/Vue/Markdown/JSON/YAML) | 对应 `read_slices`/`quick_outline`;新工具做薄层,复用 `code_map` 的 `extractSymbols` 与 `read_file` 的行切片。语言扩展同时惠及 `code_map`。 |
| F9 | **搜索走 `rg`(有则启用,没有不影响)**:`grep` 与 F6 `batch_search` 的文本/正则查询优先交给本地 `rg`,不可用或任何异常时无感回退现有 Go 遍历 | 大仓库逐文件全量读取是 `grep` 的主要耗时;`rg` 并行 + 预过滤。纯增量:两后端结果与输出格式逐条一致,模型无感知(默认不认 `.gitignore`,见 F9 细节)。 |

### 部分采纳

- **默认忽略目录对齐**:首期把 `globSkipDir`(`file.go:251`)与 `codeMapFoldDirs`(`codemap.go:45`)合并为一份数据,并补 `.cache/.turbo/coverage/.venv/.tox/*_cache/.gradle/.idea`(与 F9 的 rg 路径保持同一份忽略清单)。
- **多模态规则**(`>150k` 上下文时把看图委派子代理):其数据指向真实开销,但 deepai 的压缩策略不同,记为观察项,待 `/context` 透明化(PI 吸纳 A5)落地后用自家数据验证。
- **路由规则**:采纳"何时用哪个工具"的路由表(如"≥2 条查询用 `batch_search`;1–2 个 ≤800 行文件仍用 `read_file`"),经 `promptbuild.go` 已有的按工具条件注入;**不**采纳内联完整 schema(避免与 `InputSchema` 双份维护)。

### 不采纳(记录理由,避免反复)

| 项 | 理由 |
|---|---|
| 独立 MCP 进程 / 安装器 / 后台更新器 / 宿主兼容层 | 那是 Antigravity 的分发形态与审查规避产物。deepai 工具是进程内 Go handler,无远端审查可省、无 Node 依赖,该问题域不存在 |
| CLI 直调模式 / Swarm worker 简报 | deepai 子代理共享同一注册表与沙箱,不存在"不挂载 MCP"的 worker |
| 输出溢写文件(spill) | 已有等价机制:offload(`toolexec.go:92`,阈值 24 KB)+ `recall_output` 分页 |
| 工具集收敛为 5 个急加载工具 | 收敛/重命名内置工具是破坏性变更;常驻 schema token 已由 `tool_search` 懒加载控制 |
| schema 范围约束剔除(`schema-compat`) | 面向严格 JSON Schema 子集宿主,deepai 不是 |
| 全局常驻 `~6 KB` 路由规则 | agy-fast 的工具是外部 MCP 工具,需规则补描述;deepai 新工具是原生工具,路由信息放工具描述 + 条件注入即可 |
| `bash` 输出卫生(F1,去 ANSI/`\r`、噪声行过滤、预算内头尾折叠、通过项折叠) | 评审决定忽略。deepai 已有两层闸门:`bash` 50 KB 上限 + 头 70%/尾 30% 截断(`bash.go:16,178`),超过 24 KB 即 offload,上下文里只留引用 + 末 15 行预览(`toolexec.go:92,174`),完整输出经 `recall_output` 按需取回。TUI 本身也只显示部分,展示侧无诉求;头尾折叠保住的"首条根因"可由 `recall_output` 分页补回。省下的是 token,不省轮次,不属于本文目标。 |

### 待定(证据不足,不进入实施阶段)

| # | 项 | 为什么待定 |
|---|---|---|
| F2 | 会话启动工作区快照 | 评审质疑成立:收益未被测量,且与 deepai 已有能力重叠。见下 |

**F2 的证据缺口(已对码核实)**

- **收益只有预期,没有实测。** "会话前 3 轮平均 49.2 秒"是基线描述;"降低 40%~65%"出现在 `ANALYSIS_REPORT.zh-CN.md` 的**"预期改进方向"表**,不在实测表里。其实测表(README 每 10 操作轮次、Token、缓存命中率等)没有任何启动相关指标;`benchmark-core.ts` 里也没有"前 N 轮"这类指标,只统计会话里**是否出现**过快照(`sessionHasStartupSnapshot`),不度量它省了什么。也就是说 agy-fast 自己也没有证明这项的收益。
- **deepai 已有等价能力。** 目录结构靠一次 `code_map`(`depth=tree`,默认跳过构建/供应商目录,预算受控);git 状态靠一次 `bash`。两者都可以在同一轮并行(`code_map` 与 `grep`/`glob` 同为 `ParallelSafe`),本身就是 1 轮。快照能省的只是"模型没想到要先调 `code_map`"的情况。
- **成本是确定的。** ≤1.5 KB 常驻每个会话的全部轮次(按其自述每轮约 300 折算 token);内容在会话开始后很快过时(未提交修改列表、分支),过时信息反而可能误导。

**注入哪些内容、大小是否可控(直接回答评审问题)**

| 内容 | 是否可控 | 说明 |
|---|---|---|
| 分支名、最近 3 条提交 | 可控,约 150–250 B | `git status --porcelain --branch` + `git log -3 --format='%h %s'` |
| 未提交修改列表 | **不可控,靠截断** | 脏文件多时溢出;agy-fast 的做法是超预算时 git 段只留剩余预算的 48% 并截断,被截掉的恰好是最需要知道的 |
| 两层目录树 | **不可控,靠截断** | 顶层最多 20 项、每目录最多 8 个子项;大仓库会截 |
| 构建脚本清单 | 部分可控,最多 6 条 | 需解析 `package.json`/`Makefile`/`go.mod`/`Cargo.toml` 等,1 层子目录内最多探 8 个目录 |

总量硬上限 1,500 字节,按"项目 → git → 目录树"的顺序分配预算,目录树最后拿剩余。所以**大小可控,内容完整度不可控**。

**若要做,可验证的最小形态**:只注入分支 + 最近 3 条提交(约 200 B,内容完全可控),先在 deepai 自己的轨迹上度量"开场前 3 轮里有多少是纯定向探索"(`TurnMetrics` 只记 token,需要在 `FileMetricsSink` 里加每轮工具名序列才能看到)。没有这份数据之前不实施。

## 五、分阶段实施方案

### Phase 1 — `rg` 加速(F9)

无 schema 变更,先行。Phase 3 的批量检索依赖 F9 的检索内核。

**F9 细节**
- 新增 `pkg/tools/builtin/ripgrep.go`:`rgAvailable()` 进程内探测一次并缓存(`exec.LookPath` + `rg --version`,2 秒超时),失败即永久回退;可用路径经 `DEEPAI_RG_PATH` 覆盖。**不经 sandbox**:`grep` 本就是进程内直接读文件的只读工具,`rg` 同权;这也绕开 bwrap 只绑定 `/usr`、Landlock 只放行 `/usr` 系路径导致 Homebrew(`/opt/homebrew`)与 `~/.cargo` 安装的 `rg` 不可达的问题。
- `grep` 的目录搜索改为:可用 `rg` 时走 `rg --json --no-config --no-messages --max-filesize 2M --crlf`,解析 `match` 事件为既有 `grepMatch{File, Line, Content}`;`context` 行仍由现有 `renderMatchesWithContext` 渲染。输出格式、`Data` 字段、读门槛盖章、虚拟路径展示、`max_results` 封顶提示全部不变。
- **语义对齐(两后端结果一致的硬约束)**:`--no-ignore`(**评审确认**:不认 `.gitignore`,保持纯增量;deepai 的 Go 遍历不认 `.gitignore`,rg 默认认,已实测会漏掉被忽略文件)与 `--hidden` 由 `include_hidden` 决定(现行为:默认跳过隐藏目录与点文件);显式过滤 `isBinaryExt`/`type` 扩展名与 `glob` 文件名模式,保持与 Go 后端逐条等价。
- **正则方言差异**:`grep` 用 Go RE2 编译校验,`rg` 是 Rust regex;`(?i)` 等 perl 标志实测兼容。为守住一致,保留 Go 编译作前置校验,仅当 `regexp` 与 Rust 方言都接受的语法才走 rg;含 RE2 不支持的特性(回溯引用、环视)或 rg 以 `--engine pcre2` 才能跑的查询,直接回退 Go 后端报错。
- 回退触发:探测失败、spawn 错误、超时、输出超上限、解析失败——任何一种都整条查询回退 Go 遍历,对模型完全透明。
- 测试:同一 fixture 分别以 rg 后端与强制 Go 后端跑,断言结果逐条一致(等价于 agy-fast 的 `forceNodeFallback` 对照测试,`test/batch-search.test.ts:262`)。
- **glob 不走 rg**:现 `glob` 仅对 `**` 模式做 WalkDir,单层模式走 `filepath.Glob`/`ReadDir`,已是毫秒级,收益不值一次进程启动(~2ms 起,加上解析开销),保持现状。

### Phase 2 — 跨文件原子编辑(F3 + F4 + F5)

**F3 细节(扩展 `edit_file`,不新增工具)**
- 形态:`files: [{path, edits}]`,每项的 `edits` 与现有单文件多 hunk 完全同构;`files` 与顶层 `path` 互斥,两者都没有则报错。不引入 `create`/`overwrite`/`dryRun`——新建文件仍用 `write_file`。
- **`required` 必须从 `["path"]` 改为可省略**:`validateArgs` 在 handler 之前跑(`registry.go:462`),不改则多文件调用到不了 handler。
- 复用方式:把 `editByHunks` 的主体抽成"对给定内容解析并应用 hunk"的纯函数(解析、行窗口、`locateOldString`、重叠检测、拼接),单文件与多文件两个入口共用,错误前缀由调用方加(现 `edits[%d]:` / 多文件 `files[%d].edits[%d]:`)。
- 全部文件先在内存里解析成功,再统一落盘;任一文件失配则零写入,沿用 `nearestMissHint` 与窗口外命中提示。
- **读门槛**:每个文件单独过 `ReadTracker.CheckEdit`,报错点名是哪个文件没读或已变。

**F3 需要同步改的三处消费者(均已对码核实,漏改会让 review gate 漏报或 TUI 不显示 diff)**

| 位置 | 现状 | 需改为 |
|---|---|---|
| `recordEditedFile`(`session_carry.go:318`) | 只读顶层 `args["path"]` | 多文件形态下遍历 `files[]`,逐个记录,否则 review gate 看不到这些改动 |
| `renderToolDiff`(`tooldisplay.go:28`) | 只认 `args["edits"]` 与顶层 `path` | 多文件按文件各渲染一组 hunk diff;`Data` 需带每个文件的路径 |
| `run_code` 的 `editedPaths` / `writeItemText`(`runcode/journal.go:138`、`output.go:194`) | 只读顶层 `path` | 脚本内调 `edit_file` 走多文件形态时同样要能列出路径 |

`breaker.go` 的 `extractPathFromArgs` 取不到路径时只是不按路径去重,行为可接受,不改。

**F4 细节**
- 写路径统一改为:同目录临时文件 + `os.Rename`,写前保留原文件 mode、BOM、换行风格,软链接解析到目标;拒绝 `.git` 内部路径。`write_file` 同步受益。

**F5 细节**
- 可选 `verify`(单条命令,复用 `sandbox.ExecDirect`;输出走与 `bash` 相同的 50 KB 上限与 offload 路径)。

### Phase 3 — 批量只读检索(F6)

- 新工具 `batch_search`,`ParallelSafe: true`;每条查询复用 F9 抽出的检索内核(rg 优先 / Go 回退),不改 `grep`/`glob` 对外契约。
- 支持 `text/regex/glob/fuzzy/git`;git 走只读子命令白名单 + 参数校验。
- 输出按查询分节,各查询先按自身 `max_results` 封顶,再在总预算内做水填充分配(参考 `output-filter.ts:314 computeWaterFillBudgets` 的做法)。此预算是该工具自身的契约(与 `grep` 的 50 条、`code_map` 的内容预算同类),不依赖 F1。
- 默认忽略目录合并(见"部分采纳")。

### Phase 4 — 并发检查与多区间切片(F7 + F8)

- 新工具 `run_checks`:errgroup + 信号量并发,每条超时,共享总预算。非 `ParallelSafe`(有副作用)。每条命令的输出沿用 `bash` 现有上限与截断规则,不另做折叠。
- 新工具 `read_slices`:`ParallelSafe: true`,`outlines`(复用 `extractSymbols`)+ `slices`(多文件多区间,总字节预算)。
- `extToLang` 扩展语言表,`code_map` 同步受益。

## 六、验证方法

- 每阶段前后用同一组任务做 A/B,指标取自现有 `TurnMetrics` / `FileMetricsSink`(`pkg/agent/metrics.go`):每任务模型轮次、工具调用数、工具返回字节占比(`ContextBytes.ToolFraction`)、未命中缓存的输入 token。
- 单测:跨文件编辑的"任一失配零写入";`required` 放开 `path` 后,既无 `path` 也无 `files` 仍报错;读门槛逐文件生效;CRLF/BOM/权限/软链接 round-trip;`.git` 拒写;`run_checks` 的超时与共享预算;`batch_search` 的 git 白名单拒绝;`grep` 的 rg 后端与 Go 后端在同一 fixture 上结果逐条一致,探测失败/spawn 错误/超时/坏输出四种路径均回退。
- 轮次与 token 的收益需要真实轨迹验证,本文只承诺方向,不照搬 agy-fast 的百分比。


# agy-fast 优点吸纳设计(草案 v8)

> 状态:**待终审**,未合入。各项决策已逐轮评审,待评审问题清零;合入后按第五节分阶段实施。v1 → v2:`rg` 加速由部分采纳升为采纳项(F9);F1 `bash` 输出卫生经评审移入不采纳。v2 → v3:F3 定为扩展 `edit_file`,不新增工具(评审决定;**v7 起已被下一句取代**)。v3 → v4:F2 启动快照由采纳降为待定(评审质疑成立:收益未被测量)。v4 → v5:F9 `--no-ignore` 经评审确认,待评审问题清零。v5 → v6(回应 PR #84 评审):F9 目标由"两后端逐条一致"修正为"对外契约不变"(实测 10 处差异,撤回 `--max-filesize 2M` 与 `--crlf`),补齐安全前提;不加 `--no-unicode`(它会让 Go 合法的 `\p…` 查询报错);F3 补重复路径校验与 `aging.go`;F4 补软链接与 `.git` 细节;F2 勘误。v6 → v7(评审决定收窄范围):只做现有工具的内部增强,**不新增任何工具、不改任何工具 schema**。采纳项缩为 F9(rg 加速)、F4(编辑保真)、忽略目录合并、`code_map` 语言扩展(**其中语言扩展自 v8 起移出**);F3/F5/F7/F8 移出不采纳,F6 因与 `run_code` 重叠移出不采纳。v7 → v8(评审决定):`code_map` 语言扩展也不做,采纳项只剩 F9、F4、忽略目录合并。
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
| 搜索批处理 | `batch_search`:1 次调用并发 ≤20 条 `text/regex/glob/fuzzy/git` 混合查询 | 无同名工具,但 `run_code` 已等价覆盖:脚本内 `Promise.all` 并发调用 `grep`/`glob`/`code_map`(`schedule.go:88-106`,默认并发 10),系统提示已在引导(`promptbuild.go:237`)。只读 git 仍只能走 `bash`,且在脚本里串行执行 |
| 搜索后端 | 优先本地 `rg`(进程内一次探测并缓存,`rg --version` 2 秒超时),缺失或任何异常自动回退 Node 遍历;`--no-config` 隔离用户配置 | 纯 Go `filepath.WalkDir` 逐文件全量读入再正则(`grep.go:171-255`),无 `rg` 加速;支持 `include_hidden`、`glob` 过滤、`context` 行、虚拟路径展示与读门槛盖章 |
| 编辑范围 | `apply_edits`:≤50 个文件,单文件多 hunk | 仅单文件。`edit_file` 已有原子多 hunk(`edits[]`,`edit.go:62` → `edit_hunks.go:30`),但 `path` 是顶层参数,**跨文件必须多次调用**;脚本内多次调用 `edit_file` 可合并到 1 轮,但文件之间不是原子的 |
| 编辑保真 | 保留 CRLF/混合换行、UTF-8 BOM、文件权限、工作区内软链接;原子写;拒绝写 `.git` | 保留权限(`filePerm`);`edit_file` 会把 `new_string` 的换行转换成文件原有风格(`edit.go:521-525`)。但三处写路径均为 `os.WriteFile`(非原子,`edit.go:132`、`edit_hunks.go:133`、`file.go:198`),无 BOM 处理,直接写软链接路径不保真,无 `.git` 写保护 |
| 大文件导航 | `quick_outline`:1 次调用 ≤40 个文件的符号大纲(15 种格式) | `code_map` 已覆盖且更强(并行安全、预算受控、`include_content`),但语言集窄(10 种,`codemap.go:65`),无 HTML/Vue/Svelte/CSS/Markdown/JSON/YAML。此差距经评审决定不补(见"不采纳") |
| 多区间读取 | `read_slices`:大纲 + 多文件多区间切片合一 | `read_file` 仅单文件 `start_line/end_line`;跨文件切片需多次调用。脚本内可用 `Promise.all` 并发读多个区间(`read_file` 为 `ParallelSafe`,`file.go:467`),合并到 1 轮 |
| 并发检查 | `run_checks`:≤12 条命令并发 + 头尾折叠 + ANSI 清理 | 无。`bash` 单命令;输出有 50 KB 上限与头 70% 尾 30% 截断(`bash.go:16,178`) |
| 编辑后校验 | `apply_edits` 内联 `verify`,编辑与校验一步完成 | 编辑与 `bash` 校验分离,至少多 1 轮 |
| 启动快照 | `SessionStart` 钩子一次注入 ≤1.5 KB 的 git/目录/构建脚本快照 | 无。但目录结构可由一次 `code_map`、git 状态可由一次 `bash` 在同一轮并行取得,本身就是 1 轮(见 F2 待定说明) |
| 输出折叠 | 通过项 1 行摘要;失败去噪声行 + 头尾折叠 | 无。已有 50 KB 上限 + 头尾截断,超过 24 KB 即 offload(引用 + 末 15 行预览),完整输出经 `recall_output` 取回 |

## 四、采纳决策

### 采纳(构成第五节的实施阶段)

| # | 项 | 理由 |
|---|---|---|
| F9 | **搜索走 `rg`(有则启用,没有不影响)**:`grep` 的目录搜索优先交给本地 `rg`,不可用或任何异常时无感回退现有 Go 遍历 | 大仓库逐文件全量读取是 `grep` 的主要耗时;`rg` 并行 + 预过滤。纯增量:对外契约不变(参数语义、返回结构、同次调用内稳定),有/无 `rg` 只影响耗时与边角命中差异(默认不认 `.gitignore`,见 F9 细则)。 |
| F4 | **编辑保真**:临时文件 + rename 原子写、软链接保真、BOM 保留、`.git` 写保护 | deepai 当前三处写路径均非原子,有截断文件风险;软链接与 BOM 目前完全不处理。`write_file` 与 `edit_file` 同步受益,不改任何参数。 |
| — | **忽略目录合并**:`globSkipDir`(`file.go:251`)与 `codeMapFoldDirs`(`codemap.go:45`)合并为一份数据,并补齐常见构建/缓存目录 | 两份清单已经漂移(`grep`/`glob` 跳 7 个目录,`code_map` 跳 15 个),同一仓库不同工具看到的结构不一样。合并后 F9 的 rg 路径与三个 Go 遍历共用同一份清单。 |

三项都是**现有工具的内部增强**:不新增工具、不改任何工具的 `InputSchema`、不改任何工具的 `Description`。模型可见的行为差异只有两处:`.git` 内文件拒写(以前可写,属于收紧)、`grep` 在装了 `rg` 的机器上更快。

### 部分采纳

- **多模态规则**(`>150k` 上下文时把看图委派子代理):其数据指向真实开销,但 deepai 的压缩策略不同,记为观察项,待 `/context` 透明化(PI 吸纳 A5)落地后用自家数据验证。

### 不采纳(记录理由,避免反复)

| 项 | 理由 |
|---|---|
| 批量只读检索(F6,对应 `batch_search`) | **与 `run_code` 重叠**。多条 `grep`/`glob` 并发合一轮,`run_code` 的 `Promise.all` 已经做到(`schedule.go:88-106`),而且能在查询之间写逻辑(先 grep 再按行读、过滤噪声)。`batch_search` 只剩只读 git 与模糊路径两项独有,都很薄;只读 git 在 `run_code` 里可调 `bash` 但因非并行安全而串行,这是一个独立的小缺口,不借 `batch_search` 的名字来做。agy-fast 这项收益的前提是宿主没有 `run_code` |
| 跨文件原子编辑(F3)、内联校验(F5) | 评审决定收窄范围,不改 `edit_file` 的 schema。`files[]` 必须放开顶层 `required: ["path"]`,属于 schema 变更;四处消费者(`session_carry.go:318`、`tooldisplay.go:28`、`runcode/journal.go:138`、`output.go:194`)与 `aging.go:26` 的预算都要跟着改。脚本内多次调用 `edit_file` 已能把跨文件编辑压到 1 轮,只是文件之间不原子 |
| 独立 MCP 进程 / 安装器 / 后台更新器 / 宿主兼容层 | 那是 Antigravity 的分发形态与审查规避产物。deepai 工具是进程内 Go handler,无远端审查可省、无 Node 依赖,该问题域不存在 |
| CLI 直调模式 / Swarm worker 简报 | deepai 子代理共享同一注册表与沙箱,不存在"不挂载 MCP"的 worker |
| 输出溢写文件(spill) | 已有等价机制:offload(`toolexec.go:92`,阈值 24 KB)+ `recall_output` 分页 |
| 工具集收敛为 5 个急加载工具 | 收敛/重命名内置工具是破坏性变更;常驻 schema token 已由 `tool_search` 懒加载控制 |
| schema 范围约束剔除(`schema-compat`) | 面向严格 JSON Schema 子集宿主,deepai 不是 |
| 全局常驻 `~6 KB` 路由规则 | agy-fast 的工具是外部 MCP 工具,需规则补描述;deepai 新工具是原生工具,路由信息放工具描述 + 条件注入即可 |
| 按工具条件注入的路由规则 | 原本只为引导模型何时用 `batch_search`。`batch_search` 不采纳后,剩余三项都不改变模型该选哪个工具:该用 `grep` 还是 `code_map` 的判断不变。没有新的路由需要教 |
| `bash` 输出卫生(F1,去 ANSI/`\r`、噪声行过滤、预算内头尾折叠、通过项折叠) | 评审决定忽略。deepai 已有两层闸门:`bash` 50 KB 上限 + 头 70%/尾 30% 截断(`bash.go:16,178`),超过 24 KB 即 offload,上下文里只留引用 + 末 15 行预览(`toolexec.go:92,174`),完整输出经 `recall_output` 按需取回。TUI 本身也只显示部分,展示侧无诉求;头尾折叠保住的"首条根因"可由 `recall_output` 分页补回。省下的是 token,不省轮次,不属于本文目标。 |
| 并发检查执行器(F7,对应 `run_checks`) | 评审决定收窄范围,不新增工具。多条命令并发跑,用 `run_code` 做不到(`bash` 非并行安全,脚本里串行),这是真实缺口,但需要新工具;留待以后单独立项 |
| 多文件多区间切片(F8,对应 `read_slices`) | 评审决定收窄范围,不新增工具。多文件多区间读取可由 `run_code` 脚本化(`read_file` 为 `ParallelSafe`,`file.go:467`);其语言覆盖扩展的部分也不做(见下行) |
| `code_map` 语言扩展(对应 `quick_outline` 的格式覆盖) | 评审决定不做。会挤占 `code_map` 的文件列表:`extToLang` 同时决定文件是否进树(`codemap.go:230`、`codemap.go:394`),`walkCodeMap` 按遍历顺序先到先得地填满 `max_files`(`codemap.go:402`,默认 100),新增的文件会把源码挤出列表,且挤出哪些取决于遍历顺序。用本仓库量过:整仓非 Go 文件 55 个,其中 27 个在 `docs/`、16 个在 `.deepai/`;`path=pkg` 下 `.go` 有 148 个,新增类型 7 个。JSON/YAML 没有声明,进了树也只是占位。真要补,前提是先让 `code_map` 只列有符号的文件 |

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

**若要做,可验证的最小形态**:只注入分支 + 最近 3 条提交(约 200 B,内容完全可控),先在 deepai 自己的轨迹上度量"开场前 3 轮里有多少是纯定向探索"。**无需改 sink**(评审勘误):`ToolResultMetric` 已记录 `Turn` 与 `ToolName`(`metrics.go:58-60`),从现有 `FileMetricsSink` 输出里按 `turn <= 3` 聚合即可。该 sink 需经环境变量开启(`config_env.go:155`),默认不写。没有这份数据之前不实施。

## 五、分阶段实施方案

三项均为现有工具的内部增强,互不依赖,可各自独立提 PR。按风险从低到高排序,分两个 Phase:F9 单独一个;忽略目录合并与 F4 同属 Phase 2,前者的清单是 F9 的 rg 路径要用的,放在一起便于对照。

### Phase 1 — `rg` 加速(F9)

无 schema 变更,先行。

**F9 细节**

**调用方式与安全前提(评审意见,已采纳并写死)**
- 必须直调 `exec.CommandContext`,**不经 shell**。
- 必须传 `--no-config`:`RIPGREP_CONFIG_PATH` 指向的配置文件里可以写 `--pre`,从而触发任意命令执行。探测用的 `rg --version` 同样带上。实测 `--pre` 的两个细节:必须写成 `--pre=<绝对路径>`(`--pre=touch X` 会被 rg 直接拒绝,hook 根本不跑);`--pre` 是**预处理器**而非旁路钩子,rg 搜索的是 hook 的 stdout。另:`rg --version` 不触发 `--pre`,所以"探测带了 `--no-config`"只能用假 rg 记录参数来验证。
- pattern 一律经 `-e <pattern>` 传入,路径放在 `--` 之后。实测:不带 `-e` 时,pattern `--pre=/usr/bin/true` 会被 rg 解析成**命令行开关**(命中文件数从 7 变成 0);带上 `-e` 后只是字面量(无命中,exit 1)。模型给出的 pattern 完全可能是这个形态。
- **不经 sandbox**:`grep` 本就是进程内直接读文件的只读工具,`rg` 同权;bwrap(`bwrap.go:31`)与 Landlock(`landlock.go:88`)只放行 `/usr`、`/bin`、`/lib`、`/lib64`、`/etc`,经 sandbox 会够不着 Homebrew(`/opt/homebrew`)与 `~/.cargo` 安装的 `rg`。
- 新增 `pkg/tools/builtin/ripgrep.go`:`rgAvailable()` 进程内探测一次并缓存(`exec.LookPath` + `rg --version --no-config`,2 秒超时),失败即永久回退;可用路径经 `DEEPAI_RG_PATH` 覆盖。覆盖路径必须是绝对路径,相对路径直接拒绝,且覆盖失败**不回落到 PATH**。探测不用 `cmd.Output()`:它读到 EOF 为止,会留下孙进程的包装脚本能让 2 秒的探测拖到 30 秒(实测),改为单次有界读取。

**目标修正:不要求两后端逐条一致,只保证对外契约不变**

评审意见要求"同一 fixture 两后端逐条一致"。实测后结论是:**做不到,也不该作为目标**。两后端的差异不止评审列出的 3 处,下面逐项给出实测证据(rg 15.1.0,macOS),并说明各自的处置。

| # | 差异 | 实测证据 | 处置 |
|---|---|---|---|
| 1 | **输出顺序** | rg 多线程,3 次运行顺序相同但与 `WalkDir` 的字典序不同(`./a/z.txt ./a.b ./b.txt` 对 `./a.b ./a/z.txt ./b.txt`);`--sort path` 可对齐,但 rg 自述排序会**放弃并行**,8.7 GB 模块缓存上实测 8.9s → 37.1s | 不加 `--sort`。内存中按路径再按行号排序,保住并行。**这个顺序不等于 `WalkDir` 的顺序,也无法靠排序对齐**:`WalkDir` 先走完一个目录的整棵子树再回到同级文件,所以 `a/b/x` 排在 `a.txt` 前;按路径字符串排序则 `a.txt` 在前(`.` 的字节值小于 `/`)。两者都在契约内 |
| 2 | **`max_results` 截断子集** | 排序只对已取回的命中生效,rg 取到第 50 条就停,截出的子集仍可能不同 | 截断时只保证**总数封顶**与"已截断"提示,不保证子集相同 |
| 3 | **默认跳过目录** | `--no-ignore` 下 rg 不再跳过 `node_modules` 等(命中 2 个);加 `-g '!node_modules/'` 后为 0,且**任意深度都生效**,不影响 `--hidden` 对隐藏文件的搜索 | 按合并后的忽略目录清单(见 Phase 2)逐个传 `-g '!<dir>/'`,与 `include_hidden` 联动 |
| 4 | **`.git` 不会自动排除** | `--no-ignore --hidden` 下 rg 会搜进 `.git/`(`./.git/probe.txt` 命中) | 恒传 `-g '!.git/'`,即使 `include_hidden=true`。`include_hidden=true` 时 Go 后端本来就会进 `.git`,加了 `rg` 之后行为变严。可接受:`.git` 里没有源码 |
| 5 | **显式路径不受过滤影响** | 显式传入的隐藏文件、`.git` 内文件、隐藏目录都会被搜;显式根目录位于被排除目录下时也照常搜(与 Go 后端行为一致) | 不处理,与 Go 后端一致 |
| 6 | **`--max-filesize` 对显式文件无效** | 2.5 MB 的 `big.txt` 作为目录遍历命中时被跳过,显式传入时照常命中 | **撤回 `--max-filesize 2M`**。评审建议 Go 后端同步加 2 MB 上限以对齐,但两后端都加会**减少现有 `grep` 的命中**,属于行为变更。保留 Go 后端现状 |
| 7 | **二进制文件判定** | **目录遍历**:rg 默认模式整体跳过含 NUL 的文件(实测只有 `plain.txt` 有 `begin` 事件);Go 后端只嗅前 8000 字节,NUL 在 9000 处的文件照常搜索。**显式传文件**:两侧都不做二进制检查、都会搜(`grep.go:79` 直接调 `searchFile`)。rg 在 `pre\n\0\nhit\n` 上报出 NUL **之后**的 `hit`(第 4 行) | 不对齐。目录遍历下 rg 比 Go 后端更保守,显式文件下多报的那条真实存在于文件中 |
| 8 | **`--crlf` 改变 `$` 语义** | `foo$` 对 `foo\r\n`:不加 `--crlf` 不命中,加了命中;Go RE2 中 `$` 只匹配 `\n` 之前 | **撤回 `--crlf`**。不加时与 Go 后端一致。命中行文本两侧**都**带尾部 `\r`(Go 后端按 `\n` 切行,实测 `Content` 为 `"foo\r"`),保持原样,不做 `TrimSuffix` |
| 9 | **Unicode 字符类** | Go RE2 的 `\w`、`\b` 只认 ASCII,`(?i)` 做 Unicode 折叠。rg 默认全 Unicode(`\w+` 命中"中")。`--no-unicode` 下 `\w`、`\b` 与 Go 一致,但 **`\pN`、`\PL`、`\p{Han}` 会直接报正则错误**(exit 2,Go 接受并能匹配"中"),`(?i)` 对非 ASCII 也不折叠(`(?i)é` 不命中 `É`,Go 命中) | **不加 `--no-unicode`**,用 rg 默认。理由见下方"已知残差" |
| 10 | **正则方言** | 两侧互有对方拒绝的语法,且**都接受**的语法也可能语义不同。实测:Go 拒绝 `a**`,rg 拒绝 `\Q…\E`;`[a-z&&[^aeiou]]+` 两侧都接受,但对 `b`:Go 不命中(字面的 `&` 与 `^`),rg 命中(交集运算) | 保留 Go 编译作前置校验,Go 拒绝的直接报错、不走 rg。语义分歧接受,已知的只有这一处类集合语法 |
| 11 | **`glob` 参数的语义** | Go 后端只拿 `glob` 匹配**文件名**(`filepath.Match(gp, d.Name())`)。rg 的 `-g` 在模式含 `/` 时锚定到根:`sub/*.txt` 在 rg 下只命中 `./sub/b.txt`,在 Go 下与纯文件名比较,一个都不命中 | **`glob` 不转成 `-g`**。命中取回后在 Go 里用同一个 `filepath.Match` 对文件名过滤。带 `glob` 的查询直接走 Go 遍历,不经过 rg |
| 12 | **按扩展名判定二进制** | Go 后端在读取前就按扩展名跳过(`isBinaryExt`),不看内容;rg 只看内容。一个内容是文本、扩展名是 `.png` 的文件,rg 会搜出来 | 在 Go 侧对命中按同一份 `isBinaryExt` 过滤。不转成 `-g '!*.png'`:rg 的 glob 语义与 `filepath.Ext` 不同,会引入新差异 |

真正需要守住的只有三件事,它们才是模型可见的契约:

1. **参数语义不变**:`pattern`、`path`、`type`、`glob`、`case_insensitive`、`include_hidden`、`context`、`files_only`、`max_results` 的含义与现在一样。
2. **返回结构不变**:`file:line: content` 文本、`Data` 字段、读门槛盖章、虚拟路径展示、封顶提示全部沿用,`context` 行仍由现有 `renderMatchesWithContext` 渲染。
3. **同一次调用内结果稳定**:按路径排序。

"有没有 rg"只影响**耗时**和边角上的命中差异,不影响模型如何使用这个工具。这比追求逐条一致更实际,也与 agy-fast 自己的做法一致:它的 rg 与 Node 回退之间同样存在方言与边角差异,一致性测试覆盖的是常用形态而非全部。

**已知残差(不处理,如实记录)**:加 `rg` 后,`\w`、`\b` 会多命中非 ASCII 字符,`(?i)` 多命中非 ASCII 的大小写变体。不用 `--no-unicode` 去对齐,是因为它会让 `\p{Han}` 这类 Go 合法的查询**直接报错**,把"多几条命中"换成"工具不可用",得不偿失。`(?i)` 对 ASCII 的常见写法两侧一致。

**回退触发**(任何一种都整条查询回退 Go 遍历,对模型透明):探测失败、spawn 错误、超时或被调用方取消、输出超上限、解析失败(命中行解码不了、路径为空)、rg 退出码不是 0 或 1。最后一项包含**被信号杀死**(退出码 -1),也包含 rg 自己报错。

**更正第一轮评审的一条结论**。当时写的是"rg 报 exit 2 说明是方言差异,原样返回 rg 的错误信息",并据此规定正则错误不走回退。实现时发现前提不成立:`--no-messages` 把 stderr 吞掉了,exit 2 发生时**没有任何信息可以返回**。而且 exit 2 不限于正则错误:根目录不存在、根目录下有无权限的文件,实测都是 exit 2。所以规则改为**退出码非 0/1 一律回退**。原先担心的问题不会出现:pattern 先过 Go 编译,Go 拒绝的直接报错、到不了 rg;能到 rg 却因方言被拒的,回退后走的就是 Go 遍历,结果与"没装 rg"一致。

**一个无法消除的情况**:根目录下只要有一个读不了的文件,rg 就以 exit 2 退出,整次搜索回退 Go 遍历。结果是正确的,但意味着这样的仓库里 rg 加速**永远不生效**,而且没人知道。Go 遍历遇到读不了的文件只是跳过,rg 则整体报错。

**取消后要及时返回**。rg 被 ctx 取消时只会杀掉 rg 自己;若实际执行的是一个会 fork 的包装脚本(测试里的假 rg 正是如此),孙进程仍占着 stdout 的写端,读端要等它结束才看到 EOF。实测卡 30 秒。处置:`cmd.WaitDelay` 设 300ms,让 `Wait` 在 ctx 结束后关闭管道;读循环与 `Wait` 各占一个 goroutine 并行,读完再取退出码。顺序不能反:`Wait` 返回时会关闭管道的读端,之后再读会得到 `file already closed`。真实的 rg 不 fork,所以这只影响包装脚本,但"ctx 结束即回退"是已经写下的承诺。

**测试**分两组,都在 `ripgrep_test.go`,并要求本机装有 rg(没装则跳过需要 rg 的用例):
- 契约测试(必过):同一 fixture 在 rg 后端与强制 Go 后端下,断言返回结构与字段相同、未截断时按路径排序后**集合相等**;截断时只比总数与"已截断"提示,不比子集。fixture 限定为 ASCII 文本、LF 换行、无 NUL、单文件不超过 2 MB,正则只用字面量与 RE2 基础类(`\d`、`[a-z]`),不用 `\w`、`\b`、`(?i)`、`\p…` 与类集合运算。另有:rg 返回的路径必须与 `WalkDir` 的形式一致,且能满足读门槛;`case_insensitive` 必须到达 rg(用假 rg 记录 pattern 验证,数命中行数对两个后端都成立,证明不了)。
- 安全用例:pattern `--pre=…` 不被当成开关;`RIPGREP_CONFIG_PATH` 指向含 `--pre` 的配置时 hook 不执行。后者必须先做一次**对照运行**:不带 `--no-config` 直接跑 rg,hook 必须执行,否则这个用例证明不了任何事。第一版就是漏了这一步,`--pre=touch X` 是 rg 拒绝的写法,hook 从未执行,测试恒通过。
- 回退路径:探测失败、探测超时(上限 10 秒,否则探测卡 30 秒也照过)、spawn 失败、exit 2、被信号杀死、命中行损坏、路径为空、调用方取消。另有一条反向用例:**无命中(exit 1)不得回退**,否则每次空查询都白跑一遍 rg。
- 差异固化(记录已知行为,防止无声漂移,断言的不是相等):rg 后端按路径排序、`a.txt` 在 `a/b/` 之前,与 `WalkDir` 相反;`ripgrepSkipDirs` 与 `globSkipDir` 两份清单保持一致;`.git` 即使 `include_hidden=true` 也被排除,而 `.github` 不受影响。
- 两条 `--no-config` 的安全用例用**变异测试**验证过:去掉探测里的 `--no-config`,探测用例失败;去掉搜索里的,搜索用例失败。

**glob 不走 rg**:现 `glob` 仅对 `**` 模式做 WalkDir,单层模式走 `filepath.Glob`/`ReadDir`,已是毫秒级,收益不值一次进程启动,保持现状。

### Phase 2 — 编辑保真与忽略目录合并(F4 + 忽略目录)

**F4 细节**

`write_file` 覆盖写(`file.go:198`)、`edit_file` 单处替换(`edit.go:132`)与多 hunk(`edit_hunks.go:133`)三条写路径统一走一个写入函数。`write_file` 的追加模式(`file.go:189`)**不走它**:追加本来就不重写已有内容,改成临时文件加 rename 反而改变语义。

- **原子写**:同目录临时文件 → 写入 → 关闭 → `os.Rename`。中途失败时原文件保持不变,不会留下写了一半的文件。
- **软链接**:先 `filepath.EvalSymlinks` 解析目标,**临时文件建在目标文件所在目录**,再 `os.Rename` 到目标路径。直接在软链接路径上 `WriteFile` 其实会写进目标文件;但换成临时文件加 rename 后,若建在软链接所在目录,`Rename` 要么跨文件系统报 `EXDEV`,要么把软链接本身替换成普通文件。目标不存在(新建)时退回其父目录。
- **BOM**:原文件以 UTF-8 BOM 开头时,读入后剥掉再匹配、写出前加回。现状没有任何 BOM 处理:带 BOM 的文件里首行开头其实是 BOM,`old_string` 若从首行第一个字符开始写就匹配不上。**只做 UTF-8 BOM**,不做 UTF-16,那需要转码,超出"保真"的范围。
- **换行风格**:不改。`edit_file` 已会把 `new_string` 转成文件原有风格(`edit.go:521-525`);`write_file` 按传入内容原样写,这是它现在的契约,改了会让落盘内容与模型给出的 `content` 不一致。
- **`.git` 拒写**:逻辑路径与软链接解析后的路径**都要检查**;按**路径段**匹配(`.git`),不做子串匹配,避免误伤 `.github`、`.gitignore`、`git.go`。这是三项里唯一"拒绝以前允许的操作"的地方,属于收紧。出错文案指明原因,不提供绕过参数。
- 保留原文件权限:沿用现有 `filePerm`(`edit.go:624`),不改。

**忽略目录合并**

- 现状是两份清单且已漂移:`globSkipDir`(`file.go:251`)7 个目录,供 `glob`(`file.go:302`)与 `grep`(`grep.go:185`)使用;`codeMapFoldDirs`(`codemap.go:45`)15 个目录,仅 `code_map`(`codemap.go:382`)使用。同一仓库里 `grep` 会搜进 `.svn`、`.gradle`,`code_map` 不会。
- 合并为一份数据、一处定义,三个 Go 遍历与 F9 的 rg 路径共用。新清单 = 两份的并集,另加 `.cache`、`.turbo`、`coverage`、`.venv`、`.tox`、`dist`、`build`、`.next`。两份清单里点开头的目录(`.idea`、`.vscode`、`.svn` 等)目前都被紧随其后的 `HasPrefix(".")` 兜住,并集后仍然如此;真正新增的跳过对象是非点开头的 `dist`、`build`、`coverage`,以及此前只有 `code_map` 跳过的 `.gradle`、`.claude` 等对 `grep`/`glob` 生效。
- **这是行为变更**:`grep`/`glob` 此前会搜进 `dist`、`build`、`coverage`。`include_hidden=true` 是恢复路径,对三个工具都生效。选这几个目录的理由与 `code_map` 注释里写的一致:构建产物与依赖树没有检索价值,却主导 token 开销。
- F9 的 rg 路径按同一份清单逐个传 `-g '!<dir>/'`,实测该 glob 任意深度生效,且不影响 `--hidden` 对隐藏文件的搜索。

## 六、验证方法

- 每阶段前后用同一组任务做 A/B,指标取自现有 `TurnMetrics` / `FileMetricsSink`(`pkg/agent/metrics.go`):每任务模型轮次、工具调用数、工具返回字节占比(`ContextBytes.ToolFraction`)、未命中缓存的输入 token。
- 单测:F4 的 CRLF 文件、带 UTF-8 BOM 文件、权限、软链接各一组 round-trip(编辑后换行风格、BOM、权限、软链接指向均不变);写入中途失败时原文件内容不变;`.git` 拒写且 `.github`/`.gitignore`/`git.go` 不受影响;`write_file` 追加模式行为不变。忽略目录:三个工具对同一 fixture 的跳过结果一致,`include_hidden=true` 时都能进。`grep` 的测试见 F9 细则(契约 + 差异固化两组),另含探测失败/spawn 错误/超时/坏输出四种回退路径。
- 轮次与 token 的收益需要真实轨迹验证,本文只承诺方向,不照搬 agy-fast 的百分比。


# agy-fast 优点吸纳设计(草案 v6)

> 状态:**待终审**,未合入。各项决策已逐轮评审,待评审问题清零;合入后按第五节分阶段实施。v1 → v2:`rg` 加速由部分采纳升为采纳项(F9);F1 `bash` 输出卫生经评审移入不采纳。v2 → v3:F3 定为扩展 `edit_file`,不新增工具(评审决定)。v3 → v4:F2 启动快照由采纳降为待定(评审质疑成立:收益未被测量)。v4 → v5:F9 `--no-ignore` 经评审确认,待评审问题清零。v5 → v6(回应 PR #84 评审):F9 目标由"两后端逐条一致"修正为"对外契约不变"(实测 10 处差异,撤回 `--max-filesize 2M` 与 `--crlf`),补齐安全前提;不加 `--no-unicode`(它会让 Go 合法的 `\p…` 查询报错);F3 补重复路径校验与 `aging.go`;F4 补软链接与 `.git` 细节;F2 勘误。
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
| F9 | **搜索走 `rg`(有则启用,没有不影响)**:`grep` 与 F6 `batch_search` 的文本/正则查询优先交给本地 `rg`,不可用或任何异常时无感回退现有 Go 遍历 | 大仓库逐文件全量读取是 `grep` 的主要耗时;`rg` 并行 + 预过滤。纯增量:对外契约不变(参数语义、返回结构、同次调用内稳定),有/无 `rg` 只影响耗时与边角命中差异(默认不认 `.gitignore`,见 F9 细则)。 |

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

**若要做,可验证的最小形态**:只注入分支 + 最近 3 条提交(约 200 B,内容完全可控),先在 deepai 自己的轨迹上度量"开场前 3 轮里有多少是纯定向探索"。**无需改 sink**(评审勘误):`ToolResultMetric` 已记录 `Turn` 与 `ToolName`(`metrics.go:58-60`),从现有 `FileMetricsSink` 输出里按 `turn <= 3` 聚合即可。该 sink 需经环境变量开启(`config_env.go:155`),默认不写。没有这份数据之前不实施。

## 五、分阶段实施方案

### Phase 1 — `rg` 加速(F9)

无 schema 变更,先行。Phase 3 的批量检索依赖 F9 的检索内核。

**F9 细节**

**调用方式与安全前提(评审意见,已采纳并写死)**
- 必须直调 `exec.CommandContext`,**不经 shell**。
- 必须传 `--no-config`:`RIPGREP_CONFIG_PATH` 指向的配置文件里可以写 `--pre`,从而触发任意命令执行。探测用的 `rg --version` 同样带上。
- pattern 一律经 `-e <pattern>` 传入,路径放在 `--` 之后。实测:不带 `-e` 时,pattern `--pre=/usr/bin/true` 会被 rg 解析成**命令行开关**(命中文件数从 7 变成 0);带上 `-e` 后只是字面量(无命中,exit 1)。模型给出的 pattern 完全可能是这个形态。
- **不经 sandbox**:`grep` 本就是进程内直接读文件的只读工具,`rg` 同权;bwrap(`bwrap.go:31`)与 Landlock(`landlock.go:88`)只放行 `/usr`、`/bin`、`/lib`、`/lib64`、`/etc`,经 sandbox 会够不着 Homebrew(`/opt/homebrew`)与 `~/.cargo` 安装的 `rg`。
- 新增 `pkg/tools/builtin/ripgrep.go`:`rgAvailable()` 进程内探测一次并缓存(`exec.LookPath` + `rg --version --no-config`,2 秒超时),失败即永久回退;可用路径经 `DEEPAI_RG_PATH` 覆盖。

**目标修正:不要求两后端逐条一致,只保证对外契约不变**

评审意见要求"同一 fixture 两后端逐条一致"。实测后结论是:**做不到,也不该作为目标**。两后端的差异不止评审列出的 3 处,下面逐项给出实测证据(rg 15.1.0,macOS),并说明各自的处置。

| # | 差异 | 实测证据 | 处置 |
|---|---|---|---|
| 1 | **输出顺序** | rg 多线程,3 次运行顺序相同但与 `WalkDir` 的字典序不同(`./a/z.txt ./a.b ./b.txt` 对 `./a.b ./a/z.txt ./b.txt`);`--sort path` 可对齐,但 rg 自述排序会**放弃并行**,8.7 GB 模块缓存上实测 8.9s → 37.1s | 不加 `--sort`。内存中按 `filepath.Clean` 后的路径排序,保住并行 |
| 2 | **`max_results` 截断子集** | 排序只对已取回的命中生效,rg 取到第 50 条就停,截出的子集仍可能不同 | 截断时只保证**总数封顶**与"已截断"提示,不保证子集相同 |
| 3 | **默认跳过目录** | `--no-ignore` 下 rg 不再跳过 `node_modules` 等(命中 2 个);加 `-g '!node_modules/'` 后为 0,且**任意深度都生效**,不影响 `--hidden` 对隐藏文件的搜索 | 按 `globSkipDir` 清单逐个传 `-g '!<dir>/'`,与 `include_hidden` 联动 |
| 4 | **`.git` 不会自动排除** | `--no-ignore --hidden` 下 rg 会搜进 `.git/`(`./.git/probe.txt` 命中) | 恒传 `-g '!.git/'`,即使 `include_hidden=true`。`include_hidden=true` 时 Go 后端本来就会进 `.git`,加了 `rg` 之后行为变严。可接受:`.git` 里没有源码 |
| 5 | **显式路径不受过滤影响** | 显式传入的隐藏文件、`.git` 内文件、隐藏目录都会被搜;显式根目录位于被排除目录下时也照常搜(与 Go 后端行为一致) | 不处理,与 Go 后端一致 |
| 6 | **`--max-filesize` 对显式文件无效** | 2.5 MB 的 `big.txt` 作为目录遍历命中时被跳过,显式传入时照常命中 | **撤回 `--max-filesize 2M`**。评审建议 Go 后端同步加 2 MB 上限以对齐,但两后端都加会**减少现有 `grep` 的命中**,属于行为变更。保留 Go 后端现状 |
| 7 | **二进制文件判定** | **目录遍历**:rg 默认模式整体跳过含 NUL 的文件(实测只有 `plain.txt` 有 `begin` 事件);Go 后端只嗅前 8000 字节,NUL 在 9000 处的文件照常搜索。**显式传文件**:两侧都不做二进制检查、都会搜(`grep.go:79` 直接调 `searchFile`)。rg 在 `pre\n\0\nhit\n` 上报出 NUL **之后**的 `hit`(第 4 行) | 不对齐。目录遍历下 rg 比 Go 后端更保守,显式文件下多报的那条真实存在于文件中 |
| 8 | **`--crlf` 改变 `$` 语义** | `foo$` 对 `foo\r\n`:不加 `--crlf` 不命中,加了命中;Go RE2 中 `$` 只匹配 `\n` 之前 | **撤回 `--crlf`**。不加时与 Go 后端一致。命中行文本两侧**都**带尾部 `\r`(Go 后端按 `\n` 切行,实测 `Content` 为 `"foo\r"`),保持原样,不做 `TrimSuffix` |
| 9 | **Unicode 字符类** | Go RE2 的 `\w`、`\b` 只认 ASCII,`(?i)` 做 Unicode 折叠。rg 默认全 Unicode(`\w+` 命中"中")。`--no-unicode` 下 `\w`、`\b` 与 Go 一致,但 **`\pN`、`\PL`、`\p{Han}` 会直接报正则错误**(exit 2,Go 接受并能匹配"中"),`(?i)` 对非 ASCII 也不折叠(`(?i)é` 不命中 `É`,Go 命中) | **不加 `--no-unicode`**,用 rg 默认。理由见下方"已知残差" |
| 10 | **正则方言** | 两侧互有对方拒绝的语法,且**都接受**的语法也可能语义不同。实测:Go 拒绝 `a**`,rg 拒绝 `\Q…\E`;`[a-z&&[^aeiou]]+` 两侧都接受,但对 `b`:Go 不命中(字面的 `&` 与 `^`),rg 命中(交集运算) | 保留 Go 编译作前置校验,Go 拒绝的直接报错、不走 rg。语义分歧接受,已知的只有这一处类集合语法 |

真正需要守住的只有三件事,它们才是模型可见的契约:

1. **参数语义不变**:`pattern`、`path`、`type`、`glob`、`case_insensitive`、`include_hidden`、`context`、`files_only`、`max_results` 的含义与现在一样。
2. **返回结构不变**:`file:line: content` 文本、`Data` 字段、读门槛盖章、虚拟路径展示、封顶提示全部沿用,`context` 行仍由现有 `renderMatchesWithContext` 渲染。
3. **同一次调用内结果稳定**:按路径排序。

"有没有 rg"只影响**耗时**和边角上的命中差异,不影响模型如何使用这个工具。这比追求逐条一致更实际,也与 agy-fast 自己的做法一致:它的 rg 与 Node 回退之间同样存在方言与边角差异,一致性测试覆盖的是常用形态而非全部。

**已知残差(不处理,如实记录)**:加 `rg` 后,`\w`、`\b` 会多命中非 ASCII 字符,`(?i)` 多命中非 ASCII 的大小写变体。不用 `--no-unicode` 去对齐,是因为它会让 `\p{Han}` 这类 Go 合法的查询**直接报错**,把"多几条命中"换成"工具不可用",得不偿失。`(?i)` 对 ASCII 的常见写法两侧一致。

**回退触发**(任何一种都整条查询回退 Go 遍历,对模型透明):探测失败、spawn 错误、超时、输出超上限、解析失败。**正则错误不走回退**:pattern 已先过 Go 编译,rg 再报 exit 2 说明是方言差异,原样返回 rg 的错误信息,否则同一条查询会出现"有 rg 报错、没 rg 有结果"却被悄悄吞掉的情况。

**测试**分两组:
- 契约测试(必过):同一 fixture 在 rg 后端与强制 Go 后端下,断言返回结构与字段相同、未截断时按路径排序后**集合相等**。fixture 限定为 ASCII 文本、LF 换行、无 NUL、单文件不超过 2 MB,正则只用字面量与 RE2 基础类(`\d`、`[a-z]`),不用 `\w`、`\b`、`(?i)`、`\p…` 与类集合运算。安全用例:pattern `--pre=…` 不被当成开关;`RIPGREP_CONFIG_PATH` 指向含 `--pre` 的配置时不执行任何命令。
- 差异固化测试(记录已知差异,防止无声漂移):上表 #7、#9、#10 各一条,断言的是**当前的差异行为**,不是相等。

**glob 不走 rg**:现 `glob` 仅对 `**` 模式做 WalkDir,单层模式走 `filepath.Glob`/`ReadDir`,已是毫秒级,收益不值一次进程启动,保持现状。

### Phase 2 — 跨文件原子编辑(F3 + F4 + F5)

**F3 细节(扩展 `edit_file`,不新增工具)**
- 形态:`files: [{path, edits}]`,每项的 `edits` 与现有单文件多 hunk 完全同构;`files` 与顶层 `path` 互斥,两者都没有则报错。不引入 `create`/`overwrite`/`dryRun`——新建文件仍用 `write_file`。
- **`required` 必须从 `["path"]` 改为可省略**:`validateArgs` 在 handler 之前跑(`registry.go:462`),不改则多文件调用到不了 handler。数组项内部保留 `required: ["path", "edits"]`,由 `validateArgs` 第 513–539 行的完整 jsonschema 校验兜底(前段的缺参快查只看顶层 `required`)。
- **重复路径必须报错(评审补充)**:`files[]` 中两项经规范化与软链接解析后指向同一文件时,后写覆盖前写。校验键直接复用 `ReadTracker` 的 `absKey` 逻辑(`readtracker.go:94`,`EvalSymlinks` + `Abs`),发现重复即整批拒绝,报错要求模型合并到同一项的 `edits[]`。
- 复用方式:把 `editByHunks` 的主体抽成"对给定内容解析并应用 hunk"的纯函数(解析、行窗口、`locateOldString`、重叠检测、拼接),单文件与多文件两个入口共用,错误前缀由调用方加(现 `edits[%d]:` / 多文件 `files[%d].edits[%d]:`)。
- 全部文件先在内存里解析成功,再统一落盘;任一文件失配则零写入,沿用 `nearestMissHint` 与窗口外命中提示。
- **读门槛**:每个文件单独过 `ReadTracker.CheckEdit`,报错点名是哪个文件没读或已变。

**F3 需要同步改的四处消费者(均已对码核实,漏改会让 review gate 漏报、TUI 不显示 diff 或确认消息被过早截断)**

| 位置 | 现状 | 需改为 |
|---|---|---|
| `recordEditedFile`(`session_carry.go:318`) | 只读顶层 `args["path"]` | 多文件形态下遍历 `files[]`,逐个记录,否则 review gate 看不到这些改动 |
| `renderToolDiff`(`tooldisplay.go:28`) | 只认 `args["edits"]` 与顶层 `path` | 多文件按文件各渲染一组 hunk diff;`Data` 需带每个文件的路径 |
| `run_code` 的 `editedPaths` / `writeItemText`(`runcode/journal.go:138`、`output.go:194`) | 只读顶层 `path` | 脚本内调 `edit_file` 走多文件形态时同样要能列出路径 |
| `aging.go:26` 的 `"edit_file"` 预算 `{1: 300, 2: 300, 3: 300}` | 按"确认消息 p99 < 105 B"定档(评审补充) | 多文件的确认消息按文件数增长(每文件约 30 B),要调高该档或让多文件结果走 `"default"` 档,否则下一轮起摘要被截 |

`breaker.go` 的 `extractPathFromArgs` 取不到路径时只是不按路径去重,行为可接受,不改。

**F4 细节**
- 写路径统一改为:临时文件 + `os.Rename`,写前保留原文件 mode、BOM、换行风格。`write_file` 同步受益。
- **软链接**(评审提醒,已采纳):先 `filepath.EvalSymlinks` 解析目标,**临时文件建在目标文件所在目录**,再 `os.Rename` 到目标路径。建在软链接自身所在目录会有两个问题:跨文件系统时 `Rename` 报 `EXDEV`;直接 `Rename` 到软链接路径会把软链接本身替换成普通文件。目标不存在(新建)时退回其父目录。
- **`.git` 拒写**(评审提醒,已采纳):逻辑路径与软链接解析后的路径**都要检查**;按**路径段**匹配(`.git`),不做子串匹配,避免误伤 `.github`、`.gitignore`、`git.go`。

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
- 单测:跨文件编辑的"任一失配零写入";`required` 放开 `path` 后,既无 `path` 也无 `files` 仍报错,数组项缺 `edits` 仍报错;`files[]` 重复路径(含经软链接指向同一文件)报错;读门槛逐文件生效;CRLF/BOM/权限 round-trip;软链接编辑后仍是软链接且指向同一目标;`.git` 拒写且 `.github`/`.gitignore` 不受影响;`run_checks` 的超时与共享预算;`batch_search` 的 git 白名单拒绝。`grep` 的测试见 F9 细则(契约 + 差异固化两组),另含探测失败/spawn 错误/超时/坏输出四种回退路径。
- 轮次与 token 的收益需要真实轨迹验证,本文只承诺方向,不照搬 agy-fast 的百分比。


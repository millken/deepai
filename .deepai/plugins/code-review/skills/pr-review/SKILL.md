---
name: pr-review
description: "Use when reviewing, re-reviewing, or final-reviewing a PR/diff (e.g. 'review #N', '#N 待评审', '#N 待复审[N]', '#N 待终审', /pr-review), auditing a module ('审查 <目录>', '--audit'), or filing deduplicated bug issues. Pass the user's FULL request verbatim in arguments (preserving '回复 PR'/'--comment')."
argument-hint: "[#pr | url | range | module-path] [待审查|待复审[n]|待终审|--audit] [--comment] [focus-notes]"
---
# Single-Pass Code Review & Production Audit

默认以**资深系统工程师的只读静态审计姿态**执行：将推理预算集中在控制流、内存/资源生命周期、并发时序与协议边界上，零风格挑刺，不凑数。

## Core Execution Rules (Strict Token, Turn & Anti-Amnesia Discipline)

- **ZERO subagents & ZERO todo churn (`NEVER` call `task` or `todo_write`)**: Keep the entire review in your **single unified main context** without fragmenting cross-file causal chains or burning turns on todo updates.
- **Turn-1 entry discipline**: When invoking `skill(name="pr-review")`, pass the user's **complete raw request verbatim** in `arguments` (so `prep-pr.sh` sees `回复 PR`/`--comment`), load any matching repo language skill (`zig`, `golang`) in the **same** turn, and **NEVER** run speculative `gh pr`/`git status`/`git diff` commands before `prep-pr.sh`.
- **Offload-safe native parallel reads (target 2–4 tool turns total)**:
  - **NEVER concatenate >50KB inside `run_code`** (exceeding `64 KiB` triggers tool offload and wastes 3–4 `recall_output` turns). Instead, issue **multiple parallel native `read_file` / `code_map` calls in ONE turn**—each native call gets its own independent `64 KiB` budget.
  - **NEVER loop `git show` on `WORKSPACE_DRIFT`**: `prep-pr.sh` pre-materializes `@HEAD_SHA` modified files and 1-hop callers into `HEAD_SNAPSHOT_DIR` (`head_file` column in `manifest.tsv`); inspect them directly with native `read_file` / `code_map` (fall back to `git show <HEAD_SHA>:<path>` only for entries prefixed with `git:` when `HEAD_SNAPSHOT_INCOMPLETE` is reported).
  - **Single consolidated deep-trace batch (`<= 1` extra read turn) + Checkpoint Anchor**: Collect **ALL** out-of-window questions (2-hop callees, arena/pool `deinit`/`reset`, or `TOOLCHAIN_STD_DIR` stdlib definitions) during your initial walkthrough and fetch them **together in ONE parallel batch**—**NEVER** issue serial one-symbol-per-turn `grep`/`sed` lookups. Whenever you emit a deep-trace or test tool call after reasoning, write a **3–5 line plain-text checkpoint in your assistant message `content`** (`已核验排除项 / 本轮唯一待证假设与目标符号`) so your reasoning state persists in message history across turns.
- **Read-only & publish gates**: Never edit, stage, commit, merge, or push repository files. Only publish PR comments when `POST_TO_GITHUB: 1` appears in the briefing or when the user explicitly asks to reply/publish in a follow-up turn (e.g. `回复 PR`). Do NOT create GitHub Issues unless explicitly requested after deduplicating against `EXISTING ISSUES SNAPSHOT`.

---

## Step 1: Unified Pre-Flight Index (1 `bash` Call, Skip if Already Run)

If `prep-pr.sh` has not run yet for this target/round, execute it once via `bash` (escaping any single quotes in `$ARGUMENTS`):

```bash
SKILL_ARGS='$ARGUMENTS' bash "${SKILL_DIR}/scripts/prep-pr.sh"
```

- It automatically routes `ROUND: INITIAL`, `ROUND: REREVIEW` (with `ROUND_HINT` / `FINAL_GATE: 1`), `ROUND: AUDIT`, or multi-PR batches (`#1,#3,#6 待评审` / `#1-#5 待评审` → independent `DOSSIER_DIR` per PR), resolves `TOOLCHAIN_STD_DIR`, materializes `HEAD_SNAPSHOT_DIR` on workspace drift, packs offload-safe `PATCH_BUNDLES`, and appends the exact **ACTIVE REPORT TEMPLATE** (so **never** call `read_file` on `templates.md`).
- If `REVIEW_STATUS: EMPTY_DIFF` appears (single target), report concisely and stop; in a multi-PR batch, note any `PR_NOT_FOUND`/`EMPTY_DIFF` entries and continue reviewing remaining PRs.

---

## Step 2: Single-Turn Native Parallel Context Gather

- **Fast-Path Bypass**: If `FAST_PATH: CONTEXT_COMPLETE` appears in Step 1, `SUMMARY_FILE`, all patches, all full `@HEAD_SHA` source files, and 1-hop callers are already inline—**skip Step 2 completely** and proceed directly to Step 3.
- **Standard Parallel Batch (1 Turn of Native `read_file` / `code_map` Calls)**:
  1. **Intent & History**: Read `SUMMARY_FILE` (plus `PRIOR_REVIEW_FILE` and `INCREMENTAL_PATCH_FILE` when `ROUND: REREVIEW`).
  2. **Diffs & Full Lifecycle Context**:
     - **PR / Diff (`ROUND: INITIAL` or `REREVIEW`)**: Skip patch reads when `--- INLINE PATCH ---` appears intact; otherwise read the top 1–2 `OFFLOAD-SAFE PATCH BUNDLES` via parallel native `read_file(..., line_numbers=false)`. **In the exact same parallel turn**, read the `head_file` path from `manifest.tsv` for the **top 3–5 risk-ranked code files** (and all core modified code files on `FINAL_GATE: 1`): full file if `<= 500` lines, or `code_map(depth="symbols")` + struct/`init`/`deinit`/`reset`/lock windows if larger.
     - **Module Audit (`ROUND: AUDIT`)**: Read the top 12–15 risk-ranked `target_file` paths in `manifest.tsv` via parallel native `read_file`, noting any unscanned peripheral files.
  3. **External Seam Context**: In the same parallel turn, read `±25` lines around the riskiest `1-HOP EXTERNAL CALLERS` (reading from `<HEAD_SNAPSHOT_DIR>/<caller_path>` whenever `HEAD_SNAPSHOT_DIR` is set; use `git show <HEAD_SHA>:<path>` only for untouched files absent from `HEAD_SNAPSHOT_DIR`).
  4. **Optional Consolidated Deep-Trace (`<= 1` Batch)**: If one or more `>= 80` candidates hinge on un-loaded callee bodies or stdlib signatures under `TOOLCHAIN_STD_DIR`, emit your 3–5 line checkpoint note in `content` and fetch **all** needed windows in **one** parallel batch.

---

## Step 3: Unified 5-Lens Production Audit

Walk the loaded code and external callers **once** across five orthogonal defect lenses:

1. **删改退化与重入残留（Removed Guards & Reset Side Effects）**：对照 `-` 删除行与 `DELETED GUARD`（PR 模式）或重置路径（Audit 模式），核查被删/挪动的锁、`defer`/`errdefer`、判空（`nil`/`null`/`orelse`）、错误拦截、超时透传，以及重跑/复用时是否残留脏状态。
2. **内存安全与资源生命周期（Memory & Resource Lifecycle）**：缓冲区越界、切片/长度计算的整数溢出或符号截断（`@intCast`/`@truncate`/`@ptrCast`）；Arena/循环字节池复用后的悬垂切片或 UAF；异常分支（early return / `errdefer` / panic）下的内存、句柄、连接泄漏或重复释放。
3. **并发安全与状态原子性（Concurrency & State Atomicity）**：数据竞态（Data Race）、锁顺序反转死锁、持锁执行阻塞 I/O、`ctx` 取消后的协程泄漏，以及部分失败时的非原子状态变更与半成功脏状态。
4. **协议合规、调用契约与 DoS 边界（Protocol, Contract & DoS）**：网络协议（如 RFC 约束）与不可信输入解析边界（畸形帧、长度前缀、半开连接）；返回值语义漂移（`nil` vs 空集合、错误包装破坏上游 `errors.Is/As`）与外部宿主隐式约束（超时、截断上限）；无上限缓冲扩容、队列堆积或慢速输入导致的 CPU/内存放大。
5. **需求偏离与假单测（Spec Mismatch & Test Theater）**：违背 `SUMMARY_FILE` 声明的目标与 Non-goals，或通过弱化断言、过度 mock 掩盖真实回归。

### Self-Rebuttal Gate (`Confidence >= 80`), Fix Discipline & Selective Verification

- **4-Point Disproof Before Reporting** (keep ONLY defects surviving all checks with `Confidence >= 80`):
  1. *Reachability & Upstream Guards*: Trace a concrete `Input/Timing -> Defect` path. Drop theoretical issues blocked by caller contracts, type guarantees, or PR Non-goals; never demand defensive checks on package-private helpers with controlled callers.
  2. *Toolchain Grounding*: Cross-check active language skills (`zig`, `golang`) or `TOOLCHAIN_STD_DIR` source before flagging modern stdlib idioms; drop stale training-data false alarms.
  3. *Scope & Explicit Premise*: Drop style, naming, file-splitting, and `Low` nitpicks. In **PR Mode**, drop unrelated legacy bugs in untouched paths, **but DO report** `Critical`/`High` hazards inside modified functions/structs or on execution paths newly activated by the diff; in **Audit Mode**, report actionable production defects and state required external premises.
  4. *Minimal Fix Discipline*: Suggested fixes must reuse existing functions, forbid unnecessary config knobs or thin wrappers, and identify redundant legacy code to merge/remove if a fix would exceed 30 net lines.
- **Run build/tests ONLY when decisive (never whole-repo sweeps)**:
  - Skip builds/tests when static trace + `CI CHECKS SNAPSHOT` settle the question.
  - When confirming buildability or empirically verifying an ambiguous `Critical`/`High` runtime hazard, **follow the repository's `AGENTS.md` build, targeted-test, cache, and worktree conventions first** (prefer fast semantic checks or a single targeted package/filter test; never run release/packaging sweeps).
  - On `WORKSPACE_DRIFT` (`YES`/`LOCAL_DIRTY`), isolate inside `WT="<DOSSIER_DIR>/wt"` using the repository's `AGENTS.md` worktree helper when documented, or `git worktree add --detach "$WT" <HEAD_SHA>` otherwise (`finish-review.sh` automatically removes `<DOSSIER_DIR>/wt` on exit).

---

## Step 4: Atomic Checkpoint, Cleanup & Publish (1 `bash` Call)

Format your report strictly using the **ACTIVE REPORT TEMPLATE** printed at the end of Step 1 in concise, professional Chinese (honoring `ROUND_HINT` as `<R>` on `REREVIEW`, evaluating full merge readiness when `FINAL_GATE: 1`, and deduplicating against `EXISTING ISSUES SNAPSHOT` on `AUDIT`). Save, checkpoint `last_head_sha`, clean up any temporary worktree, and (when `POST_TO_GITHUB: 1`) publish the PR comment in **one atomic call**:

```bash
bash "${SKILL_DIR}/scripts/finish-review.sh" "<DOSSIER_DIR>" <<'REVIEW_EOF'
<formatted markdown report>
REVIEW_EOF
```

- **Multi-PR batches**: Run `finish-review.sh` separately for each PR's `DOSSIER_DIR` and output one structured review section per PR.
- **Follow-up `回复 PR` instruction**: Directly publish the saved report without re-running the review:
  `bash "${SKILL_DIR}/scripts/finish-review.sh" "<DOSSIER_DIR>" --publish-saved`
  Include any `PUBLISHED_COMMENT_URL` in your reply.

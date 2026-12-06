---
name: pr-review
description: "Use when reviewing, re-reviewing, or final-reviewing a PR/diff (e.g. 'review #N', '#N 待审查', '#N 待复审[N]', '#N 待终审', /pr-review), auditing a module for production readiness ('审查 <目录>', '生产环境审计', '--audit'), or filing deduplicated bug issues."
argument-hint: "[#pr | url | range | module-path] [待审查|待复审[n]|待终审|--audit] [--comment] [focus-notes]"
---
# Single-Pass Code Review & Production Audit

默认以**资深系统工程师的只读静态审计姿态**执行：将推理预算集中在控制流、内存/资源生命周期、并发时序与协议边界上，零风格挑刺，不凑数。

## Core Execution Rules (Strict Token & Turn Discipline)

- **ZERO subagents (`NEVER` call `task`)**: Keep the entire review in your **single unified main context** so cross-file causal chains are never fragmented.
- **Batched reading with 1 deep-trace allowance (target 2–5 tool turns total)**: Never read files one-by-one. Batch initial patches/sources and 1-hop caller windows into **1–2 parallel turns** (`run_code` `Promise.all` or parallel `read_file`). Allow **at most 1 extra parallel batch** ONLY when proving or refuting a `Critical`/`High` candidate requires out-of-window definitions (e.g., pool/arena `deinit`/`reset`, 2-hop caller invariant, or local toolchain stdlib source).
- **Read-only & publish gates**: Never edit, stage, commit, merge, or push repository files. Do NOT auto-post PR comments when `POST_TO_GITHUB: 0`; **DO** publish directly via `gh pr comment` whenever `POST_TO_GITHUB: 1` appears in the briefing (from `--comment`/`--post` or explicit phrasing like `#N 待评审 并回复 PR`) **OR** the user explicitly instructs to reply/publish in a follow-up turn (e.g. `回复 PR` — directly post the saved `last_review.md` without re-running the review). Do NOT create GitHub Issues unless explicitly requested after deduplicating against `EXISTING ISSUES SNAPSHOT`.

---

## Step 1: Unified Pre-Flight Index (1 `bash` Call)

Run `prep-pr.sh` once via `bash` (escaping any single quotes in `$ARGUMENTS` first); it automatically routes `ROUND: INITIAL`, `ROUND: REREVIEW` (with optional `ROUND_HINT` / `FINAL_GATE: 1`), `ROUND: AUDIT`, or multi-PR batches (`#1,#3,#6 待评审` / `#1-#5 待评审` → `=== MULTI-PR REVIEW BRIEFING ===` with an independent `DOSSIER_DIR` per PR):

```bash
SKILL_ARGS='$ARGUMENTS' bash "${SKILL_DIR}/scripts/prep-pr.sh"
```

If `REVIEW_STATUS: EMPTY_DIFF` appears (for a single target), report it concisely and stop; in a multi-PR batch, note any `PR_NOT_FOUND`/`EMPTY_DIFF` entries and continue reviewing the remaining PRs.

---

## Step 2: Batched Context Gather

1. **Intent & History**: Read `SUMMARY_FILE` (plus `PRIOR_REVIEW_FILE` and `INCREMENTAL_PATCH_FILE` when `ROUND: REREVIEW`).
2. **Target Code & Full Lifecycle Context**:
   - **PR / Diff (`ROUND: INITIAL` or `REREVIEW`)**: Skip reading `.patch` files ONLY when both `--- INLINE PATCH ---` and `--- END INLINE PATCH ---` appear intact in Step 1; otherwise batch-read `.patch` files from `manifest.tsv` (top 12–15 risk-ranked files for large PRs). **Crucially, in the same batch**, for the **top 3–5 risk-ranked code files** (and all core modified code files when `FINAL_GATE: 1`), also read the full file at `<HEAD_SHA>` if `<= 500` lines—or its enclosing struct + `init`/`deinit`/`reset`/lock definitions if larger—so `-U5` diff hunks never hide same-file lifecycle or state-machine invariants.
   - **Module Audit (`ROUND: AUDIT`)**: Batch-read the top 12–15 risk-ranked source paths (`target_file` in `manifest.tsv`) directly via `read_file`, noting any unscanned low-risk peripheral files.
3. **External Seam Context**: In the same batch, read `±25` line windows around the riskiest call sites in `1-HOP EXTERNAL CALLERS AT PR HEAD`. Whenever `WORKSPACE_DRIFT` starts with `YES` or `LOCAL_DIRTY`, inspect untouched files at `<HEAD_SHA>` (`git show <HEAD_SHA>:<path>`) rather than trusting the local working tree.
4. **Optional Deep-Trace (`<= 1` Batch)**: If an `>= 80` candidate hinges on a callee body, struct ownership rule, or stdlib signature outside the initial batch, fetch those exact ranges in one parallel batch instead of guessing.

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
  2. *Toolchain Grounding*: Suspect a modern language/stdlib idiom? Cross-check active language skills (`zig`, `golang`, etc.) or local toolchain stdlib source before flagging; drop stale training-data false alarms.
  3. *Scope & Explicit Premise*: Drop style, naming, file-splitting, and `Low` nitpicks. In **PR Mode**, drop unrelated legacy bugs in untouched paths, **but DO report** `Critical`/`High` hazards inside modified functions/structs or on execution paths newly activated by the diff; in **Audit Mode**, report actionable production defects and state required external premises.
  4. *Minimal Fix Discipline*: Suggested fixes must reuse existing functions, forbid unnecessary config knobs or thin wrappers, and identify redundant legacy code to merge/remove if a fix would exceed 30 net lines.
- **Run build/tests ONLY when decisive (never whole-repo sweeps)**:
  - Skip `bash` builds/tests when static trace + `CI CHECKS SNAPSHOT` already settle the question.
  - Run a **targeted single-package / single-test** command (`timeout: 600` if cold) ONLY to confirm buildability or empirically verify an ambiguous `Critical`/`High` defect. On `WORKSPACE_DRIFT` (`YES`/`LOCAL_DIRTY`), isolate inside a self-cleaning detached worktree (`WT="<DOSSIER_DIR>/wt"`, `trap 'git worktree remove --force "$WT" >/dev/null 2>&1 || rm -rf "$WT"' EXIT`).

---

## Step 4: Save Checkpoint & Emit Report

When `ROUND` is `INITIAL` or `REREVIEW`, write `<HEAD_SHA>` to `<DOSSIER_DIR>/last_head_sha`; in all modes, save your report to `<DOSSIER_DIR>/last_review.md` (`/tmp/...` only) and format strictly using [templates.md](references/templates.md) in concise, professional Chinese:

- **`ROUND: INITIAL`** (`#n 待审查` / `review #n`): Use **Template 1**.
- **`ROUND: REREVIEW`** (`#n 待复审[n]` / `#n 待终审`): Use **Template 2** (honor `ROUND_HINT` as `<R>` when present; when `FINAL_GATE: 1`, evaluate full merge readiness across the final PR state, not just the last commit).
- **`ROUND: AUDIT` & Issue Filing** (`审查 <模块>` / `--audit`): Use **Template 3** (deduplicate against `EXISTING ISSUES SNAPSHOT` before reporting or running `gh issue create`).
- **Multi-PR batches**: Save `last_head_sha` and `last_review.md` separately inside each PR's own `DOSSIER_DIR`, and emit one structured review section per PR.
- **Publish to PR (when authorized)**: When `SOURCE_MODE: gh` and `POST_TO_GITHUB: 1` (or when the user explicitly asks to reply/publish in a follow-up turn such as `回复 PR`), immediately run `gh pr comment <PR_NUM> --body-file "<DOSSIER_DIR>/last_review.md"` after saving `last_review.md` (for each reviewed PR in a batch) and include the posted comment URL(s) in your response. Never refuse a follow-up `回复 PR` instruction just because the earlier briefing had `POST_TO_GITHUB: 0`.

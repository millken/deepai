---
name: pr-review
description: "Use when reviewing or re-reviewing a PR or branch diff (e.g. 'review PR #N', '#N 待评审', '#N 复审', /pr-review). Pre-indexes diffs, deleted guards, and 1-hop external callers for a single-pass side-effect audit."
argument-hint: "[pr-number-or-url-or-range] [--rereview|--initial] [focus-notes]"
---
# Single-Pass Multi-Angle PR Side-Effect Review

## Core Execution Rules (Strict Token & Turn Discipline)

- **ZERO subagents (`NEVER` call `task`)**: Multi-agent fan-out multiplies token consumption by 4–10x and fragments cross-file causal reasoning. Keep the entire review in your **single unified main context**.
- **One-pass batched reading (target 2–4 tool turns total)**: Never read files one-by-one across dozens of turns. Batch all required `.patch` and caller line-range reads into **1–2 turns** (`run_code` `Promise.all` when available, or parallel `read_file` calls in a single message).
- **Read-only on repository**: Never edit, stage, or commit project files. Do NOT post comments to GitHub unless `POST_TO_GITHUB: 1` appears in the briefing AND the user explicitly asked to publish.

---

## Step 1: Pre-Flight Slice & Blast-Radius Index (1 `bash` Call)

Run `prep-pr.sh` once via `bash` (passing arguments via `SKILL_ARGS` so globs like `pkg/*` are not expanded):

```bash
SKILL_ARGS='$ARGUMENTS' bash "${SKILL_DIR}/scripts/prep-pr.sh"
```

(Escape any single quotes in `$ARGUMENTS` first.) If `REVIEW_STATUS: EMPTY_DIFF` appears, report it concisely and stop.

---

## Step 2: Single-Batch Context Gather (1–2 Read Batches Max)

Gather everything needed to judge side effects in **one batched turn** (`run_code` `Promise.all` over `tools.read_file`, or parallel `read_file` calls in one assistant message):

1. **PR Intent & History**: Read `SUMMARY_FILE` (plus `PRIOR_REVIEW_FILE` and `INCREMENTAL_PATCH_FILE` when `ROUND: REREVIEW`).
2. **Changed Code**: Only skip reading `.patch` files when **both** `--- INLINE PATCH ---` and `--- END INLINE PATCH ---` appear intact in Step 1's output. If `INLINE_PATCH: OMITTED` appears (or `--- END INLINE PATCH ---` is absent due to output truncation/offload), batch-read the `.patch` files from `manifest.tsv` (for large PRs `> 15` files, read the **top 12–15 risk-ranked `.patch` files** and note unscanned low-risk peripheral files in the report).
3. **Untouched Seam Context**: For the riskiest external call sites listed under `1-HOP EXTERNAL CALLERS AT PR HEAD` (or any host/caller constraint referenced by the diff), read narrow `±25` line windows (`start_line`/`end_line`) in the **same** batch.
   - Line numbers in `1-HOP EXTERNAL CALLERS AT PR HEAD` come from `<HEAD_SHA>`. Whenever `WORKSPACE_DRIFT` starts with `YES` or `LOCAL_DIRTY`, inspect untouched files at `<HEAD_SHA>` (`git show <HEAD_SHA>:<path>`) rather than trusting the local checkout.

---

## Step 3: Unified 4-Lens Side-Effect Audit & Selective Verification

Walk the loaded diff + external callers **once** in your own reasoning across four orthogonal side-effect angles (multi-angle in one brain, not multi-agent):

1. **删改退化（Removed Guards & Re-run/Reset Side Effects）**：对照 `-` 删除行与 `DELETED GUARD` 清单，核查被删或被挪动的锁、`defer` 清理、判空、`err` 拦截、超时透传，以及重复调用/重跑时是否残留脏文件或旧状态（如追加写未清理、早写检查点）。
2. **调用方与宿主契约波及（Caller & Host Contract Side Effects）**：核对返回值语义漂移（`nil` vs 空集合、零值含义、error 类型导致上游 `errors.Is/As` 失效）、入参解析边界（未加引号、glob 展开、前缀/正则漏匹配），以及**外部宿主/调用方的隐式约束**（如外层 30s 超时、24KB/50KB/64KB 截断上限、并发共享索引）。
3. **异常、取消与并发不对称（Failure, Cancellation & Concurrency Side Effects）**：正常路径获取资源或修改共享状态后，中途报错、`ctx` 取消或并发重入时是否泄漏 goroutine/句柄、死锁或留下半成功脏状态。
4. **需求偏离与假单测（Spec Mismatch & Test Theater）**：是否违背 `SUMMARY_FILE` 声明的意图与 Non-goals，或通过弱化断言/过度 mock 掩盖回归。

### Self-Rebuttal (`Confidence >= 80`) & Selective Test Execution

- **Disprove before reporting**: Challenge every candidate against upstream guards, type guarantees, and PR Non-goals. Keep **only** defects with `Confidence >= 80` and a concrete `Input/Condition -> Side Effect` trigger path; drop style/naming nitpicks and pre-existing untouched bugs.
- **Run build/tests ONLY when decisive (never whole-repo sweeps)**:
  - If static code trace + `CI CHECKS SNAPSHOT` already settle all questions, **skip `bash` builds/tests**.
  - Run a **targeted single-package / single-test** command (e.g., `go test ./pkg/changed -run TestSpecific`, passing `timeout: 600` if cold compilation is heavy; **never** blind full-repo `go test -race ./...` sweeps) ONLY when buildability is in doubt or an ambiguous `Critical`/`High` side effect needs empirical confirmation. If `WORKSPACE_DRIFT` is `YES` or `LOCAL_DIRTY`, run inside a self-cleaning detached worktree (`WT="<DOSSIER_DIR>/wt"`, `trap 'git worktree remove --force "$WT" >/dev/null 2>&1 || rm -rf "$WT"' EXIT`).

---

## Step 4: Save Checkpoint & Emit Report

Persist `<HEAD_SHA>` to `<DOSSIER_DIR>/last_head_sha` and your final report to `<DOSSIER_DIR>/last_review.md` (inside `/tmp/...` only), then output the report strictly following [templates.md](references/templates.md):

- **Initial Review (`ROUND: INITIAL`)**: Use **Template 2** (`R1-C1` / `R1-H1` / `R1-M1` cards + `<= 3` `R1-L*` items + collapsed verification & ruled-out `< 80` items).
- **Re-Review (`ROUND: REREVIEW`)**: Use **Template 4** (audit every prior `R<N>-*` issue from `PRIOR_REVIEW_FILE` / PR comments, report only regressions introduced in `<prev_sha>..<head_sha>`, and stop raising new low-severity items on untouched code from round 3 onward).

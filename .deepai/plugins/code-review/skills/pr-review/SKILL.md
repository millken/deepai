---
name: pr-review
description: Multi-angle adversarial PR review (triggers on "review PR #N", "#N 待评审", "#N 复审", or /pr-review). Slices diffs without 50KB truncation, dispatches parallel read-only specialist hunters without artificial budget/timeout cutoffs, runs centralized targeted build/test verification, and filters false positives at >=80 confidence.
argument-hint: "[pr-number-or-url-or-range] [--fast|--deep|--rereview] [focus-notes]"
---
# Multi-Angle Adversarial PR Review

## Design Principle: Bound Scope, Never Chop Legitimate Work

- **Never pass fixed `timeout_seconds` or tight `max_tool_calls` to review subagents**: Artificial timers and low tool caps prematurely cut off reasoning models and trigger `（超时收尾）` / `（预算用尽）`. Keep runtime predictable by **scoping what each agent inspects** (pre-sliced `.patch` files + 1-hop callers) while letting legitimate compilation and targeted tests run to completion.
- **Centralize build & test execution in the Main Agent ONLY**: Subagents remain pure static readers (preventing concurrent build-lock contention); the Main Agent runs targeted builds/tests once in Step 2 when verification is needed.
- **Never mutate the user's repository**: Do NOT edit, stage, or commit project files. Do NOT post comments to GitHub unless `POST_TO_GITHUB: 1` appears in the briefing AND the user explicitly asked to publish.

---

## Step 0: Run Pre-Flight Dossier Script (Via `bash`, Not 30s Skill Injection)

Run the pre-flight script once via `bash` (passing arguments via `SKILL_ARGS` so shell metacharacters and globs like `pkg/*` are never expanded; `bash` gives a 300s default timeout instead of skill rendering's 30s cap):

```bash
SKILL_ARGS='$ARGUMENTS' bash "${SKILL_DIR}/scripts/prep-pr.sh"
```

(If `$ARGUMENTS` contains single quotes, escape them properly before passing to `SKILL_ARGS`.)

If `REVIEW_STATUS: EMPTY_DIFF` appears in the output, report the message concisely and stop.

---

## Route A — `MODE: FAST` (Small PR / Small Re-Review, 0 Subagents)

When `MODE: FAST` is set (`<= 2` active files & `< 80` changed lines with no deleted guards, `--fast`, or small incremental re-review):

1. **Do NOT spawn subagents.** Review the inline patch directly (or if `INLINE_PATCH: OMITTED` appears, read the listed `.patch` / `INCREMENTAL_PATCH_FILE` paths via `read_file` without truncation).
2. If `ROUND: REREVIEW`, read `PRIOR_REVIEW_FILE` (if present) and `SUMMARY_FILE` first to audit every prior `R<N>-*` issue (`Fixed` / `Partially Fixed` / `Not Fixed` / `Rebuttal Accepted`) and check `INCREMENTAL_PATCH_FILE` for regressions.
3. Run a targeted build/test check if code behavior changed (following Step 2.2 below), apply the **Steelman Confidence Filter (`>= 80`)**, emit the Final Review Report, and complete **Step 3** state checkpointing.

---

## Route B — `MODE: MULTI_ANGLE` (Medium / Large / High-Risk PR)

### Step 1: Single-Turn Parallel Hunter Fan-Out (No Fixed Caps)

Read `SUMMARY_FILE` (plus `PRIOR_REVIEW_FILE` and `INCREMENTAL_PATCH_FILE` if `ROUND: REREVIEW`) if needed to partition files, then **in a SINGLE assistant message emit 2–3 parallel `task` calls** (`reasoning_effort: "medium"`, **leave `max_tool_calls` unset so no hunter hits `预算用尽`**):

- **`agent_type: "pr-logic-hunter"`**:
  - `context_files`: `[SUMMARY_FILE, DELETED_GUARDS_FILE (if present), top 2–3 highest-risk .patch files from manifest]`.
  - Prompt: Include `PR_TITLE`, `USER_FOCUS` (if any), `ROUND` mode, `WORKSPACE_DRIFT` status, and paths of remaining assigned `.patch` files in `DOSSIER_DIR/patches/`.
- **`agent_type: "pr-seam-hunter"`**:
  - `context_files`: `[SUMMARY_FILE, top 2–3 contract/interface-changing .patch files]`.
  - Prompt: Check 1-hop un-updated callers (at most 5 call sites per symbol) and signature/return-semantics drift across packages.
- **`agent_type: "pr-runtime-hunter"`**:
  - Spawn whenever the PR touches goroutines, locks, channels, `context`, I/O, DB/SQL, subprocesses, HTTP/auth, resource lifecycles, error-rollback paths, or tests (skip ONLY for pure docs/static-config PRs).
  - `context_files`: `[SUMMARY_FILE, top 2–3 runtime/concurrency/test .patch files]`.

> **Large PR Scope Guard (`ACTIVE_CHANGES > 15` files)**: Assign the **top 12–15 risk-ranked `.patch` files** in `manifest.tsv` for deep inspection and note unscanned low-risk peripheral files in the final report.

### Step 2: Main-Agent Steelman Disproof + Targeted Build/Test Substantiation

Once the parallel `task` calls return, **do NOT spawn another wave of subagents**. Act directly as **PR Author's Defense Counsel & Empirical Verifier**:

1. **Deduplicate & Source-Check**:
   - Merge duplicate candidates (prioritizing issues flagged independently by `>= 2` hunters).
   - Batch-read disputed source lines via `run_code` / `read_file`. If `WORKSPACE_DRIFT` is `YES`, inspect untouched lines at exact PR Head via `git show <HEAD_SHA>:<path>` so local branch differences never cause false positives.
2. **Targeted Build & Test Execution (`bash`, Allowed to Take Real Compile/Test Time)**:
   - When the PR modifies buildable code or tests (or when a `critical`/`high` candidate can be proven/disproven by compiling or running a test):
     - **Scope smartly**: Run targeted build/vet/tests on **changed packages or specific test cases** (e.g., `go build ./...`, `go vet ./pkg/foo/...`, `go test -race ./pkg/foo -run TestBar`, `zig build test`, `cargo check`), passing a generous `timeout` (e.g., `timeout: 600` seconds on `bash` when cold compilation or `-race` linking is heavy) so legitimate slow builds/tests are NEVER killed prematurely.
     - **Avoid multi-hour sweeps**: Do NOT run blind multi-hour full-repo E2E/benchmark suites or retry a failing test in a loop.
     - **Protect dirty/drifted workspaces**:
       - If `WORKSPACE_DRIFT: NO` (local tree already matches `HEAD_SHA` cleanly), run targeted build/tests directly.
       - If `WORKSPACE_DRIFT` is `YES` or `LOCAL_DIRTY`, run build/tests inside a self-cleaning detached worktree in a single `bash` call so the user's working tree stays untouched:
         ```bash
         WT="<DOSSIER_DIR>/wt"
         rm -rf "$WT"
         git worktree add --detach "$WT" <HEAD_SHA>
         trap 'git worktree remove --force "$WT" >/dev/null 2>&1 || rm -rf "$WT"' EXIT
         cd "$WT" && <targeted build/test command>
         ```
3. **Confidence Gate (`>= 80`)**:
   - Eliminate pre-existing issues in untouched code, intentional documented changes, upstream-guarded paths, and style/naming preferences.
   - **Report ONLY verified defects with `Confidence >= 80`** (`90–100` = confirmed by build/test failure or undeniable code trace; `80–89` = verified broken caller contract or unhandled realistic boundary). Place ruled-out `< 80` candidates in the collapsed footer.

---

## Step 3: Commit Review Checkpoint (Only After Final Report Is Ready)

Once your review verdict is finalized (never before, so interrupted runs do not corrupt re-review state), persist `<HEAD_SHA>` to `<DOSSIER_DIR>/last_head_sha` and save your final report (including all `R<round>-*` issue IDs) to `<DOSSIER_DIR>/last_review.md` via one short `bash` call (writing strictly inside `/tmp/...`, never inside the repository).

---

## Final Review Report Format (Respond in User's Language, Default Chinese)

Read and strictly follow the canonical Markdown templates in [templates.md](references/templates.md):

- **Stable Issue IDs**: Number confirmed findings as `R<round>-<C|H|M|L><n>` (`R1-H1`, `R1-M1`, `R1-L1` on initial review; `R2-H1` for new regressions introduced in round 2).
- **Initial Review (`ROUND: INITIAL`)**: Use **Template 2** from [templates.md](references/templates.md) (verdict header, `Critical/High/Medium` cards with `file:line`, trigger scenario, code/test evidence, and minimal fix, `<= 3` `Low` items, plus collapsed verification & ruled-out `< 80` candidates).
- **Re-Review (`ROUND: REREVIEW`)**: Use **Template 4** from [templates.md](references/templates.md) (audit every prior open issue ID from `PRIOR_REVIEW_FILE` / PR comments in the resolution table, report only new regressions introduced in `<prev_sha>..<head_sha>`, and stop raising new low-severity nitpicks on untouched lines from round 3 onward).
- **GitHub Comments (`POST_TO_GITHUB: 1`)**: When the user explicitly asks to post to GitHub, reuse the exact same rendered template and link code locations with full commit SHA (`https://github.com/<owner>/<repo>/blob/<full_head_sha>/<path>#L<start>-L<end>`).

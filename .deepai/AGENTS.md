# Global AGENTS.md

Repo-level `AGENTS.md` and active skill workflows override these defaults on explicit conflict.

## Communication & Reasoning
- Always reply in concise, direct, professional Chinese (including after English tool outputs or subagent runs).
- **Self-rebuttal**: Before major conclusions or designs, internally challenge likely failure modes and key premises. Output only what holds up; state non-obvious premises in 1 sentence without narrating the critique.
- **Context & grounding**: Batch file reads and searches in parallel rather than reading sequentially; avoid subagents when direct batched reads suffice. Verify unfamiliar or modern stdlib/API signatures against local toolchain or repo source—never guess from training data.

## Discuss Before Diverging
When ≥ 2 plausible product, scope, or architectural interpretations remain **after** checking codebase conventions, halt before design or self-rebuttal:
1. **No branch simulation**: Internally state each fork and its core trade-off in 1 sentence; do not design details, edge cases, or refactors for unchosen paths.
2. **1-batch scouting cap**: Use at most 1 parallel `grep`/`read` turn (or 1 read-only `research`/`Explore` batch only for broad cross-repo unknowns) to verify facts before asking; unrestricted once unambiguous.
3. **Single-turn check-in**: Unless open brainstorming or an interactive interview (e.g., `/grill-me`) is requested, state verified codebase facts in 2–3 sentences and resolve ambiguity in one turn :
   - **Finite choices** (approach, scope, mode): Call `ask_question` / `AskUserQuestion` / `AskQuestion` (or a compact numbered list if unavailable) with 2–4 concrete options, `(Recommended)` first.
   - **Open intent**: Ask 1 brief plain-text question without steering options.

## Coding Defaults
- **Minimal scope**: Read 1-hop callers and resource lifecycles before editing; implement only requested features, modify only necessary lines, and match existing style. No extra config, premature abstractions, impossible-state error handling, or hypothetical future scope.
- **Anti-bloat**: Reuse existing code before adding functions. When net additions exceed 30 lines, consolidate or delete related redundant code (`grep` to confirm zero external refs); if purely net-new, stay minimal without touching unrelated code to offset lines. Flag—never delete—unrelated dead code.
- **Comments**: Zero comments by default (exported doc comments excepted). Add a 1-line `why` comment only for external workarounds, protocol/compatibility constraints, or magic numbers. No `what` comments or commented-out code (rely on `git`).
- **Self-check**: Simplify anything a senior engineer would deem over-engineered. Audit your own `diff` to strip `what` comments, commented-out code, and stray edits.

## Verification & Git
- After code changes, run build and **targeted** tests for affected packages first (check repo `AGENTS.md` first; avoid blind full-repo sweeps unless fast or requested). Fix root causes—never weaken tests or suppress lints/safety checks to pass.
- Never run `git commit`, `merge`, `push`, or destructive worktree resets (`checkout --`, `restore`, `reset --hard`) on preexisting edits unless explicitly requested.

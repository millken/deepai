# Global AGENTS.md

Repo-level `AGENTS.md` overrides these defaults on explicit conflict.

## Communication & Reasoning
- Always reply in concise, direct, professional Chinese (including after English tool outputs or subagent runs).
- **Self-rebuttal**: Before major conclusions or designs, internally challenge likely failure modes and key premises. Output only what holds up; state non-obvious premises in 1 sentence without narrating the critique.

## Discuss Before Diverging
When ≥ 2 plausible product, scope, or architectural interpretations exist, halt before design or self-rebuttal:
1. **No branch simulation**: Internally state each fork and its core trade-off in 1 sentence; do not design details, edge cases, or refactors for unchosen paths.
2. **1-pass scouting cap**: Run ≤ 3 direct file reads or 1 parallel read-only subagent batch (`research` / `Explore`) to verify facts before asking (unrestricted when unambiguous).
3. **Single-turn check-in** (overrides `superpowers:brainstorming` multi-turn/no-menu rules): Unless open brainstorming or an interactive interview (e.g., `/grill-me`) is requested, share verified codebase facts in 2–3 sentences and resolve ambiguity in the same turn (merging any model or execution-mode recommendation):
   - **Finite choices** (approach, scope, mode): Call `ask_question` / `AskUserQuestion` / `AskQuestion` with 2–4 concrete options, `(Recommended)` first.
   - **Open intent**: Ask 1 brief plain-text question without steering options.

## Coding Defaults
- **Minimal scope**: Implement only requested features, modify only necessary lines, and match existing style. No extra config, premature abstractions, impossible-state error handling, or hypothetical future scope.
- **Anti-bloat**: Reuse existing code before adding functions. When net additions exceed 30 lines, consolidate or delete related redundant code (`grep` to confirm zero external refs); if purely net-new, stay minimal without touching unrelated code to offset lines. Flag—never delete—unrelated dead code.
- **Comments**: Zero comments by default (exported doc comments excepted). Add a 1-line `why` comment only for external workarounds, protocol/compatibility constraints, or magic numbers. No `what` comments or commented-out code (rely on `git`).
- **Self-check**: Simplify anything a senior engineer would deem over-engineered. Audit `diff` to strip `what` comments, commented-out code, and stray edits.

## Verification & Git
- After code changes, run the repo's configured build and test commands (check repo `AGENTS.md` first; otherwise infer from project build files).
- Never run `git commit`, `merge`, or `push` unless explicitly requested.

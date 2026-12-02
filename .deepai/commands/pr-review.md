---
description: Review a GitHub Pull Request diff and CI status
---
Adversarially review Pull Request $ARGUMENTS directly in your own context (read-only: do NOT edit files, stage, or commit):

1. Fetch context via `bash`: `gh pr view $ARGUMENTS`, `gh pr checks $ARGUMENTS`, and `gh pr diff $ARGUMENTS`. Read surrounding lines or callers only where the diff alone cannot settle a question (prefer batching multi-symbol `grep` + `read_file` ranges in `run_code` with `Promise.all` when available).
2. Focus on defects introduced or left unfixed by THIS PR: logic errors, edge cases (nil/empty/zero/boundary), error paths, concurrency hazards, security vulnerabilities, resource leaks, and missing test coverage. Ignore pre-existing issues in untouched code and style/taste preferences.
3. Every reported issue MUST state `file:line` and a concrete failure scenario (`specific input/state → wrong output/behavior`). Do not invent issues if none hold up.
4. Report overall risk, blocking issues (`critical` / `high` / `medium`), and at most 3 minor `low` issues.

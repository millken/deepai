---
description: Review a GitHub Pull Request diff and CI status
---
Review Pull Request $ARGUMENTS:
1. Run `gh pr view $ARGUMENTS` and `gh pr diff $ARGUMENTS` via `bash`.
2. Check CI status with `gh pr checks $ARGUMENTS`.
3. Adversarially inspect the diff for correctness bugs, race conditions, security issues, and missing tests.
4. Summarize blocking issues (critical/high/medium) separately from minor nits.

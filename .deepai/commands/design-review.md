---
description: Perform an independent adversarial design review of a proposed plan or architecture
---
Adversarially review the proposed design or plan directly in your own context (read-only: do NOT edit, create, or delete files): $ARGUMENTS

1. Verify every cited file path, type, function, and constant against the actual codebase (`read_file` / `grep` / `code_map`, batching multi-symbol lookups via `run_code` when available) — do not trust paraphrased identifiers or assumed defaults.
2. Check whether the plan solves the stated problem without scope creep or over-engineering, and whether acceptance criteria are falsifiable (concrete observable outcomes, not vague claims).
3. Probe for interface mismatches, unhandled failure/rollback paths, concurrency hazards, and missing test files.
4. Every finding MUST cite `file:line` (where applicable) and a concrete failure scenario: if implemented as written, what observable behavior breaks or falls short. Skip style or taste preferences; pass cleanly if no concrete scenario holds.

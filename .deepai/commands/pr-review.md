---
description: Multi-angle adversarial PR review (via code-review plugin)
argument-hint: [pr-number-or-url] [focus-notes]
---
Immediately invoke the `skill` tool with `name: "pr-review"` and `arguments: "$ARGUMENTS"`, then execute the loaded `pr-review` workflow end-to-end. Operate strictly read-only on repository files (never edit, stage, or commit).

---
description: Run bounded multi-angle adversarial PR review (/code-review:pr <PR> [--fast|--deep|--rereview])
argument-hint: [pr-number-or-url] [--fast|--deep|--rereview] [focus-notes]
---
Immediately invoke the `skill` tool with `name: "pr-review"` and `arguments: "$ARGUMENTS"`, then execute the loaded `pr-review` workflow end-to-end. Operate strictly read-only on repository files (never edit, stage, or commit).

---
description: Single-pass multi-angle PR side-effect review (/code-review:pr <PR-or-range> [--rereview] [focus-notes])
argument-hint: "[pr-number-or-url-or-range] [--rereview] [focus-notes]"
---
Immediately invoke the `skill` tool with `name: "pr-review"` and `arguments: "$ARGUMENTS"`, then execute the loaded `pr-review` workflow in a single unified pass without spawning `task` subagents (strictly read-only on repository files).

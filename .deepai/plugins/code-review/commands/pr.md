---
description: Single-pass PR review and module production audit (/code-review:pr <#pr[,#pr2...|-#prN]|range|module-path> [待审查|待复审[n]|待终审|--audit] [--comment] [focus-notes])
argument-hint: "[#pr[,#pr2...|-#prN] | url | range | module-path] [待审查|待复审[n]|待终审|--audit] [--comment] [focus-notes]"
---
Immediately invoke the `skill` tool with `name: "pr-review"` and `arguments: "$ARGUMENTS"`, then execute the loaded `pr-review` workflow in a single unified pass without spawning `task` subagents (strictly read-only on repository files, no unrequested GitHub publishing).

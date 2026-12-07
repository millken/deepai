---
description: Single-pass PR review and module production audit (/code-review:pr <#pr[,#pr2...|-#prN]|range|module-path> [待审查|待复审[n]|待终审|--audit] [--comment] [focus-notes])
argument-hint: "[#pr[,#pr2...|-#prN] | url | range | module-path] [待审查|待复审[n]|待终审|--audit] [--comment] [focus-notes]"
---
Execute a single-pass review for: `$ARGUMENTS`

In your **VERY FIRST tool turn**, emit these calls together in one batch (do NOT spend a separate turn loading the skill before running `prep-pr.sh`, and do NOT call `task` or `todo_write`):
1. `skill` with `name: "pr-review"` and `arguments` set verbatim to the target text above (plus the repo's language `skill` such as `zig` or `golang` if available and not yet active).
2. `bash` running `prep-pr.sh` with `SKILL_ARGS` set verbatim to the target text above:
   `P=".deepai/plugins/code-review/skills/pr-review/scripts/prep-pr.sh"; [ -f "$P" ] || P="$HOME/.deepai/plugins/code-review/skills/pr-review/scripts/prep-pr.sh"; SKILL_ARGS=... bash "$P"`

Then follow the loaded `pr-review` workflow from Step 2 onward (strictly read-only on repository files; only post to GitHub when `POST_TO_GITHUB: 1`).

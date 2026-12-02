---
name: update-instructions
description: "Use when the user asks to review or update AGENTS.md based on project memory in .deepai/MEMORY.md. Reads .deepai/MEMORY.md, generates a diff preview of proposed instructions, and applies changes only after explicit confirmation."
---

# Update Instructions

Promote durable preferences and conventions from `.deepai/MEMORY.md` into `AGENTS.md` (project `./AGENTS.md` or global `$HOME/.deepai/AGENTS.md`), with a confirm-before-write loop.

## 1. Read the project memory

Read `.deepai/MEMORY.md` using `memory_file` (`action="read"`) or `read_file`.

- If `.deepai/MEMORY.md` does not exist or is empty, tell the user and stop (they can capture lessons with `/learn [message]` first).
- Collapse duplicate or overlapping notes into concise, durable rules. Skip one-off task notes or transient workarounds that do not belong in `AGENTS.md`.

## 2. Read the current instructions

Determine the target `AGENTS.md` (`./AGENTS.md` for repo-specific rules, or `$HOME/.deepai/AGENTS.md` for cross-project user preferences; ask if ambiguous). Read the target file. If it does not exist, say so and ask whether to create it — never silently start one.

## 3. Generate the diff preview

```
## Proposed Changes (<target path>)

### New
+ [instruction] (from: <section/note in .deepai/MEMORY.md>)

### Already Exists
= [instruction]

### Conflicts
- [old instruction]
+ [new instruction] (from: <section/note in .deepai/MEMORY.md>)
```

Group related conventions into coherent sections. Preserve hand-written sections that do not conflict.

## 4. Confirm, then apply

- Never write to `AGENTS.md` without explicit user confirmation.
- After applying: if the user keeps a repo master for `$HOME/.deepai/AGENTS.md` (dotfiles-style deployment), remind them to sync the change back — the edited file is the deployment copy.
- Optionally ask whether to prune any redundant entries from `.deepai/MEMORY.md` once promoted, and only update `.deepai/MEMORY.md` after confirmation.

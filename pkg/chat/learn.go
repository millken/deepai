package chat

import (
	"context"
	"fmt"
	"strings"
)

var learnAllowedTools = []string{
	"memory_file",
	"read_file",
	"glob",
	"grep",
	"code_map",
	"recall_output",
	"ask_clarification",
}

const learnBasePrompt = `Update the project memory file (.deepai/MEMORY.md) using the memory_file tool.

Rules:
- First call memory_file with action="read" to inspect the current .deepai/MEMORY.md before writing.
- Record ONLY durable, reusable project-level knowledge: build/test/lint commands, repository conventions, architectural invariants, non-obvious gotchas, and repeated mistakes or user corrections to avoid in future turns.
- Never record secrets/tokens, one-off task progress, transient line numbers, or generic coding advice.
- Deduplicate and merge cleanly: use action="append" when adding a genuinely new entry, and action="replace" (old_text/new_text) when updating or consolidating an existing note so unrelated sections are never dropped. Use action="write" only when initializing an empty file or reorganizing the entire document, and always preserve all unrelated existing sections verbatim (never pass blank or partial content). Keep entries terse under short Markdown headings.
- Do not modify any other project files. If nothing is worth adding or updating, do not call memory_file to write; briefly report what was added, updated, or skipped in the user's language.`

func buildLearnSystemPrompt(args string) string {
	if strings.TrimSpace(args) == "" {
		return learnBasePrompt + "\n\nNo explicit note was given: review this conversation history and distill durable project lessons — especially exact test/build invocations that worked, user corrections, and mistakes the assistant made or had to fix. If nothing in the conversation is worth keeping across sessions, leave .deepai/MEMORY.md unchanged and say so briefly."
	}
	return learnBasePrompt + "\n\nFocus on recording the durable rule or lesson stated in the user's /learn message (use read_file/grep only if needed to verify an exact path or command)."
}

func buildLearnUserMessage(args string) string {
	if note := strings.TrimSpace(args); note != "" {
		return "/learn " + note
	}
	return "/learn"
}

func (r *ChatRepl) handleLearnCommand(parentCtx context.Context, args string) {
	if strings.TrimSpace(args) == "" && (r.sess == nil || len(r.sess.Messages) == 0) {
		r.ui.Info("  No conversation history to distill yet. Usage: /learn [message]")
		return
	}

	prevPlanMode := r.planMode
	prevLastPlan := r.lastPlanFile
	prevTurnPrompt := r.turnSystemPrompt
	prevKeepRO := r.keepReadOnlyOnPlanExit
	prevDisableEnterPlan := r.disableEnterPlan
	prevTools := r.cfg.ToolRegistry
	prevToolSearch := r.cfg.ToolSearch
	defer func() {
		r.planMode = prevPlanMode
		r.lastPlanFile = prevLastPlan
		r.turnSystemPrompt = prevTurnPrompt
		r.keepReadOnlyOnPlanExit = prevKeepRO
		r.disableEnterPlan = prevDisableEnterPlan
		r.cfg.ToolRegistry = prevTools
		r.cfg.ToolSearch = prevToolSearch
		r.ui.SetStatus(r.currentModel, r.planMode)
	}()

	if prevTools != nil {
		r.cfg.ToolRegistry = prevTools.RestrictTo(learnAllowedTools)
	}
	r.cfg.ToolSearch = false
	r.planMode = false
	r.disableEnterPlan = true
	r.keepReadOnlyOnPlanExit = false
	r.turnSystemPrompt = buildLearnSystemPrompt(args)

	userMsg := buildLearnUserMessage(args)
	r.turn++
	turnErr := r.runTurnWithSignal(parentCtx, func(ctx context.Context) error {
		return r.runTurn(ctx, userMsg, nil, false)
	})
	if turnErr != nil {
		if turnErr.cancelled {
			r.ui.RenderInterrupted()
			return
		}
		r.ui.Info(fmt.Sprintf("  Error: %v", turnErr))
	}
}

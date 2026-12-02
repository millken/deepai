package chat

import (
	"context"
	"fmt"
	"strings"
)

const grillMeBasePrompt = `Interview me relentlessly about every aspect of this plan until we reach a shared understanding.

Rules:
- Walk down each branch of the design tree, resolving dependencies between decisions one by one.
- Ask ONE focused question at a time via ask_clarification. For finite choices, pass concrete options and state your recommended choice with the key trade-off; for open-ended questions, ask without options.
- If a question can be answered by exploring the codebase, inspect the codebase first (read_file, grep, glob, code_map) instead of asking me.
- Stay read-only — do not write or edit project files during the interview.
- Once all major design branches and open questions are resolved, call write_plan to save the converged plan (problem/goal, resolved decisions and rationale, scope boundaries, files/approach, edge cases, and verification), then call exit_plan_mode for approval.`

func buildGrillMePrompt(args string) string {
	topic := strings.TrimSpace(args)
	if topic == "" {
		return grillMeBasePrompt + "\n\nIf a plan, design, or task has already been discussed in this conversation, grill me on it; otherwise use ask_clarification to ask what plan or feature I want to design."
	}
	return grillMeBasePrompt + "\n\nTopic / plan to grill:\n" + topic
}

func (r *ChatRepl) handleGrillMeCommand(parentCtx context.Context, args string) {
	r.planMode = true
	r.ui.SetStatus(r.currentModel, r.planMode)
	r.ui.Info("  Grill-me interview started (plan mode, read-only). Use /run to exit.")

	prompt := buildGrillMePrompt(args)
	r.turn++
	turnErr := r.runEpisode(parentCtx, prompt, func(ctx context.Context) error {
		return r.runTurn(ctx, prompt, nil, false)
	})
	if turnErr != nil {
		if turnErr.cancelled {
			r.ui.RenderInterrupted()
			return
		}
		r.ui.Info(fmt.Sprintf("  Error: %v", turnErr))
	}
}

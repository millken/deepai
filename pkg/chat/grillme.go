package chat

import (
	"context"
	"fmt"
	"strings"
)

const grillMeBasePrompt = `Interview the user relentlessly about every aspect of this plan until reaching a shared understanding.

Rules:
- Walk down each branch of the design tree, resolving dependencies between decisions one by one.
- Ask ONE focused question at a time via ask_clarification. For finite choices, pass concrete options and state your recommended choice with the key trade-off; for open-ended questions, ask without options.
- If a question can be answered by exploring the codebase, inspect the codebase first (read_file, grep, glob, code_map) instead of asking the user.
- Stay read-only — do not write or edit project files during the interview.
- Once all major design branches and open questions are resolved, call write_plan to save the converged plan (problem/goal, resolved decisions and rationale, scope boundaries, files/approach, edge cases, and verification), then call exit_plan_mode for approval.
- After exit_plan_mode is approved, summarize the finalized plan and stop — wait for the user's next message to begin implementation.`

func buildGrillMeSystemPrompt(args string) string {
	if strings.TrimSpace(args) == "" {
		return grillMeBasePrompt + "\n\nIf a plan, design, or task has already been discussed in this conversation, grill the user on it; otherwise use ask_clarification to ask what plan or feature they want to design."
	}
	return grillMeBasePrompt
}

func buildGrillMeUserMessage(args string) string {
	if topic := strings.TrimSpace(args); topic != "" {
		return "/grill-me " + topic
	}
	return "/grill-me"
}

func (r *ChatRepl) clearGrillMeState() {
	r.turnSystemPrompt = ""
	r.keepReadOnlyOnPlanExit = false
}

func (r *ChatRepl) handleGrillMeCommand(parentCtx context.Context, args string) {
	if !r.planMode {
		r.lastPlanFile = ""
	}
	r.planMode = true
	r.ui.SetStatus(r.currentModel, r.planMode)
	r.ui.Info("  Grill-me interview started (plan mode, read-only). Approve the plan or use /run to exit.")

	userMsg := buildGrillMeUserMessage(args)
	r.turnSystemPrompt = buildGrillMeSystemPrompt(args)
	r.keepReadOnlyOnPlanExit = true
	r.skipFactFeedback = true
	defer func() {
		r.skipFactFeedback = false
	}()

	r.turn++
	turnErr := r.runEpisode(parentCtx, userMsg, func(ctx context.Context) error {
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

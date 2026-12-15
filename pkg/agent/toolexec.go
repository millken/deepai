package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/subagent"
	"github.com/millken/deepai/pkg/tools"
	builtin "github.com/millken/deepai/pkg/tools/builtin"
)

// addSubagentUsage rolls a completed subagent's token consumption into the
// parent run's usage accumulator (M2-2 12b), so RunResult.Usage (TUI stats)
// and the parent's own token budget check (a.maxTokensBudget, above) include
// the full subagent tree, not just the parent's own LLM calls. Liberal in
// what it accepts: result.Data["subagent_usage"]'s value is the concrete
// *subagent.TokenUsage type populated by the task tool
// (pkg/tools/subagent.go), but a type switch keeps this robust rather than a
// hard cast. No-op when the key is absent, nil, or a different type.
func addSubagentUsage(dst *Usage, result models.ToolResult) {
	if dst == nil || len(result.Data) == 0 {
		return
	}
	raw, ok := result.Data["subagent_usage"]
	if !ok {
		return
	}
	switch v := raw.(type) {
	case *subagent.TokenUsage:
		if v == nil {
			return
		}
		dst.InputTokens += v.PromptTokens
		dst.OutputTokens += v.CompletionTokens
		dst.TotalTokens += v.TotalTokens
	}
}

func toolMessageContent(result models.ToolResult) string {
	s := result.Content
	if result.Error != "" {
		s = result.Error
	}
	// recall_output already capped its page. Skipping the store cap
	// keeps that page, including the next-offset notice, intact. The cap
	// inside the tool is what bounds a multi-megabyte recall.
	if result.ToolName == "recall_output" {
		return s
	}
	if len(s) > maxToolContentBytes {
		// Rune-safe: this string goes into runMessages, the next provider
		// request and the session database. A raw byte cut leaves a fragment
		// of a multi-byte rune at the seam — the session store here holds
		// rows that are not decodable UTF-8 because of exactly this line.
		s = truncateRuneSafe(s, maxToolContentBytes) +
			fmt.Sprintf("\n... [truncated: %d bytes total]", len(s))
	}
	return s
}

// appendToolResultMessage appends a tool result message to runMessages.
// Returns the new slice (append may reallocate).
func appendToolResultMessage(runMessages []models.Message, sessionID string, result models.ToolResult) []models.Message {
	return append(runMessages, models.Message{
		ID:         newMessageID("tool"),
		SessionID:  sessionID,
		Role:       models.RoleTool,
		Content:    toolMessageContent(result),
		ToolResult: &result,
		CreatedAt:  time.Now().UTC(),
	})
}

// offloadIfNeeded checks if a tool result exceeds the offload threshold.
// If so, it writes the full content to a file under offloadDir and replaces
// result.Content with a short ref plus a tail preview. The model reads the
// full body back with recall_output.
// Returns true if offload occurred. Errors during file write are logged but
// non-fatal — the result stays in-context (degraded but functional).
// A handler that set models.ToolDataNoOffload in Data opts its result out —
// for tools whose contract is delivering large content INTO context (code_map
// include_content), offloading would defeat the entire call; those handlers
// enforce their own output budget instead.
func (a *Agent) offloadIfNeeded(result *models.ToolResult, offloadDir string) bool {
	// Idempotent by design: each dispatch path offloads the instant its call
	// returns, so the tool_call_end event it emits carries the reference
	// header; handleResult then runs this again over the same result during
	// its bookkeeping pass. Report the earlier offload instead of redoing the
	// file write — or, worse, reporting "not offloaded" to the metrics.
	if v, ok := result.Data[models.ToolDataOffloaded].(bool); ok && v {
		return true
	}
	limit := a.offloadLimitForResult(result)
	if offloadDir == "" || limit <= 0 || len(result.Content) <= limit {
		return false
	}
	// recall_output exists to bring a stored body back into the prompt.
	// Name check as well as the flag: a wrapper that drops Data must not
	// turn the recall into another stub.
	if result.ToolName == "recall_output" {
		return false
	}
	if v, ok := result.Data[models.ToolDataNoOffload].(bool); ok && v {
		return false
	}
	// CallID is unique per invocation, making a safe filename.
	callID := result.CallID
	if callID == "" {
		callID = newMessageID("offload")
	}
	offloadPath := filepath.Join(offloadDir, callID+".txt")

	if err := os.MkdirAll(offloadDir, 0700); err != nil {
		a.logger.Warn("offload mkdir failed", "dir", offloadDir, "err", err)
		return false
	}
	if err := os.WriteFile(offloadPath, []byte(result.Content), 0644); err != nil {
		a.logger.Warn("offload write failed", "path", offloadPath, "err", err)
		return false
	}

	result.Content = buildOffloadedContent(result.Content, result.ToolName, offloadPath)
	if result.Data == nil {
		result.Data = map[string]any{}
	}
	result.Data[models.ToolDataOffloaded] = true
	return true
}

func (a *Agent) offloadLimit() int {
	if a == nil || a.offloadBytes == 0 {
		return offloadThresholdBytes
	}
	if a.offloadBytes < 0 {
		return 0
	}
	return a.offloadBytes
}

func (a *Agent) offloadLimitForResult(result *models.ToolResult) int {
	limit := a.offloadLimit()
	if (a == nil || a.offloadBytes == 0) &&
		result != nil &&
		result.ToolName == "run_code" &&
		result.Status != models.CallStatusFailed &&
		limit < maxToolContentBytes &&
		isMultiReadOnlyRunCode(result.Data) {
		return maxToolContentBytes
	}
	return limit
}

// buildOffloadedContent is the in-context replacement for an offloaded
// result. The header prefix and the saved path are stable: callers and the
// UI match on them. The body is only a short tail so a failure or an
// exit_code at the end of a command stays visible; the rest is fetched with
// recall_output.
func buildOffloadedContent(original, _, offloadPath string) string {
	lines := strings.Split(original, "\n")
	id := strings.TrimSuffix(filepath.Base(offloadPath), ".txt")

	var b strings.Builder
	fmt.Fprintf(&b, "[offloaded: full output (%d bytes, %d lines) saved to %s]\n",
		len(original), len(lines), offloadPath)
	fmt.Fprintf(&b, "ref: %s\n", id)
	b.WriteString("The body is not in this prompt. Call recall_output with this ref when you need it. Each call returns at most 64 KiB; pass the offset from a truncated result to continue.\n")
	if tail := offloadPreview(original); tail != "" {
		b.WriteString("--- tail ---\n")
		b.WriteString(tail)
		if !strings.HasSuffix(tail, "\n") {
			b.WriteString("\n")
		}
	}
	return b.String()
}

// offloadPreview keeps the end of a tool result: bash JSON puts exit_code
// last, and compiler errors usually land there too.
func offloadPreview(s string) string {
	const maxLines = 15
	const maxBytes = 800
	lines := strings.Split(s, "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	tail := strings.Join(lines, "\n")
	if len(tail) <= maxBytes {
		return tail
	}
	tail = tail[len(tail)-maxBytes:]
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	return tail
}

func newToolCallEvent(call models.ToolCall, result *models.ToolResult) *ToolCallEvent {
	event := &ToolCallEvent{
		ID:            call.ID,
		Name:          call.Name,
		Arguments:     cloneArguments(call.Arguments),
		ArgumentsText: formatToolArguments(call.Arguments),
		Status:        call.Status,
		RequestedAt:   formatEventTime(call.RequestedAt),
		StartedAt:     formatEventTime(call.StartedAt),
		CompletedAt:   formatEventTime(call.CompletedAt),
	}
	if result != nil {
		event.Result = cloneToolResult(result)
		event.ResultPreview = toolResultPreview(*result)
		event.Error = result.Error
		event.DurationMS = result.Duration.Milliseconds()
		if event.Status == "" {
			event.Status = result.Status
		}
		if event.CompletedAt == "" {
			event.CompletedAt = formatEventTime(result.CompletedAt)
		}
	}
	return event
}

func newToolEventFromResult(call models.ToolCall, result models.ToolResult) *ToolCallEvent {
	return newToolCallEvent(call, &result)
}

func cloneArguments(args map[string]any) map[string]any {
	if len(args) == 0 {
		return nil
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		out[k] = v
	}
	return out
}

func cloneToolResult(result *models.ToolResult) *models.ToolResult {
	if result == nil {
		return nil
	}
	copyResult := *result
	if len(result.Data) > 0 {
		copyResult.Data = make(map[string]any, len(result.Data))
		for k, v := range result.Data {
			copyResult.Data[k] = v
		}
	}
	return &copyResult
}

func formatToolArguments(args map[string]any) string {
	if len(args) == 0 {
		return ""
	}
	raw, err := json.MarshalIndent(args, "", "  ")
	if err != nil {
		return ""
	}
	return string(raw)
}

func toolResultPreview(result models.ToolResult) string {
	content := strings.TrimSpace(result.Content)
	if content == "" {
		content = strings.TrimSpace(result.Error)
	}
	if content == "" && len(result.Data) > 0 {
		raw, err := json.Marshal(result.Data)
		if err == nil {
			content = string(raw)
		}
	}
	content = strings.ReplaceAll(content, "\n", " ")
	if len(content) > 240 {
		return truncateRuneSafe(content, 240) + "..."
	}
	return content
}

func formatEventTime(ts time.Time) string {
	if ts.IsZero() {
		return ""
	}
	return ts.UTC().Format(time.RFC3339Nano)
}

// runOneTool executes a single tool call with the standard sandbox/thread/UI
// context plumbing and normalizes errors into a Failed ToolResult so callers
// can treat success and failure uniformly.
func (a *Agent) runOneTool(ctx context.Context, sessionID string, call models.ToolCall) models.ToolResult {
	toolStarted := time.Now().UTC()
	toolCtx := tools.WithSandbox(ctx, a.sandbox)
	toolCtx = tools.WithThreadID(toolCtx, sessionID)
	if tools.ReadTrackerFromContext(toolCtx) == nil {
		toolCtx = tools.WithReadTracker(toolCtx, a.readTracker)
	}
	if tools.WorkDirFromContext(toolCtx) == "" && a.workDir != "" {
		toolCtx = tools.WithWorkDir(toolCtx, a.workDir)
	}
	// Nested-execution mirror (run_code): capture the CURRENT registry and
	// concurrency cap at call time, so plan mode swaps and subagent allowlists
	// seen by a nested tools.<name> are whatever a.tools holds right now.
	if a.tools != nil {
		toolCtx = tools.WithDispatch(toolCtx, &tools.Dispatch{Registry: a.tools, MaxConcurrency: a.maxToolConcurrency})
	}
	// run_code only: surface each nested call as a ParentID child event
	// (§7.2 Phase 2). The sink adapts onto a.emit — non-blocking and
	// lock-guarded, safe from the engine's batch worker goroutines.
	if call.Name == "run_code" {
		toolCtx = tools.WithNestedEventSink(toolCtx, a.nestedEventSink(sessionID, call.ID))
	}
	// Window-aware handlers (code_map include_content) size their output
	// budget against the actual model window instead of a global constant —
	// a 1M-window model can afford a far larger pull than a 128k one.
	if a.contextWindow > 0 {
		toolCtx = tools.WithContextWindow(toolCtx, a.contextWindow)
	}
	if a.userInteraction != nil {
		toolCtx = tools.WithUserInteraction(toolCtx, a.userInteraction)
	}
	result, err := a.tools.Execute(toolCtx, call)
	if err != nil {
		err = normalizeRunError(ctx, err, a.requestTimeout)
		// H1: preserve the tool's own result.Data (e.g. the task tool sets
		// Data["subagent_usage"] on its timed-out/cancelled/failed branches
		// before returning an error) instead of discarding it along with the
		// rest of the original result — otherwise addSubagentUsage never
		// sees a failed subagent's token consumption.
		result = models.ToolResult{
			CallID:      call.ID,
			ToolName:    call.Name,
			Status:      models.CallStatusFailed,
			Error:       err.Error(),
			Data:        result.Data,
			CompletedAt: time.Now().UTC(),
		}
	}
	result.Duration = time.Since(toolStarted)
	if result.CompletedAt.IsZero() {
		result.CompletedAt = time.Now().UTC()
	}
	return result
}

// toolBatchState holds the per-batch bookkeeping that Run()'s parallel and
// serial tool-execution paths used to duplicate: usage rollup, offload,
// message-history append, Phase-0 metrics, AgentEventToolResult/
// ToolCallEnd emission, and circuit-breaker observation. handleResult
// applies all of it, in the exact order both paths relied on: addSubagentUsage
// → offloadIfNeeded → appendToolResultMessage → metrics record →
// AgentEventToolResult/ToolCallEnd emission → breaker.observe. One
// implementation, two call sites — mirroring the "one implementation, two
// call sites" toolCallBreaker.observe's own doc comment already promises for
// just the breaker slice of this.
//
// Path-specific bookkeeping stays at the call site and is NOT covered here:
// parallel's upfront start-event emission, wg/results indexing, and cap-
// refusal pre-fill; serial's inline execution, per-call ctx.Err check, and
// the skill Data["system_prompt"] special-case. Those differ enough between
// the two paths (goroutine fan-out vs. inline sequential execution) that
// folding them into this struct would cost the simpler path the complexity
// of the other for no shared benefit.
type toolBatchState struct {
	a   *Agent
	ctx context.Context

	sessionID string
	turn      int
	breaker   *toolCallBreaker
	usage     *Usage
	emit      func(AgentEvent)

	// runMessages is the batch's working copy of Run's canonical message
	// history. Call sites read it back (b.runMessages) after the fatal path
	// and after the whole batch to keep their own local variable in sync —
	// it is not returned per-call because handleResult's callers also need
	// it for other purposes within the loop (e.g. indexing the
	// just-appended message for its ID).
	runMessages []models.Message

	// batchClean tracks whether every call in the batch passed validation;
	// finishBatch only resets the breaker's global consecutive-failure
	// counter if this stayed true for the whole batch.
	batchClean bool

	// pendingHints accumulates breaker hint messages during the batch; they
	// are appended to runMessages only after the batch's last tool result
	// (via finishBatch, or flushPendingHints on a fatal/early-return path)
	// so a hint (RoleHuman) never lands between the assistant tool_calls
	// message that started this batch and any of its tool results (M1-7).
	pendingHints []models.Message
}

// newToolBatchState starts a new batch's bookkeeping, seeded with the
// canonical runMessages as of the top of this batch (a.k.a. Run's local
// runMessages variable at the point the batch begins). ctx is Run's own
// context (NOT the per-call dispatchCtx) — it is only ever used to rebuild
// a.turnInjection (buildTurnInjection takes a ctx to thread into the memory
// service), which must happen on the Run goroutine regardless of which
// per-call ctx a tool itself executed under.
func newToolBatchState(ctx context.Context, a *Agent, sessionID string, turn int, breaker *toolCallBreaker, usage *Usage, emit func(AgentEvent), runMessages []models.Message) *toolBatchState {
	return &toolBatchState{
		a:           a,
		ctx:         ctx,
		sessionID:   sessionID,
		turn:        turn,
		breaker:     breaker,
		usage:       usage,
		emit:        emit,
		runMessages: runMessages,
		batchClean:  true,
	}
}

// handleResult applies the shared per-result bookkeeping for one (call,
// result) pair. It deliberately does NOT report the call's completion to the
// UI — that is emitToolCallEnd's job, called by each dispatch path as its own
// call lands, because this runs in batch order and only after the whole batch
// has finished.
//
// By the time this returns, the observation's hints are already folded into
// b.pendingHints and b.batchClean is already updated — callers only need to
// react to the returned obs.fatalErr. Fatal-path choreography (append
// whatever remaining tool_results the rest of the batch needs, THEN flush
// pendingHints, THEN emit+return the fatal error) is deliberately left to
// the caller via appendRemaining/appendSynthesizedFailures + flushPendingHints
// below: the parallel path already has computed results for the rest of the
// batch (its goroutines ran before the observation loop even starts), the
// serial path has none and must synthesize placeholders, and unifying those
// two shapes at this layer would cost the cheaper path the complexity of the
// more expensive one for no benefit.
func (b *toolBatchState) handleResult(call models.ToolCall, result models.ToolResult) breakerObservation {
	// "skill" and "todo_write" mutate Agent-level state (active skill /
	// system prompt, the todo list) that must survive to the model's NEXT
	// request in this Run and, when a session is carried, to the NEXT Run
	// too. This MUST live here rather than in either dispatch path
	// individually: hasParallelRun (react.go) is decided for the WHOLE
	// batch, and partitionToolCalls only carves a ParallelSafe=false call
	// like todo_write into its own SERIAL SEGMENT inside that batch — it
	// does not route the call through the serial dispatch path at all when
	// any other segment of the same batch is parallel. Before this fix, the
	// parallel dispatch path never even looked at result.ToolName, so a
	// todo_write (or skill) call sharing a batch with 2+ consecutive
	// parallel-safe calls (e.g. "mark step 2 done, then read these 3
	// files") had its result silently discarded: a.todos was never updated,
	// the write vanished with no error, and — worse, if a plan already
	// existed — the turn injection kept asserting the STALE plan on every
	// subsequent request. handleResult is the one place both the parallel
	// observation loop and the serial loop feed every (call, result) pair
	// through, in batch order, on the Run goroutine, so applying the side
	// effect here fixes both dispatch paths from one call site instead of
	// duplicating (and re-diverging) the logic in each.
	switch result.ToolName {
	case "skill":
		b.a.applySkillResult(b.ctx, b.sessionID, result, b.runMessages)
	case "todo_write":
		b.a.applyTodoResult(b.ctx, b.sessionID, result, b.runMessages)
	case "memory_file":
		b.a.applyMemoryFileResult(b.ctx, b.sessionID, result, b.runMessages)
	}

	addSubagentUsage(b.usage, result)
	offloaded := b.a.offloadIfNeeded(&result, b.a.offloadDir)
	b.runMessages = appendToolResultMessage(b.runMessages, b.sessionID, result)
	if b.a.metrics != nil {
		// M1.2: Enhanced metrics collection
		argsHash := computeArgsHash(call.Arguments)
		filePath := extractPathFromArgs(result.ToolName, call.Arguments)
		durationMs := result.Duration.Milliseconds()

		status := ""
		if result.Status == models.CallStatusFailed {
			status = string(models.CallStatusFailed)
		}
		metric := ToolResultMetric{
			Timestamp:   time.Now().UTC().Format(time.RFC3339),
			SessionID:   b.sessionID,
			Model:       b.a.model,
			AgentType:   string(b.a.agentType),
			Turn:        b.turn,
			ToolName:    result.ToolName,
			Status:      status,
			ResultBytes: len(result.Content),
			ArgsHash:    argsHash,
			Path:        filePath,
			Offloaded:   offloaded,
			DurationMs:  durationMs,
		}
		if result.ToolName == "run_code" {
			fillRunCodeMetrics(&metric, result.Data)
		}
		b.a.metrics.RecordToolResult(metric)
	}
	toolMessage := b.runMessages[len(b.runMessages)-1]
	b.emit(AgentEvent{
		Type:      AgentEventToolResult,
		MessageID: toolMessage.ID,
		Result:    &result,
		ToolEvent: newToolEventFromResult(call, result),
	})
	// AgentEventToolCallEnd is NOT emitted here: both dispatch paths emit it
	// themselves the moment their call returns (see emitToolCallEnd).

	// Edited-file attribution for the adversarial-review gate — like the
	// breaker below, both execution paths feed every executed pair through
	// this one site (fatal parallel tails go through appendRemaining's
	// mirror call).
	b.a.recordEditedFile(call, result)

	// Circuit-breaker bookkeeping — one implementation, both call sites feed
	// every (call, result) pair through in batch order (see
	// toolCallBreaker.observe for the combined repeat-call/validation logic).
	obs := b.breaker.observe(b.sessionID, call, result)
	if len(obs.hintMessages) > 0 {
		b.pendingHints = append(b.pendingHints, obs.hintMessages...)
	}
	if obs.validationFailure {
		b.batchClean = false
	}
	return obs
}

// emitToolCallEnd reports one finished tool call to the UI. Both dispatch
// paths call it the instant their call returns instead of leaving it to
// handleResult, because the parallel path's observation loop only starts
// after the WHOLE segment has drained: a call that finished in seconds kept
// rendering as "running" for as long as its slowest sibling took (an MCP call
// that returned in 2s sat behind an 18-minute subagent in the same batch,
// with nothing on screen to say otherwise). Everything order-sensitive —
// message append, breaker, side effects — still happens in batch order in
// handleResult; only this purely informational event moves.
//
// The event carries no MessageID, unlike the tool_result event handleResult
// emits: at this point the tool message does not exist yet. No consumer reads
// a MessageID off a tool_call_end.
//
// Callers MUST offload the result (offloadIfNeeded) before calling this, so
// the rendered preview is the "[offloaded: … saved to <path>]" reference
// rather than the head of a multi-megabyte payload. This event is the only
// one the TUI renders per finished call — it has no AgentEventToolResult
// case — so an offload notice that is not in here never reaches the screen.
func emitToolCallEnd(emit func(AgentEvent), running models.ToolCall, result models.ToolResult) {
	completed := running
	completed.Status = result.Status
	completed.CompletedAt = result.CompletedAt
	emit(AgentEvent{
		Type:      AgentEventToolCallEnd,
		ToolCall:  &completed,
		Result:    &result,
		ToolEvent: newToolEventFromResult(completed, result),
	})
}

// applySkillResult applies a completed "skill" tool call's cross-request
// side effects: replace whatever skill body is currently in the system
// prompt with the newly loaded one (dedup'd when it's the same skill's same
// body already applied — see bodyAlreadyApplied below) and, if the active
// skill actually changed, rebuild a.turnInjection immediately so the memory
// fence (activeSource = "skill:"+name) applies starting with the very next
// request. See handleResult's doc comment for why this is called from
// there instead of being duplicated across the two dispatch paths.
//
// 2026-09 fix: this used to only ever APPEND (a.AppendSystemPrompt), never
// remove, the previous body — so switching skills A -> B -> A within one
// Run left two copies of A's body in the system prompt (appliedSkillPrompt
// only remembers the LAST one applied, so the second A load didn't even
// register as a dup). The system prompt must carry at most one active
// skill's body at a time; removeAppliedSkillBody excises the previous one
// (by exact suffix match, not substring — see its own doc comment) before
// the new one is appended. The skill catalog itself is left untouched here
// (see removeAppliedSkillBody's doc comment for why it now stays resident).
func (a *Agent) applySkillResult(ctx context.Context, sessionID string, result models.ToolResult, runMessages []models.Message) {
	skillName, _ := result.Data["skill_name"].(string)
	loadedSkillPrompt := strings.TrimSpace(func() string { s, _ := result.Data["system_prompt"].(string); return s }())

	if loadedSkillPrompt != "" {
		if next, changed := upsertAppliedSkill(a.appliedSkills, skillName, loadedSkillPrompt); changed {
			prevApplied := a.appliedSkillPrompt
			a.removeAppliedSkillBody()
			if prevApplied != "" && a.appliedSkillPrompt != "" {
				a.appliedSkills = []appliedSkill{{name: skillName, prompt: loadedSkillPrompt}}
				a.AppendSystemPrompt(loadedSkillPrompt)
				a.appliedSkillPrompt = loadedSkillPrompt
			} else {
				a.appliedSkills = next
				combined := joinAppliedSkills(a.appliedSkills)
				a.AppendSystemPrompt(combined)
				a.appliedSkillPrompt = combined
			}
		}
	}
	if skillName == "" {
		return
	}
	activeSourceChanged := skillName != a.ActiveSkill()
	a.activeSkill.Store(skillName)
	if a.session != nil {
		a.session.activeSkill = skillName
		if loadedSkillPrompt != "" {
			a.session.appliedSkills = slices.Clone(a.appliedSkills)
			a.session.skillPrompt = joinAppliedSkills(a.session.appliedSkills)
		}
	}
	if activeSourceChanged {
		a.turnInjection = a.buildTurnInjection(ctx, sessionID, runMessages)
	}
}

// applyTodoResult applies a completed "todo_write" tool call's cross-request
// side effect: todo_write is a full-table replace (see
// pkg/tools/builtin/todo.go), so every SUCCESSFUL call fully replaces
// a.todos — unlike applySkillResult above there is no "did anything actually
// change" gate to check, because there is no cheaper no-op case to skip.
// result.Data["todos"] is only present on success (TodoWriteHandler returns
// no Data on a validation error, e.g. two in_progress items), so a rejected
// call leaves a.todos — and the injection — exactly as they were. See
// handleResult's doc comment for why this is called from there instead of
// being duplicated across the two dispatch paths.
func (a *Agent) applyTodoResult(ctx context.Context, sessionID string, result models.ToolResult, runMessages []models.Message) {
	todos, ok := result.Data["todos"].([]builtin.TodoItem)
	if !ok {
		return
	}
	a.todos = todos
	if a.session != nil {
		a.session.todos = todos
	}
	// Rebuild NOW so the model sees the plan it just wrote on the very next
	// request in THIS Run — otherwise it would only become visible at the
	// next Run (next REPL turn), defeating the point of writing it down
	// mid-task.
	a.turnInjection = a.buildTurnInjection(ctx, sessionID, runMessages)
}

func (a *Agent) applyMemoryFileResult(ctx context.Context, sessionID string, result models.ToolResult, runMessages []models.Message) {
	if updated, _ := result.Data["updated"].(bool); !updated {
		return
	}
	a.turnInjection = a.buildTurnInjection(ctx, sessionID, runMessages)
}

// appendRemaining appends already-computed results for the rest of a fatal
// PARALLEL batch: their tool.Execute calls already ran on other goroutines
// before the observation loop began (the whole batch runs concurrently
// before per-result observation starts), so real results exist and only
// need the usage-rollup + offload treatment handleResult gives normal
// results. Metrics/events are deliberately skipped for these, matching the
// original inline tail loop's documented scope: only the tool_result
// pairing invariant (every tool_use ID on the batch's assistant message
// needs a matching tool_result) is required for correctness here — plus
// edited-file attribution, because these edits really executed and the
// review gate must not under-report them. calls[i] pairs with results[i].
func (b *toolBatchState) appendRemaining(calls []models.ToolCall, results []models.ToolResult) {
	for i := range results {
		addSubagentUsage(b.usage, results[i])
		b.a.offloadIfNeeded(&results[i], b.a.offloadDir)
		if i < len(calls) {
			b.a.recordEditedFile(calls[i], results[i])
		}
		b.runMessages = appendToolResultMessage(b.runMessages, b.sessionID, results[i])
	}
}

// appendSynthesizedRefusals appends synthesized "not executed" placeholder
// results for calls that were never dispatched (circuit-breaker abort,
// budget-exhausted wrap-up refusal). One implementation for every refusal
// site so the tool_use/tool_result pairing invariant lives in one place; the
// per-site reason string is the only difference.
func appendSynthesizedRefusals(runMessages []models.Message, sessionID string, calls []models.ToolCall, reason string) []models.Message {
	for _, call := range calls {
		synthetic := models.ToolResult{
			CallID:      call.ID,
			ToolName:    call.Name,
			Status:      models.CallStatusFailed,
			Error:       reason,
			CompletedAt: time.Now().UTC(),
		}
		runMessages = appendToolResultMessage(runMessages, sessionID, synthetic)
	}
	return runMessages
}

// appendSynthesizedFailures appends synthesized "not executed" placeholder
// results for the rest of a fatal SERIAL batch. Unlike appendRemaining, the
// serial path never executed these calls, so there are no real results —
// only a placeholder is needed to keep every tool_use ID paired with a
// tool_result.
func (b *toolBatchState) appendSynthesizedFailures(remaining []models.ToolCall) {
	b.runMessages = appendSynthesizedRefusals(b.runMessages, b.sessionID, remaining,
		"not executed: batch aborted by circuit breaker")
}

// flushPendingHints appends any breaker hints accumulated so far to
// runMessages. Call ONLY after appendRemaining/appendSynthesizedFailures on
// a fatal or other early-return path (never before them) — a hint
// (RoleHuman) must never land between the assistant tool_calls message that
// started this batch and any of its tool results (M1-7).
//
// Idempotent by construction: pendingHints is cleared once appended, so a
// second call (e.g. a future early-return path that flushes and then still
// falls through to finishBatch) is a no-op instead of duplicating every hint
// message in runMessages.
func (b *toolBatchState) flushPendingHints() {
	if len(b.pendingHints) > 0 {
		b.runMessages = append(b.runMessages, b.pendingHints...)
		b.pendingHints = nil
	}
}

// finishBatch flushes pending hints and, if every call in the batch passed
// validation, resets the breaker's global consecutive-validation-failure
// counter. Call only on the clean end-of-batch path — the fatal path has
// its own append-then-flush choreography via flushPendingHints above.
func (b *toolBatchState) finishBatch() {
	b.flushPendingHints()
	if b.batchClean {
		b.breaker.resetOnCleanBatch()
	}
}

// toolSegment is a half-open run [start,end) of a batch that executes as a
// unit: concurrently when parallel, otherwise one call at a time.
type toolSegment struct {
	start, end int
	parallel   bool
}

// callParallelSafe fails closed: an unregistered tool is never assumed safe
// to run alongside anything else.
func (a *Agent) callParallelSafe(c models.ToolCall) bool {
	if a.tools == nil {
		return false
	}
	t := a.tools.Get(c.Name)
	return t != nil && t.ParallelSafe
}

// partitionToolCalls splits a batch into maximal runs of CONSECUTIVE
// parallel-safe calls, with every unsafe call standing alone.
//
// Requiring the whole batch to be parallel-safe meant one
// bash call alongside four task calls ran all five strictly sequentially —
// four subagents serialized by an unrelated command in the same turn.
// Partitioning restores concurrency where it is safe while preserving the
// batch's relative order exactly: segments run in order, so a call never
// moves ahead of or behind a neighbour it might depend on. Claude Code
// partitions identically (services/tools/toolOrchestration.ts,
// partitionToolCalls: "a single non-read-only tool, or multiple consecutive
// read-only tools").
func (a *Agent) partitionToolCalls(calls []models.ToolCall) []toolSegment {
	var segs []toolSegment
	for i, c := range calls {
		safe := a.callParallelSafe(c)
		if safe && len(segs) > 0 && segs[len(segs)-1].parallel && segs[len(segs)-1].end == i {
			segs[len(segs)-1].end = i + 1
			continue
		}
		segs = append(segs, toolSegment{start: i, end: i + 1, parallel: safe})
	}
	return segs
}

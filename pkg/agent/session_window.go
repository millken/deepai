package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/millken/deepai/pkg/llm"
	"github.com/millken/deepai/pkg/models"
)

// DefaultKeepFullTurns is the number of recent user turns sent verbatim.
// Older turns are left out of the provider request and consolidated by a
// background model into one session summary. The current turn counts as one
// of these ten; tool schemas travel on the request's tools field, not as
// another copy of the dialogue. Zero on AgentConfig disables the window
// (tests and one-shot callers). The REPL resolves an absent config value to
// this default.
const DefaultKeepFullTurns = 10

// metaSessionSummary marks the synthetic message that carries the session
// summary. It must not open a user turn: counting it would age or re-window
// the real dialogue around a message the model did not write.
const metaSessionSummary = "session_summary"

const sessionSummaryTimeout = 60 * time.Second

const sessionSummarySystemPrompt = `You consolidate older turns of a coding session into one session summary for the main model.
The summary replaces those turns in its prompt. Keep only what the next turns need:
- the user's goals and constraints
- files read or changed, with paths
- decisions and why
- unresolved errors, including the error text
- attempts that failed
Drop file dumps, repeated tool output, and chatter.
When a previous summary is included, merge the new turns into it. Do not drop an unresolved item unless a later turn resolved it.
Return only the summary text.`

// SessionSummarizer turns older dialogue into the session summary. The
// implementation is a separate model call and must not run on the
// interactive turn's critical path.
type SessionSummarizer interface {
	Summarize(ctx context.Context, previousSummary, transcript string) (string, error)
}

// sessionSummary is the consolidated text of user turns that have fallen
// out of the verbatim window. It is shared across the single-use Agents of
// one conversation (see SessionCarry) and is written from a background
// goroutine, so unlike the rest of the carry it has its own lock.
type sessionSummary struct {
	mu      sync.Mutex
	text    string
	covered int // user turns [0, covered) included in text
	flight  uint64
	nextID  uint64
}

func (s *sessionSummary) snapshot() (text string, covered int, busy bool) {
	if s == nil {
		return "", 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.text, s.covered, s.flight != 0
}

// begin starts a job that will cover user turns [0, boundary). It fails
// when a job is already running or the boundary is already covered, so two
// turns cannot publish over each other.
func (s *sessionSummary) begin(boundary int) (id uint64, previous string, ok bool) {
	if s == nil || boundary <= 0 {
		return 0, "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.flight != 0 || boundary <= s.covered {
		return 0, "", false
	}
	s.nextID++
	s.flight = s.nextID
	return s.flight, s.text, true
}

// complete publishes a job's summary. A stale id (the job was aborted, or a
// newer job holds the flight) is ignored so a slow model cannot overwrite a
// newer consolidation.
func (s *sessionSummary) complete(id uint64, text string, coveredTo int) bool {
	if s == nil || id == 0 {
		return false
	}
	text = strings.TrimSpace(text)
	if text == "" || coveredTo <= 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.flight != id || coveredTo < s.covered {
		return false
	}
	s.flight = 0
	s.text = text
	s.covered = coveredTo
	return true
}

func (s *sessionSummary) abort(id uint64) {
	if s == nil || id == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.flight == id {
		s.flight = 0
	}
}

// turnStarts lists the index of each message that opens a user turn.
func turnStarts(msgs []models.Message) []int {
	var starts []int
	for i, m := range msgs {
		if opensUserTurn(m) {
			starts = append(starts, i)
		}
	}
	return starts
}

// splitKept returns how many leading user turns fall outside the verbatim
// window and the messages that stay. keep <= 0 or a short transcript returns
// the messages unchanged and a zero boundary.
func splitKept(msgs []models.Message, keep int) (boundary int, kept []models.Message) {
	if keep <= 0 {
		return 0, msgs
	}
	starts := turnStarts(msgs)
	if len(starts) <= keep {
		return 0, msgs
	}
	boundary = len(starts) - keep
	return boundary, msgs[starts[boundary]:]
}

func messagesForTurns(msgs []models.Message, from, to int) []models.Message {
	starts := turnStarts(msgs)
	if from < 0 {
		from = 0
	}
	if to > len(starts) {
		to = len(starts)
	}
	if from >= to || len(starts) == 0 {
		return nil
	}
	end := len(msgs)
	if to < len(starts) {
		end = starts[to]
	}
	out := make([]models.Message, end-starts[from])
	copy(out, msgs[starts[from]:end])
	return out
}

// leadingSessionSummary extracts the body text of any leading session_summary
// messages (such as one persisted by /compact) and returns the remaining
// dialogue slice.
func leadingSessionSummary(msgs []models.Message) (string, []models.Message) {
	var parts []string
	leadIdx := 0
	for leadIdx < len(msgs) && msgs[leadIdx].Metadata[metaSessionSummary] == "true" {
		body := strings.TrimSpace(msgs[leadIdx].Content)
		if nl := strings.IndexByte(body, '\n'); nl >= 0 && strings.HasPrefix(body, "[Session summary") {
			body = strings.TrimSpace(body[nl+1:])
		}
		if body != "" {
			parts = append(parts, body)
		}
		leadIdx++
	}
	return strings.Join(parts, "\n\n"), msgs[leadIdx:]
}

// sessionSummaryMessage is RoleHuman on purpose. Both provider mappers drop
// a RoleSystem message that sits inside the message list; only
// ChatRequest.SystemPrompt becomes the system message. opensUserTurn ignores
// this message so it is not itself a user turn.
func sessionSummaryMessage(text string, covered, boundary int, summaryEnabled bool) models.Message {
	var b strings.Builder
	trimmed := strings.TrimSpace(text)
	if covered > 0 {
		fmt.Fprintf(&b, "[Session summary of user turns 1–%d. Later turns follow in full. This is a consolidation of the dialogue, not a new user request.]\n", covered)
		if trimmed != "" {
			b.WriteString(trimmed)
			b.WriteString("\n")
		}
	} else if trimmed != "" {
		b.WriteString("[Session summary of compacted earlier turns. Later turns follow in full. This is a consolidation of the dialogue, not a new user request.]\n")
		b.WriteString(trimmed)
		b.WriteString("\n")
	}
	if covered < boundary {
		if summaryEnabled {
			fmt.Fprintf(&b, "[User turns %d–%d are still being consolidated in the background and are not in this prompt.]\n", covered+1, boundary)
		} else {
			fmt.Fprintf(&b, "[User turns 1–%d are omitted from this prompt. Session summary is off.]\n", boundary)
		}
	}
	return models.Message{
		Role:     models.RoleHuman,
		Content:  b.String(),
		Metadata: map[string]string{metaSessionSummary: "true"},
	}
}

// promptViewForRequest is the transcript before the session window and the
// turn injection. Aging stays on only when the window is off. Inside the
// window the kept turns are sent verbatim, which is what the keep-window
// setting means; turns outside it are replaced by the session summary
// rather than by an aged stub.
func (a *Agent) promptViewForRequest(messages []models.Message) []models.Message {
	if a != nil && a.keepFullTurns > 0 {
		return messages
	}
	var cfg *AgingConfig
	window := 0
	if a != nil {
		cfg = a.aging
		window = a.contextWindow
	}
	return buildPromptView(messages, cfg, window)
}

// providerTranscriptView is the message list a request sends, minus the
// trailing turn injection and minus in-window pressure trimming.
// compactOnOverflow uses sentTranscript so a compaction is accepted only
// when it shrinks the bytes that were actually sent.
func (a *Agent) providerTranscriptView(messages []models.Message) []models.Message {
	view := a.promptViewForRequest(messages)
	if a != nil && a.keepFullTurns > 0 {
		view = a.windowPromptView(view)
	}
	return view
}

// sentTranscript is the provider message list before the turn injection,
// including the in-window trim applied when that view is over the
// compaction threshold.
func (a *Agent) sentTranscript(messages []models.Message, systemPrompt string) []models.Message {
	view := a.providerTranscriptView(messages)
	if a != nil && a.keepFullTurns > 0 {
		view = a.guardWindowPressure(view, systemPrompt)
	}
	return view
}

// windowToolFloor is the shortest tail left on a tool or assistant message
// when the window itself is over the context threshold.
const windowToolFloor = 300

// currentTurnVerbatimPairs is how many trailing assistant/tool groups in the
// current turn stay whole while older calls in that turn are trimmed.
const currentTurnVerbatimPairs = 2

// guardWindowPressure keeps the view that will be sent under the compaction
// threshold. It copies before editing. Canonical messages are left unchanged.
// Non-current tool and assistant bodies are trimmed first; if that is not
// enough, the oldest kept turns are left out of this request. If the current
// turn alone is still over budget, older assistant/tool groups inside that
// turn are trimmed too. The latest groups stay verbatim until keeping them
// would itself miss the budget.
func (a *Agent) guardWindowPressure(view []models.Message, systemPrompt string) []models.Message {
	if a == nil || a.contextWindow <= 0 || !a.windowExceeds(view, systemPrompt) {
		return view
	}
	view = append([]models.Message(nil), view...)
	a.clipKeptToolBodies(view)
	if !a.windowExceeds(view, systemPrompt) {
		return view
	}
	a.shrinkKeptBodies(view, systemPrompt)
	if !a.windowExceeds(view, systemPrompt) {
		return view
	}
	view = a.dropOldestKeptTurns(view, systemPrompt)
	if !a.windowExceeds(view, systemPrompt) {
		return view
	}
	return a.trimCurrentTurnBodies(view, systemPrompt)
}

func (a *Agent) windowBudget() int {
	threshold := a.compactionThreshold
	if threshold <= 0 {
		threshold = defaultCompactionThreshold
	}
	budget := int(threshold * float64(a.contextWindow))
	if budget < 1 {
		return 1
	}
	return budget
}

func (a *Agent) windowExceeds(view []models.Message, systemPrompt string) bool {
	if a == nil || a.contextWindow <= 0 {
		return false
	}
	sent := appendTurnInjection(view, a.turnInjection)
	return a.estimateContextTokens(sent, systemPrompt) >= a.windowBudget()
}

func currentTurnStart(msgs []models.Message) int {
	starts := turnStarts(msgs)
	if len(starts) == 0 {
		return len(msgs)
	}
	return starts[len(starts)-1]
}

func compactMessageToolArgs(msg *models.Message) bool {
	if msg == nil || len(msg.ToolCalls) == 0 {
		return false
	}
	var cloned []models.ToolCall
	for i, tc := range msg.ToolCalls {
		if isCompactedArgs(tc.Arguments) {
			continue
		}
		argsJSON, err := json.Marshal(tc.Arguments)
		if err != nil || len(argsJSON) > compactToolCallArgsKeep {
			if cloned == nil {
				cloned = slices.Clone(msg.ToolCalls)
			}
			cloned[i].Arguments = compactArgPlaceholder(tc.Arguments)
		}
	}
	if cloned == nil {
		return false
	}
	msg.ToolCalls = cloned
	return true
}

func (a *Agent) clipKeptToolBodies(view []models.Message) {
	cfg := a.aging
	if cfg == nil {
		cfg = &AgingConfig{}
	}
	current := currentTurnStart(view)
	starts := turnStarts(view)
	for i := 0; i < current && i < len(view); i++ {
		msg := &view[i]
		if len(msg.Images) > 0 {
			msg.Images = nil
			if msg.Content == "" {
				msg.Content = "[image attachments removed for context compression]"
			}
		}
		if msg.Role != models.RoleTool && msg.Role != models.RoleAI {
			continue
		}
		age := 0
		for _, s := range starts {
			if s > i {
				age++
			}
		}
		if age < 1 {
			age = 1
		}
		var budget int
		if msg.Role == models.RoleTool {
			toolName := ""
			if msg.ToolResult != nil {
				toolName = msg.ToolResult.ToolName
			}
			budget = cfg.toolResultBudget(age, toolName)
		} else {
			budget = cfg.conversationBudget(age)
			if budget <= 0 {
				budget = 500
			}
		}
		if budget > 0 && len(msg.Content) > budget {
			// Keep the tail: bash exit status and compiler errors sit there.
			msg.Content = "[…trimmed to fit the context window…]\n" + clipSuffix(msg.Content, budget)
		}
	}
}

func (a *Agent) shrinkKeptBodies(view []models.Message, systemPrompt string) {
	current := currentTurnStart(view)
	var idxs []int
	for i := 0; i < current && i < len(view); i++ {
		if view[i].Role == models.RoleTool || view[i].Role == models.RoleAI {
			idxs = append(idxs, i)
		}
	}
	a.shrinkBodies(view, idxs, systemPrompt)
	for _, i := range idxs {
		if !a.windowExceeds(view, systemPrompt) {
			return
		}
		if view[i].Role == models.RoleAI {
			compactMessageToolArgs(&view[i])
		}
	}
}

// trimCurrentTurnBodies trims tool and assistant bodies inside the current
// user turn on the sent copy. The user message is left whole. The newest
// assistant/tool groups stay verbatim while dropping older ones is enough;
// they are trimmed only when the request would still miss the budget.
func (a *Agent) trimCurrentTurnBodies(view []models.Message, systemPrompt string) []models.Message {
	current := currentTurnStart(view)
	groups := currentTurnGroups(view, current)
	if len(groups) == 0 {
		return view
	}
	protect := min(currentTurnVerbatimPairs, len(groups))
	for {
		var clip []int
		for g := 0; g < len(groups)-protect; g++ {
			clip = append(clip, groups[g]...)
		}
		a.clipMessagesToPressureBudget(view, clip)
		if !a.windowExceeds(view, systemPrompt) {
			return view
		}
		a.shrinkBodies(view, clip, systemPrompt)
		if !a.windowExceeds(view, systemPrompt) {
			return view
		}
		for g := 0; g < len(groups)-protect && a.windowExceeds(view, systemPrompt); g++ {
			for _, idx := range groups[g] {
				if view[idx].Role != models.RoleAI {
					continue
				}
				compactMessageToolArgs(&view[idx])
				// Keep the latest assistant group's thinking blocks intact so Claude extended-thinking tool turns stay valid.
				if g < len(groups)-1 && len(view[idx].ThinkingBlocks) > 0 {
					view[idx].ThinkingBlocks = nil
				}
			}
		}
		if !a.windowExceeds(view, systemPrompt) || protect == 0 {
			return view
		}
		protect--
	}
}

// currentTurnGroups splits the current turn into assistant/tool groups,
// oldest first. A group starts at each assistant message and includes the
// tool results that follow it. A tool result with no preceding assistant
// message is its own group.
func currentTurnGroups(view []models.Message, current int) [][]int {
	var groups [][]int
	var cur []int
	flush := func() {
		if len(cur) == 0 {
			return
		}
		groups = append(groups, cur)
		cur = nil
	}
	for i := current; i < len(view); i++ {
		switch view[i].Role {
		case models.RoleAI:
			flush()
			cur = []int{i}
		case models.RoleTool:
			if len(cur) == 0 || view[cur[0]].Role != models.RoleAI {
				flush()
				cur = []int{i}
				flush()
				continue
			}
			cur = append(cur, i)
		}
	}
	flush()
	return groups
}

func (a *Agent) clipMessagesToPressureBudget(view []models.Message, idxs []int) {
	cfg := a.aging
	if cfg == nil {
		cfg = &AgingConfig{}
	}
	for _, i := range idxs {
		if i < 0 || i >= len(view) {
			continue
		}
		msg := &view[i]
		var budget int
		switch msg.Role {
		case models.RoleTool:
			toolName := ""
			if msg.ToolResult != nil {
				toolName = msg.ToolResult.ToolName
			}
			budget = cfg.toolResultBudget(1, toolName)
		case models.RoleAI:
			budget = cfg.conversationBudget(2)
			if budget <= 0 {
				budget = 500
			}
		default:
			continue
		}
		if budget > 0 && len(msg.Content) > budget {
			msg.Content = "[…trimmed to fit the context window…]\n" + clipSuffix(msg.Content, budget)
		}
	}
}

func (a *Agent) shrinkBodies(view []models.Message, idxs []int, systemPrompt string) {
	for a.windowExceeds(view, systemPrompt) {
		idx := -1
		best := windowToolFloor
		for _, i := range idxs {
			if i < 0 || i >= len(view) {
				continue
			}
			if view[i].Role != models.RoleTool && view[i].Role != models.RoleAI {
				continue
			}
			if n := len(view[i].Content); n > best {
				best = n
				idx = i
			}
		}
		if idx < 0 {
			return
		}
		next := len(view[idx].Content) / 2
		if next < windowToolFloor {
			next = windowToolFloor
		}
		repl := "[…trimmed to fit the context window…]\n" + clipSuffix(view[idx].Content, next)
		if len(repl) >= len(view[idx].Content) {
			repl = clipSuffix(view[idx].Content, windowToolFloor)
		}
		if len(repl) >= len(view[idx].Content) {
			return
		}
		view[idx].Content = repl
	}
}

func (a *Agent) dropOldestKeptTurns(view []models.Message, systemPrompt string) []models.Message {
	const note = "[A kept turn was left out of this request so it would fit the context window. The turn is still in session history.]\n"
	for a.windowExceeds(view, systemPrompt) {
		starts := turnStarts(view)
		if len(starts) <= 1 {
			return view
		}
		prefix := append([]models.Message(nil), view[:starts[0]]...)
		if len(prefix) > 0 && prefix[len(prefix)-1].Metadata[metaSessionSummary] == "true" {
			prefix[len(prefix)-1].Content += note
		} else {
			prefix = append(prefix, models.Message{
				Role:     models.RoleHuman,
				Content:  note,
				Metadata: map[string]string{metaSessionSummary: "true"},
			})
		}
		next := append(prefix, view[starts[1]:]...)
		if len(turnStarts(next)) >= len(starts) {
			return view
		}
		view = next
	}
	return view
}

// windowPromptView is the provider view of a transcript: one session-summary
// message, then the last keepFullTurns user turns in full. Canonical
// messages are not modified. keepFullTurns <= 0 returns view unchanged.
func (a *Agent) windowPromptView(view []models.Message) []models.Message {
	if a == nil || a.keepFullTurns <= 0 {
		return view
	}
	boundary, kept := splitKept(view, a.keepFullTurns)
	if boundary <= 0 {
		return view
	}
	text, covered, _ := a.summary.snapshot()
	if covered > boundary {
		covered = boundary
	}
	if strings.TrimSpace(text) == "" {
		text, _ = leadingSessionSummary(view)
	}
	head := sessionSummaryMessage(text, covered, boundary, a.summarizer != nil)
	out := make([]models.Message, 0, 1+len(kept))
	out = append(out, head)
	out = append(out, kept...)
	return out
}

// maybeStartSessionSummary kicks a background consolidation of the user
// turns that no longer fit in the verbatim window. It returns immediately.
// The job reads a rendered transcript, not the live message slice, and
// publishes only if it is still the in-flight job when it finishes.
func (a *Agent) maybeStartSessionSummary(ctx context.Context, msgs []models.Message) {
	if a == nil || a.keepFullTurns <= 0 || a.summarizer == nil || a.summary == nil {
		return
	}
	boundary, _ := splitKept(msgs, a.keepFullTurns)
	if boundary <= 0 {
		return
	}
	id, previous, ok := a.summary.begin(boundary)
	if !ok {
		return
	}
	if strings.TrimSpace(previous) == "" {
		previous, _ = leadingSessionSummary(msgs)
	}
	// begin does not change covered. Re-read it so the span starts where the
	// published summary ends. Nothing else can complete while this id holds
	// the flight.
	_, covered, _ := a.summary.snapshot()
	span := messagesForTurns(msgs, covered, boundary)
	transcript := renderSummaryTranscript(span)
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				if a.logger != nil {
					a.logger.Error("session summary panicked", "err", fmt.Sprint(rec))
				}
				a.summary.abort(id)
			}
		}()
		jobCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionSummaryTimeout)
		defer cancel()
		text, err := a.summarizer.Summarize(jobCtx, previous, transcript)
		if err != nil {
			a.logger.Warn("session summary failed", "err", err)
			a.summary.abort(id)
			return
		}
		if !a.summary.complete(id, text, boundary) {
			a.summary.abort(id)
		}
	}()
}

// Summary-input budgets. The cheap model does not see canonical history
// verbatim. User turns keep a long head, because goals and constraints are
// stated there, plus a shorter tail. Tool and assistant messages keep a
// shorter head and a longer tail, because failures and exit codes land at
// the end. The whole transcript stays within summaryTranscriptCap. Under
// pressure the oldest tool bodies go first, then user-turn tails. User-turn
// heads are kept, and if they still do not fit they are shortened together
// rather than dropping the earliest turns.
const (
	summaryTranscriptCap = 48 * 1024
	summaryHumanHead     = 2400
	summaryHumanTail     = 800
	summaryOtherHead     = 700
	summaryOtherTail     = 1500
)

// EstimateActiveContextTokens returns the best estimate of the active request
// context for REPL status and post-undo gauges, accounting for the verbatim
// turn window and any carried provider token anchor.
func EstimateActiveContextTokens(messages []models.Message, keepFullTurns int, carry *SessionCarry) int {
	if carry != nil && carry.lastInputTokens > 0 && carry.canonicalAnchorMsgs > 0 && carry.canonicalAnchorMsgs <= len(messages) {
		delta := EstimateMessagesTokens(messages[carry.canonicalAnchorMsgs:])
		return carry.lastInputTokens + delta
	}
	view := messages
	if keepFullTurns > 0 {
		var sum *sessionSummary
		if carry != nil {
			sum = carry.summary
		}
		probe := &Agent{keepFullTurns: keepFullTurns, summary: sum}
		view = probe.windowPromptView(messages)
	}
	return EstimateMessagesTokens(view)
}

func formatSummaryCallArg(args map[string]any) string {
	for _, key := range []string{"path", "file_path", "command", "pattern", "query", "url"} {
		v, ok := args[key].(string)
		if !ok {
			continue
		}
		v = strings.TrimSpace(strings.ReplaceAll(v, "\n", " "))
		if v == "" {
			continue
		}
		return key + "=" + clipPrefix(v, 120)
	}
	return ""
}

func formatSummaryMessageText(m models.Message) string {
	content := strings.TrimSpace(m.Content)
	switch m.Role {
	case models.RoleAI:
		if len(m.ToolCalls) == 0 {
			return content
		}
		calls := make([]string, 0, len(m.ToolCalls))
		for _, tc := range m.ToolCalls {
			if arg := formatSummaryCallArg(tc.Arguments); arg != "" {
				calls = append(calls, fmt.Sprintf("%s(%s)", tc.Name, arg))
			} else {
				calls = append(calls, tc.Name)
			}
		}
		header := "[calls: " + strings.Join(calls, ", ") + "]"
		if content == "" {
			return header
		}
		return header + "\n" + content
	case models.RoleTool:
		if m.ToolResult == nil {
			return content
		}
		if content == "" && m.ToolResult.Error != "" {
			content = strings.TrimSpace(m.ToolResult.Error)
		}
		if content == "" || m.ToolResult.ToolName == "" {
			return content
		}
		tag := "[" + m.ToolResult.ToolName + "] "
		if m.ToolResult.Status == models.CallStatusFailed {
			tag = "[" + m.ToolResult.ToolName + " failed] "
		}
		return tag + content
	default:
		return content
	}
}

func renderSummaryTranscript(msgs []models.Message) string {
	items := make([]summaryItem, 0, len(msgs))
	for _, m := range msgs {
		text := formatSummaryMessageText(m)
		if text == "" {
			continue
		}
		items = append(items, summaryItem{role: m.Role, text: text})
	}
	return fitSummaryItems(items, summaryTranscriptCap)
}

type summaryItem struct {
	role models.Role
	text string
}

func fitSummaryItems(items []summaryItem, cap int) string {
	if cap <= 0 || len(items) == 0 {
		return ""
	}
	heads := make([]int, len(items))
	tails := make([]int, len(items))
	for i, it := range items {
		if it.role == models.RoleHuman {
			heads[i] = summaryHumanHead
			tails[i] = summaryHumanTail
		} else {
			heads[i] = summaryOtherHead
			tails[i] = summaryOtherTail
		}
	}
	for {
		out := renderSummaryItems(items, heads, tails)
		if len(out) <= cap {
			return out
		}
		if shrinkOldestNonHuman(items, heads, tails) {
			continue
		}
		if zeroOldestHumanTail(items, tails) {
			continue
		}
		fair := fairHumanHead(countHumans(items), cap)
		if fair <= 0 {
			return clipPrefix(out, cap)
		}
		shrunk := false
		for i, it := range items {
			if it.role == models.RoleHuman && heads[i] > fair {
				heads[i] = fair
				shrunk = true
			}
		}
		if !shrunk {
			return clipPrefix(out, cap)
		}
	}
}

func renderSummaryItems(items []summaryItem, heads, tails []int) string {
	var b strings.Builder
	for i, it := range items {
		body := clipHeadTail(it.text, heads[i], tails[i])
		if body == "" {
			continue
		}
		fmt.Fprintf(&b, "%s: %s\n", it.role, body)
	}
	return b.String()
}

func shrinkOldestNonHuman(items []summaryItem, heads, tails []int) bool {
	for i, it := range items {
		if it.role == models.RoleHuman {
			continue
		}
		if heads[i] > 0 {
			heads[i] = 0
			return true
		}
		if tails[i] > 0 {
			tails[i] = 0
			return true
		}
	}
	return false
}

func zeroOldestHumanTail(items []summaryItem, tails []int) bool {
	for i, it := range items {
		if it.role == models.RoleHuman && tails[i] > 0 {
			tails[i] = 0
			return true
		}
	}
	return false
}

func countHumans(items []summaryItem) int {
	n := 0
	for _, it := range items {
		if it.role == models.RoleHuman {
			n++
		}
	}
	return n
}

// fairHumanHead is the per-turn head budget that lets every user turn keep
// its beginning inside cap, including the role label and the omission marker.
func fairHumanHead(n, cap int) int {
	if n <= 0 || cap <= 0 {
		return 0
	}
	overhead := len("human: \n[…omitted…]\n")
	b := (cap / n) - overhead
	if b < 0 {
		return 0
	}
	return b
}

func clipHeadTail(s string, headN, tailN int) string {
	if headN < 0 {
		headN = 0
	}
	if tailN < 0 {
		tailN = 0
	}
	if s == "" || (headN == 0 && tailN == 0) {
		return ""
	}
	if len(s) <= headN+tailN {
		return s
	}
	head := clipPrefix(s, headN)
	tail := clipSuffix(s, tailN)
	switch {
	case head == "":
		return "[…omitted…]\n" + tail
	case tail == "":
		return head + "\n[…omitted…]"
	default:
		return head + "\n[…omitted…]\n" + tail
	}
}

func clipPrefix(s string, n int) string {
	if n <= 0 || len(s) <= n {
		if n <= 0 {
			return ""
		}
		return s
	}
	return truncateRuneSafe(s, n)
}

func clipSuffix(s string, n int) string {
	if n <= 0 || len(s) <= n {
		if n <= 0 {
			return ""
		}
		return s
	}
	start := len(s) - n
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

type llmSessionSummarizer struct {
	provider llm.LLMProvider
	model    string
}

// NewLLMSessionSummarizer returns a summarizer that calls provider.Chat.
// model is the provider's model name, not the REPL alias.
func NewLLMSessionSummarizer(provider llm.LLMProvider, model string) SessionSummarizer {
	if provider == nil {
		return nil
	}
	return llmSessionSummarizer{provider: provider, model: model}
}

func (s llmSessionSummarizer) Summarize(ctx context.Context, previousSummary, transcript string) (string, error) {
	if s.provider == nil {
		return "", fmt.Errorf("session summarizer has no provider")
	}
	var b strings.Builder
	if strings.TrimSpace(previousSummary) != "" {
		b.WriteString("Previous summary:\n")
		b.WriteString(strings.TrimSpace(previousSummary))
		b.WriteString("\n\n")
	}
	b.WriteString("Turns to consolidate:\n")
	if strings.TrimSpace(transcript) == "" {
		b.WriteString("(empty)\n")
	} else {
		b.WriteString(transcript)
	}
	maxTokens := 4096
	// GLM-5.3/5.4 default to max thinking and count thinking inside max_tokens;
	// "disabled" degrades to effort="low" on mandatory-thinking models and turns
	// thinking off elsewhere so summary text is not starved.
	resp, err := s.provider.Chat(ctx, llm.ChatRequest{
		Model:           s.model,
		SystemPrompt:    sessionSummarySystemPrompt,
		ReasoningEffort: "disabled",
		Messages: []models.Message{{
			Role:    models.RoleHuman,
			Content: b.String(),
		}},
		MaxTokens: &maxTokens,
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(resp.Message.Content), nil
}

// ResolveKeepFullTurns maps a config value to the verbatim-window size.
// 0 means the default. Negative disables the window (the provider sees the
// full transcript).
func ResolveKeepFullTurns(v int) int {
	if v < 0 {
		return 0
	}
	if v == 0 {
		return DefaultKeepFullTurns
	}
	return v
}

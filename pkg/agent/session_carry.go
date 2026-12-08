package agent

import (
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools"
	builtin "github.com/millken/deepai/pkg/tools/builtin"
)

// SessionCarry holds Agent state that must survive across the REPL's
// per-turn Agent churn (Agent is single-use — see Run's a.started guard):
//
//   - the tool-call circuit breaker — without this, a loop spanning two
//     turns is never caught;
//   - the active skill + its system-prompt body — without this, a skill
//     loaded in turn N is forgotten in turn N+1;
//   - the context-compaction anchors and stall state — without this, every
//     turn's first token estimate falls back to the byte heuristic.
//
// Single-goroutine access contract: SessionCarry has NO internal locking.
// A carry must NEVER be handed to a second Agent while a Run that already
// holds it may still be live. The REPL's normal turn loop is serial (one
// Run() returns before the next turn's Agent is built), but its 10-second
// orphan path does NOT wait — so the REPL DETACHES there, replacing its
// pointer with a fresh NewSessionCarry(). Never hand one to a subagent:
// subagent Runs execute concurrently with siblings and must not observe or
// mutate a parent conversation's state. AgentConfig.Session defaults to nil.
type SessionCarry struct {
	breaker *toolCallBreaker

	// activeSkill/skillPrompt carry a loaded skill across Runs. activeSkill
	// mirrors Agent.ActiveSkill(); skillPrompt is the skill body that was
	// appended to the system prompt when it loaded (result.Data
	// ["system_prompt"] from the "skill" tool). A fresh Run re-applies
	// skillPrompt via the same removeAppliedSkillBody + AppendSystemPrompt
	// path a live mid-Run skill load uses (react.go's Run(), and
	// toolexec.go's applySkillResult), instead of starting with the loaded
	// skill forgotten. The "Available skills" catalog is never touched by
	// either path (2026-09 fix) — it is appended once by the caller (e.g.
	// the REPL, right after New()) and stays in the system prompt for the
	// life of the session, so the model can always see every skill's
	// description and switch at any time; only the single active body is
	// ever replaced.
	activeSkill   string
	skillPrompt   string
	appliedSkills []appliedSkill

	// todos carries the M5 todo_write task list across Runs, exactly like
	// activeSkill/skillPrompt above: without this, a plan written in turn N
	// (a full-table replace — see pkg/tools/builtin/todo.go) would vanish
	// from the trailing turn injection in turn N+1's fresh, single-use
	// Agent. Mirrored from Agent.todos whenever a "todo_write" tool result
	// is processed (react.go, alongside the "skill" case) and read back by
	// New() at the start of the next Run sharing this carry.
	todos []builtin.TodoItem
	// loadedTools carries the tool_search-loaded names across Runs, like
	// todos above: the REPL builds a fresh Agent per user turn, and without
	// this the next turn's a.tools resets to the core set while the history
	// still shows "Loaded N of M matching tools" — the model would either
	// call a now-missing tool or spend a re-search round trip. /clear replaces
	// the whole carry and drops it.
	loadedTools []string

	// lastInputTokens/lastTokenCountMsgs mirror Agent's own token-count
	// anchor (see estimateContextTokens's doc comment) across Runs.
	lastInputTokens     int
	lastTokenCountMsgs  int
	lastHeuristicTokens int
	canonicalAnchorMsgs int

	// compactionStalled/compactionStalledAt mirror Agent's compaction-stall
	// bookkeeping (see maybeCompact's doc comment) across Runs.
	compactionStalled   bool
	compactionStalledAt int

	// editedFiles accumulates the absolute paths of files successfully
	// touched by edit_file/write_file since the set was last cleared. It is
	// the primary attribution record for the adversarial-review gate
	// (docs/ADVERSARIAL_REVIEW_DESIGN.md §4.1-B): the REPL reads it between
	// turns to decide whether a review is due and which files to review,
	// and clears it when a review passes, on new user input, and on /clear
	// (the whole carry is replaced there). Written from the tool-result
	// path on the Run goroutine — covered by the same single-goroutine
	// contract as every other field on this struct.
	editedFiles map[string]struct{}

	// readTracker gates edit_file on a same-session read_file/write_file of
	// the target (see pkg/tools/readtracker.go). Shared by pointer across a
	// conversation's Runs — mutations go straight through the pointer, so no
	// mirror-back is needed; its internal locking keeps it safe under one
	// Run's parallel tool execution. Lazily installed by New().
	readTracker *tools.ReadTracker

	// missionCharter is the rendered, read-only charter text of the mission
	// currently running in this conversation (pkg/chat's mission loop,
	// docs/LONG_TASK_LOOP_DESIGN.md §5.3), or "" when none is. It is carried
	// here — rather than appended to the message history once — because the
	// history is exactly what compaction is allowed to summarize away, and a
	// long mission's whole failure mode is the agent quietly reverting to
	// "what the conversation lately talked about" (D1/D7). Riding the
	// trailing per-request injection instead means the charter is present in
	// every request the mission ever makes, including the ones after a
	// compaction, and it costs the prompt prefix nothing because the
	// injection is already the last message (see appendTurnInjection).
	//
	// Written only by the REPL (mission start, charter lock, escalation,
	// leaveMission), under the same single-goroutine contract as every other
	// field here.
	missionCharter string

	// summary is the consolidation of user turns that have left the verbatim
	// window. It is the one field written from a background goroutine, and
	// it guards itself. /clear and /new replace the carry, which drops it.
	summary *sessionSummary
}

type appliedSkill struct {
	name   string
	prompt string
}

func upsertAppliedSkill(list []appliedSkill, name, prompt string) ([]appliedSkill, bool) {
	if prompt == "" {
		return list, false
	}
	for i := range list {
		if list[i].name == name {
			if list[i].prompt == prompt {
				return list, false
			}
			next := slices.Clone(list)
			next[i].prompt = prompt
			return next, true
		}
	}
	next := make([]appliedSkill, len(list)+1)
	copy(next, list)
	next[len(list)] = appliedSkill{name: name, prompt: prompt}
	return next, true
}

func joinAppliedSkills(list []appliedSkill) string {
	if len(list) == 0 {
		return ""
	}
	parts := make([]string, 0, len(list))
	for _, s := range list {
		if p := strings.TrimSpace(s.prompt); p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "\n\n")
}

// ApplySkill records a loaded skill on the carried session so subsequent turns include its body alongside any previously loaded skills.
func (s *SessionCarry) ApplySkill(name, prompt string) {
	if s == nil {
		return
	}
	if p := strings.TrimSpace(prompt); p != "" {
		s.appliedSkills, _ = upsertAppliedSkill(s.appliedSkills, name, p)
		s.skillPrompt = joinAppliedSkills(s.appliedSkills)
	}
	if name != "" {
		s.activeSkill = name
	}
}

// ActiveSkills returns the names of skills currently applied in load order.
func (s *SessionCarry) ActiveSkills() []string {
	if s == nil || len(s.appliedSkills) == 0 {
		return nil
	}
	out := make([]string, len(s.appliedSkills))
	for i, sk := range s.appliedSkills {
		out[i] = sk.name
	}
	return out
}

// NewSessionCarry returns a zero-value SessionCarry, ready to be passed as
// AgentConfig.Session for the first Run of a conversation. The caller (the
// REPL) holds this pointer for the life of one conversation and passes it,
// unchanged, into every turn's AgentConfig. A full-history reset (e.g.
// /clear) must replace it with a fresh NewSessionCarry() rather than
// mutating the old one in place, so no carried state survives the reset.
func NewSessionCarry() *SessionCarry {
	return &SessionCarry{}
}

// setTokenAnchor updates the Agent's own token-count anchor and, if a
// session is carried, mirrors the same values onto it. This is the single
// mechanism used at every site in this package that assigns
// lastInputTokens/lastTokenCountMsgs, so the Agent's copy and the carried
// session's copy can never drift out of sync with each other.
func (a *Agent) setTokenAnchor(inputTokens, msgs int) {
	a.setMeasuredTokenAnchor(inputTokens, msgs, 0, msgs)
}

func (a *Agent) setMeasuredTokenAnchor(inputTokens, viewMsgs, heuristicTokens, canonicalMsgs int) {
	a.lastInputTokens = inputTokens
	a.lastTokenCountMsgs = viewMsgs
	a.lastHeuristicTokens = heuristicTokens
	if a.session != nil {
		a.session.lastInputTokens = inputTokens
		a.session.lastTokenCountMsgs = viewMsgs
		a.session.lastHeuristicTokens = heuristicTokens
		a.session.canonicalAnchorMsgs = canonicalMsgs
	}
}

// setCompactionStall updates the Agent's own compaction-stall bookkeeping
// and mirrors it onto the carried session, if any — see setTokenAnchor's
// doc comment for why this is the one mechanism used everywhere.
func (a *Agent) setCompactionStall(stalled bool, at int) {
	a.compactionStalled = stalled
	a.compactionStalledAt = at
	if a.session != nil {
		a.session.compactionStalled = stalled
		a.session.compactionStalledAt = at
	}
}

// Todos returns a copy of the carried todo list. Read by the PR loop's
// merge path to name the next pending task in the post-merge turn.
func (s *SessionCarry) Todos() []builtin.TodoItem {
	if s == nil || len(s.todos) == 0 {
		return nil
	}
	out := make([]builtin.TodoItem, len(s.todos))
	copy(out, s.todos)
	return out
}

// SetTodos seeds the carried todo list. The REPL/test seeding path — the
// production writer is react.go's todo_write result handling, same division
// of labor as RecordEditedFile.
func (s *SessionCarry) SetTodos(todos []builtin.TodoItem) {
	if s != nil {
		s.todos = todos
	}
}

// EditedFiles returns a sorted copy of the accumulated edited-file set.
func (s *SessionCarry) EditedFiles() []string {
	if s == nil || len(s.editedFiles) == 0 {
		return nil
	}
	paths := make([]string, 0, len(s.editedFiles))
	for p := range s.editedFiles {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

// ClearEditedFiles empties the edited-file set. Called by the REPL when a
// review passes or when new user input arrives (the user has seen the
// current state; the pending-review slate is wiped).
func (s *SessionCarry) ClearEditedFiles() {
	if s != nil {
		s.editedFiles = nil
	}
}

// RecordEditedFile adds one path to the edited-file set. The agent feeds it
// from the tool-result path; the REPL may also seed it (e.g. a manual
// /review). Same single-goroutine contract as the rest of the carry.
func (s *SessionCarry) RecordEditedFile(path string) {
	if s.editedFiles == nil {
		s.editedFiles = make(map[string]struct{})
	}
	s.editedFiles[path] = struct{}{}
}

// recordEditedFile notes a successful edit_file/write_file target on the
// carried session. Failed calls are skipped — a failed edit produced no
// change. Both tool-execution paths must feed every executed (call, result)
// pair through here (via handleResult, plus appendRemaining for a fatal
// parallel batch's already-computed tail) or the review gate under-reports
// this run's modifications.
//
// run_code forwards its script's landed writes via Data["edited_paths"]
// (RUN_CODE_DESIGN §4.5): nested calls bypass this bookkeeping layer, so the
// outer result is the only carrier. That branch MUST run before the completed
// check — a script that wrote a file and then threw still wrote the file, and
// the review gate must see it.
func (a *Agent) recordEditedFile(call models.ToolCall, result models.ToolResult) {
	if a.session == nil {
		return
	}
	if result.ToolName == "run_code" {
		var paths []string
		switch v := result.Data["edited_paths"].(type) {
		case []string:
			paths = v
		case []any:
			for _, p := range v {
				if s, ok := p.(string); ok {
					paths = append(paths, s)
				}
			}
		}
		for _, path := range paths {
			if path == "" {
				continue
			}
			if abs, err := filepath.Abs(path); err == nil {
				path = abs
			}
			a.session.RecordEditedFile(path)
		}
		return
	}
	if result.Status != models.CallStatusCompleted {
		return
	}
	switch result.ToolName {
	case "edit_file", "write_file":
	default:
		return
	}
	path, _ := call.Arguments["path"].(string)
	if path == "" {
		path, _ = call.Arguments["file_path"].(string)
	}
	if path == "" {
		return
	}
	// Normalize against the process cwd — the same base the file tools
	// resolve relative arguments against — so dedup and downstream git
	// commands see one canonical form.
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	a.session.RecordEditedFile(path)
}

// SetMissionCharter sets (or, with "", clears) the rendered mission charter
// carried into every request's trailing injection. Clearing is as
// load-bearing as setting: a charter left on the carry after a mission ends
// keeps instructing ordinary turns to stay inside a scope that no longer
// applies, which is why leaveMission clears it on EVERY terminal status and
// an escalation clears it the moment the charter it describes is archived.
func (s *SessionCarry) SetMissionCharter(text string) {
	if s == nil {
		return
	}
	s.missionCharter = strings.TrimSpace(text)
}

// MissionCharter returns the carried charter text, or "" when no mission is
// active in this conversation.
func (s *SessionCarry) MissionCharter() string {
	if s == nil {
		return ""
	}
	return s.missionCharter
}

// SummaryCoverage reports how many leading user turns the background session
// summary has consolidated so far, and whether a summary job is currently running.
func (s *SessionCarry) SummaryCoverage() (covered int, busy bool) {
	if s == nil || s.summary == nil {
		return 0, false
	}
	_, covered, busy = s.summary.snapshot()
	return covered, busy
}

// ResetAfterCompact clears token-count anchors and in-memory window summary
// state after an explicit /compact rewrite while keeping loaded skills,
// todos, and read-tracking intact.
func (s *SessionCarry) ResetAfterCompact() {
	if s == nil {
		return
	}
	s.lastInputTokens = 0
	s.lastTokenCountMsgs = 0
	s.lastHeuristicTokens = 0
	s.canonicalAnchorMsgs = 0
	s.compactionStalled = false
	s.compactionStalledAt = 0
	s.summary = nil
}

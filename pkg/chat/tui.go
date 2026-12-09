package chat

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/glamour"

	"github.com/millken/deepai/pkg/agent"
	"github.com/millken/deepai/pkg/imageproc"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/subagent"
)

// Spinner characters for subagent tasks (distributed phases)
var subagentSpinners = []string{"⠋", "⠙", "⠹", "⠸"}

// TUI is a single, persistent Bubble Tea program that owns the chat session for
// its entire lifetime. Completed output is committed to the terminal's native
// scrollback via tea.Println; only the bottom region (streaming line, status,
// input box) is the live, redrawn area. This replaces the previous model of
// spinning up a fresh program per prompt and hand-rolling ANSI cursor moves,
// which was the root cause of flicker and garbled output.
//
// All exported methods are safe to call from any goroutine: they marshal work
// onto the Bubble Tea event loop via (*tea.Program).Send.
type TUI struct {
	p     *tea.Program
	model *tuiModel

	done       chan struct{}
	finalModel tea.Model
	closeOnce  sync.Once
}

// NewTUI constructs a persistent TUI bound to the given streams. status holds
// the initial footer info (provider/model/plan mode).
func NewTUI(in io.Reader, out io.Writer, status BannerInfo) *TUI {
	m := newTUIModel(status)
	p := tea.NewProgram(m,
		tea.WithInput(in),
		tea.WithOutput(out),
	)
	return &TUI{p: p, model: m, done: make(chan struct{})}
}

// Start launches the program in the background. It returns immediately; the
// program runs until Close is called or the user requests exit.
func (t *TUI) Start() {
	go func() {
		fm, _ := t.p.Run()
		t.finalModel = fm
		close(t.done)
	}()
}

// Close stops the program and waits for it to exit.
func (t *TUI) Close() {
	t.closeOnce.Do(func() {
		t.p.Quit()
		<-t.done
	})
}

// InterruptCh returns the channel that receives a value when the user presses
// Ctrl+C while the agent is running. The REPL selects on this to cancel a turn.
func (t *TUI) InterruptCh() <-chan struct{} { return t.model.interruptCh }

// CancelTaskCh returns the channel carrying task IDs the user asked to cancel
// from task mode (Ctrl+X). The REPL forwards each to the subagent pool, which
// stops that one task and leaves its siblings running.
func (t *TUI) CancelTaskCh() <-chan string { return t.model.cancelTaskCh }

// SubmitRemoteInput types text into the waiting prompt or ask as if the local
// user submitted it (remote control path, docs/HOOKS.md). Dropped by the
// model when no prompt is waiting.
func (t *TUI) SubmitRemoteInput(text string) {
	t.p.Send(remoteInputMsg{text: text})
}

// RemoteInterrupt delivers the same signal Ctrl+C does while an agent turn is
// running; non-blocking, exactly like the key handler's send.
func (t *TUI) RemoteInterrupt() {
	select {
	case t.model.interruptCh <- struct{}{}:
	default:
	}
}

// --- output (rendering) ---

// Banner commits the startup banner to scrollback.
func (t *TUI) Banner(info BannerInfo) {
	t.p.Send(printMsg{text: renderBannerString(info)})
}

// Info commits a system/informational message (slash command output, notices).
func (t *TUI) Info(msg string) {
	t.p.Send(printMsg{text: msg})
}

// TurnStart marks the beginning of an agent turn: commits the user message and
// switches the live region into "working" mode with an animated spinner.
func (t *TUI) TurnStart(turn int, userInput string) {
	t.p.Send(turnStartMsg{turn: turn, input: userInput})
}

// WaitStart marks a long REPL-side wait that is not an agent turn (the PR
// loop's CI poll): hides the prompt and makes Ctrl+C route to InterruptCh,
// so the wait is cancellable instead of freezing the session for its whole
// budget (round-2 review issue 2).
func (t *TUI) WaitStart(reason string) {
	t.p.Send(waitStartMsg{reason: reason})
}

func (t *TUI) WaitEnd() {
	t.p.Send(waitEndMsg{})
}

// FlushSubagentBlock commits a finished subagent fan-out to scrollback
// outside a turn. Every reviewer dispatch resolves after TurnEnd (gate,
// mission, PR loop) or with no turn at all (/review), so the normal turn-end
// commit never fires and the resolved line would stay pinned on screen
// indefinitely.
func (t *TUI) FlushSubagentBlock() {
	t.p.Send(flushSubagentMsg{})
}

// RenderEvent renders a single agent event.
func (t *TUI) RenderEvent(evt agent.AgentEvent) {
	t.p.Send(agentEventMsg{evt: evt})
}

// RenderSubagentEvent renders a subagent lifecycle event.
func (t *TUI) RenderSubagentEvent(evt subagent.TaskEvent) {
	t.p.Send(subagentEventMsg{evt: evt})
}

// TurnEnd finalizes the current turn, committing any trailing streamed text and
// a usage/stats line, then stops the spinner.
func (t *TUI) TurnEnd(usage *agent.Usage) {
	t.p.Send(turnEndMsg{usage: usage})
}

// RenderInterrupted commits an "interrupted" notice.
func (t *TUI) RenderInterrupted() {
	t.p.Send(interruptedMsg{})
}

// SetStatus updates the footer (e.g. when plan mode, model, or effort changes).
func (t *TUI) SetStatus(model, effort string, planMode bool) {
	t.p.Send(statusMsg{model: model, effort: effort, planMode: planMode})
}

// SetContextWindow updates the active model's context window for the footer gauge.
func (t *TUI) SetContextWindow(window int) {
	t.p.Send(contextStateMsg{contextWindow: window, contextTokens: -1})
}

// SetContextTokens updates or clears (when 0) the footer's live context-fill count.
func (t *TUI) SetContextTokens(tokens int) {
	t.p.Send(contextStateMsg{contextWindow: -1, contextTokens: tokens})
}

// SetLockLost toggles the persistent session-lock-lost banner (D5, session-
// lock review round 2) — see ReplUI.SetLockLost's doc comment.
func (t *TUI) SetLockLost(lost bool) {
	t.p.Send(lockLostMsg{lost: lost})
}

// --- input ---

// ReadPrompt focuses the input box and blocks until the user submits a line,
// presses Ctrl+C at an empty prompt (errInterrupted), or Ctrl+D (io.EOF).
func (t *TUI) ReadPrompt(ctx context.Context) (string, []models.MessageImage, error) {
	reply := make(chan inputResult, 1)
	t.p.Send(requestInputMsg{reply: reply})
	select {
	case r := <-reply:
		return r.value, r.images, r.err
	case <-ctx.Done():
		return "", nil, ctx.Err()
	case <-t.done:
		return "", nil, io.EOF
	}
}

// AskQuestion implements tools.UserInteraction by rendering a question with
// optional numbered choices inline and reading the answer through the same
// persistent input box.
func (t *TUI) AskQuestion(ctx context.Context, question string, options []string) (string, error) {
	reply := make(chan inputResult, 1)
	t.p.Send(askQuestionMsg{question: question, options: options, reply: reply})
	var r inputResult
	select {
	case r = <-reply:
	case <-ctx.Done():
		return "", ctx.Err()
	case <-t.done:
		return "", io.EOF
	}
	if r.err != nil {
		return "", r.err
	}
	return resolveAskAnswer(r.value, options), nil
}

// PickModelEffort renders an interactive model picker with ↑/↓ model selection
// and ←/→ reasoning effort cycling in a single view.
func (t *TUI) PickModelEffort(ctx context.Context, question string, options []string, initialSel int, efforts []string, effortSel int) (string, string, error) {
	reply := make(chan inputResult, 1)
	t.p.Send(askQuestionMsg{
		question:      question,
		options:       options,
		hasInitialSel: initialSel >= 0 && initialSel < len(options),
		initialSel:    initialSel,
		efforts:       efforts,
		effortSel:     effortSel,
		reply:         reply,
	})
	var r inputResult
	select {
	case r = <-reply:
	case <-ctx.Done():
		return "", "", ctx.Err()
	case <-t.done:
		return "", "", io.EOF
	}
	if r.err != nil {
		return "", "", r.err
	}
	return resolveAskAnswer(r.value, options), r.effort, nil
}

// resolveAskAnswer maps a submitted answer onto the ask's options: a number in
// 1..len(options) selects that option, anything else is a free-form answer.
// The arrow-key picker submits the number too, so an option whose own text is
// such a number (["No", "1"]) still resolves to the one that was highlighted.
func resolveAskAnswer(value string, options []string) string {
	answer := strings.TrimSpace(value)
	if answer == "" {
		return ""
	}
	if len(options) > 0 {
		if idx, err := strconv.Atoi(answer); err == nil && idx >= 1 && idx <= len(options) {
			return options[idx-1]
		}
	}
	return answer
}

// --- history persistence (delegated to the embedded helper) ---

// LoadHistory seeds the input history from a file. The file read happens on the
// caller's goroutine; the resulting slice is handed to the model via a message
// so it is only ever mutated on the Bubble Tea event loop.
func (t *TUI) LoadHistory(path string) {
	t.model.histStore.LoadHistoryFile(path)
	items := append([]string(nil), t.model.histStore.history...)
	t.p.Send(historyMsg{items: items})
}

// SaveHistory writes the input history (as accumulated during the session)
// back to disk.
func (t *TUI) SaveHistory() {
	// Pull the latest history out of the final model if the program has exited;
	// otherwise use the live model (Close has not yet run).
	m := t.model
	if t.finalModel != nil {
		if fm, ok := t.finalModel.(*tuiModel); ok {
			m = fm
		}
	}
	m.histStore.history = m.history
	m.histStore.SaveHistoryFile()
}

// ---------------------------------------------------------------------------
// Internal messages
// ---------------------------------------------------------------------------

type inputResult struct {
	value  string
	effort string
	images []models.MessageImage
	err    error
}

type printMsg struct{ text string }
type waitStartMsg struct{ reason string }
type waitEndMsg struct{}
type flushSubagentMsg struct{}
type turnStartMsg struct {
	turn  int
	input string
}
type agentEventMsg struct{ evt agent.AgentEvent }
type subagentEventMsg struct{ evt subagent.TaskEvent }
type turnEndMsg struct{ usage *agent.Usage }
type interruptedMsg struct{}
type statusMsg struct {
	model    string
	effort   string
	planMode bool
}
type contextStateMsg struct {
	contextWindow int
	contextTokens int
}
type lockLostMsg struct{ lost bool }
type requestInputMsg struct{ reply chan inputResult }
type historyMsg struct{ items []string }
type askQuestionMsg struct {
	question      string
	options       []string
	hasInitialSel bool
	initialSel    int
	efforts       []string
	effortSel     int
	reply         chan inputResult
}

type remoteInputMsg struct{ text string }
type elapsedTickMsg struct{ gen int }

// exitDisarmMsg expires an armed Ctrl+C exit. seq ties it to the arming that
// scheduled it, so a stale timer cannot disarm a newer press.
type exitDisarmMsg struct{ seq int }

// exitConfirmWindow is how long a first Ctrl+C at an empty prompt stays armed
// waiting for the second press that actually exits.
const exitConfirmWindow = 2 * time.Second

// ---------------------------------------------------------------------------
// Model
// ---------------------------------------------------------------------------

type tuiModel struct {
	styles Styles
	width  int
	height int

	ta textarea.Model
	sp spinner.Model

	// live region state
	inputVisible bool // input box shown (idle or asking)
	agentActive  bool // agent running -> show spinner/elapsed
	waitActive   bool // REPL-side wait (CI poll) -> Ctrl+C routes to InterruptCh
	waitReason   string
	waitStart    time.Time
	askActive    bool     // currently asking a tool question
	askHeader    string   // rendered question + options shown above the input
	askQuestion  string   // question text of the active ask
	askOptions   []string // numbered choices of the active ask
	askSel       int      // highlighted choice (-1: none, Enter submits typed text)
	askEfforts   []string // optional ←/→ effort choices for model picker
	askEffortSel int      // highlighted effort index in askEfforts
	aiPartial    string   // accumulated streamed assistant text (rendered on flush)

	// activeTools lists the main agent's in-flight tool calls by name, so the
	// busy line can say what it is waiting on instead of a bare "Working…".
	activeTools []string

	// exitArmed is set by a first Ctrl+C at an empty prompt; only a second
	// press within exitConfirmWindow exits, so a stray keystroke can't end
	// the session.
	exitArmed  bool
	exitArmSeq int

	// tickGen is the generation of the live clock chain; see startTicks.
	tickGen int

	// markdown rendering
	renderMD   bool                  // render AI output as markdown (toggle with ctrl+r)
	lastAIRaw  string                // raw text of the last AI message, for raw re-emit
	mdRenderer *glamour.TermRenderer // cached, rebuilt on width change
	mdWidth    int

	// liveMD* cache the throttled glamour render of aiPartial for the live
	// region (see livePartialView); flushPartial invalidates them.
	liveMD       string
	liveMDSrcLen int
	liveMDAt     time.Time

	// channels to the controller
	inputReply  chan inputResult
	interruptCh chan struct{}

	// remoteQueue holds remote replies that arrived while no prompt or ask
	// was waiting (mid-turn, or later replies of a multi-message poll). Fed
	// FIFO into the next requestInputMsg ONLY — never into an ask, which would
	// apply a session-directed reply as the answer to a question it was never
	// meant for (PR #7 review round 2). An acknowledged remote message is
	// never dropped silently.
	remoteQueue []string

	// turn/status
	turn          int
	turnStart     time.Time
	elapsed       time.Duration
	lastUsage     *agent.Usage
	liveUsage     *agent.Usage // THIS turn's running total from AgentEventUsage; lastUsage stays the previous turn's until TurnEnd
	model         string
	effort        string
	planMode      bool
	contextWindow int
	// lockLost is set by lockLostMsg (D5, session-lock review round 2):
	// this process no longer owns its session lock, persistence is
	// suspended, and View() must show that on EVERY frame — idle or mid-
	// turn — until a later lockLostMsg{lost: false} (from a successful
	// /new) clears it. Unlike a one-off Info() line, this survives
	// scrollback and re-renders for as long as it stays true.
	lockLost bool

	// input history
	history    []string
	histIdx    int
	savedInput string
	histStore  *historyStore // file load/save helpers

	// slash-command autocomplete
	suggestions []slashCmd
	suggestIdx  int

	// pendingImages holds images attached via Ctrl+V clipboard paste, to be
	// sent with the next submitted message.
	pendingImages []models.MessageImage

	// subagentTasks holds the live status line for each active subagent
	// task, rendered in the live region (not scrollback) so each task
	// updates in place independently, keyed by TaskID. Order is insertion
	// order (first-started first).
	subagentTasks []subagentTaskLine

	// taskMode is the subagent inspector, entered with Ctrl+T. It is a
	// separate mode on purpose: up/down already drive completion candidates
	// and input history, so capturing them whenever a subagent happens to be
	// running would break ordinary typing for the length of a fan-out.
	taskMode bool
	taskSel  int
	// cancelTaskCh carries the task ID the user asked to cancel. Buffered and
	// non-blocking, like interruptCh — a UI keypress must never block on a
	// consumer that is busy.
	cancelTaskCh chan string
}

// taskSelectionMarker flags the selected entry in task mode.
const taskSelectionMarker = "\u25c0"

// subagentTaskLine is one entry in tuiModel.subagentTasks: the status of a
// single subagent task. Entries survive their terminal event and are only
// dropped when the turn ends — a task that vanishes the moment it finishes
// makes a fan-out of four look like one, which is exactly how "4 dispatched,
// 1 visible" happened.
type subagentTaskLine struct {
	taskID      string
	description string
	agentType   string // e.g., "coder", "tester", "bash"
	startedAt   time.Time
	spinnerIdx  int
	// finishedAt freezes the entry's clock when it resolves. Resolved tasks
	// stay in the block until the turn ends, so without this a task that
	// finished at 40s keeps counting up to whatever the slowest sibling
	// reaches — the final summary then reports a duration it never took.
	finishedAt time.Time
	// phase / phaseSince are the current activity and when it started, so the
	// detail line can show "思考中… 42s" while a model turn runs instead of
	// pinning the last finished tool call there for minutes.
	phase      string
	phaseSince time.Time
	// lastPing is when this task last proved it was alive (any progress
	// event). A model turn that goes silent for subagentStallAfter says so.
	lastPing time.Time

	// Live progress, from TaskEvent's structured fields.
	currentTool string
	toolArgs    string
	toolCalls   int
	tokens      int
	// lastMessage is the free-text progress from TaskEvent.Message, shown when
	// no structured tool info is available — an event source that only fills
	// Message must still render.
	lastMessage string
	// status is "" while running, else "done" / "failed" / "cancelled".
	status string
	// woundDown is TaskEvent.WoundDownReason: non-empty when this task was
	// forced into a graceful wrap-up (the wall clock or the tool budget) and
	// so answered with less than it set out to cover. A wound-down run still
	// reports "done", so without this the line reads the same as a clean one.
	woundDown string
	endNote   string // error text or completion description
	history   []subagentHistoryEntry
	expanded  bool
}

// subagentHistoryEntry is one tool the subagent ran.
type subagentHistoryEntry struct {
	tool       string
	args       string
	status     string // running / ok / error
	durationMS int64
}

// maxSubagentHistory bounds the per-task activity ring. A subagent can run for
// hours; without a bound its history grows for the whole session. Oldest
// entries are dropped first — the recent ones are what answer "where is it
// stuck right now".
const maxSubagentHistory = 50

// maxLiveSubagentLines caps how many subagent status lines View() renders in
// the live region at once. Beyond the cap, the remainder collapses into a
// single "+N more" summary line so a wide fan-out (e.g. 12 concurrent tasks)
// can't push the input prompt off-screen. Every task stays tracked in
// m.subagentTasks regardless — only the rendering is bounded.
const maxLiveSubagentLines = 5

func newTUIModel(status BannerInfo) *tuiModel {
	styles := DefaultStyles()

	ta := textarea.New()
	promptStr := styles.UserPrompt.Render("> ")
	ta.SetPromptFunc(2, func(textarea.PromptInfo) string { return promptStr })
	ta.Placeholder = "输入消息  ·  Alt+Enter 换行  ·  /help"
	ta.ShowLineNumbers = false
	ta.DynamicHeight = true
	ta.MinHeight = 1
	ta.MaxHeight = 10
	ta.SetWidth(80)
	ta.Focus()

	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = styles.Highlight

	return &tuiModel{
		styles:        styles,
		ta:            ta,
		sp:            sp,
		histIdx:       -1,
		askSel:        -1,
		model:         status.Model,
		effort:        status.Effort,
		interruptCh:   make(chan struct{}, 1),
		cancelTaskCh:  make(chan string, 8),
		histStore:     newHistoryStore(),
		renderMD:      true,
		contextWindow: status.ContextWindow,
	}
}

func (m *tuiModel) Init() tea.Cmd {
	// The spinner is only ticked while the agent is active (started in
	// turnStartMsg), so it does not redraw the idle prompt.
	return textarea.Blink
}

func (m *tuiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.liveMD, m.liveMDSrcLen = "", 0
		w := msg.Width - 4
		if w < 10 {
			w = 10
		}
		m.ta.SetWidth(w)
		return m, nil

	case tea.KeyPressMsg:
		return m.handleKey(msg)

	case spinner.TickMsg:
		// Drop ticks (and stop rescheduling) when idle so the spinner loop ends
		// between turns instead of redrawing the prompt forever.
		if !m.ticking() {
			return m, nil
		}
		var cmd tea.Cmd
		m.sp, cmd = m.sp.Update(msg)
		// The spinner rejects a tick from a superseded chain (stale tag) by
		// returning no cmd; stepping the subagent frames on it anyway would
		// spin them at double speed whenever two chains briefly overlap.
		if cmd == nil {
			return m, nil
		}
		// Step the subagent spinners on the same ~10fps clock as the main one.
		// They used to advance on the 1s elapsed tick, which is slow enough
		// that a fan-out reads as frozen rather than working.
		for i := range m.subagentTasks {
			if m.subagentTasks[i].status != "" {
				continue // resolved: it shows a terminal mark, not a spinner
			}
			m.subagentTasks[i].spinnerIdx = (m.subagentTasks[i].spinnerIdx + 1) % len(subagentSpinners)
		}
		return m, cmd

	case historyMsg:
		m.history = msg.items
		return m, nil

	case exitDisarmMsg:
		if msg.seq == m.exitArmSeq {
			m.exitArmed = false
		}
		return m, nil

	case elapsedTickMsg:
		if msg.gen == m.tickGen && m.ticking() {
			if m.agentActive {
				m.elapsed = time.Since(m.turnStart)
			}
			// The subagent spinners step on the spinner tick (see
			// spinner.TickMsg above); this tick only advances the clocks. It
			// still has to fire once a second even when nothing else changes,
			// because the elapsed/phase counters in the block are what prove
			// the run is alive between events.
			return m, m.elapsedTick()
		}
		return m, nil

	case printMsg:
		return m, commit(msg.text)

	case waitStartMsg:
		m.waitActive = true
		m.waitReason = msg.reason
		m.waitStart = time.Now()
		m.inputVisible = false
		return m, tea.Batch(commit(m.styles.Dim.Render("  ⌛ "+msg.reason+" — Ctrl+C 停止等待")), m.startTicks())

	case waitEndMsg:
		m.waitActive = false
		m.waitReason = ""
		// Visibility is restored by the next ReadPrompt (requestInputMsg),
		// which is what actually owns the input box between REPL phases —
		// forcing it visible here would show an input whose submissions
		// nobody is waiting to read while the loop still has gh work left.
		return m, nil

	case flushSubagentMsg:
		// The same commit-and-clear turnEndMsg performs for the fan-out block,
		// for reviewer dispatches that resolve outside any live turn — after
		// TurnEnd (gate, mission, PR loop) or with no turn at all (/review).
		// Without it the resolved line stays pinned in the live region forever.
		if block := m.subagentSummaryBlock(); block != "" {
			m.clearSubagentBlock()
			return m, commit(block)
		}
		return m, nil

	case turnStartMsg:
		m.turn = msg.turn
		m.turnStart = time.Now()
		m.elapsed = 0
		m.agentActive = true
		m.inputVisible = false
		m.aiPartial = ""
		m.activeTools = nil
		m.liveUsage = nil
		userLine := fmt.Sprintf("%s %s", m.styles.UserPrompt.Render("›"), msg.input)
		return m, tea.Batch(commit(userLine), m.startTicks())

	case agentEventMsg:
		return m, m.handleAgentEvent(msg.evt)

	case subagentEventMsg:
		return m, m.handleSubagentEvent(msg.evt)

	case turnEndMsg:
		m.lastUsage = msg.usage
		m.agentActive = false
		m.activeTools = nil
		var lines []string
		if f := m.flushPartial(); f != "" {
			lines = append(lines, f)
		}
		// The fan-out block commits here, once, after the streamed text and
		// before the stats line — terminal task events deliberately commit
		// nothing of their own.
		if block := m.subagentSummaryBlock(); block != "" {
			lines = append(lines, block)
		}
		m.clearSubagentBlock()
		lines = append(lines, m.statsLine())
		return m, commit(strings.Join(lines, "\n"))

	case interruptedMsg:
		m.agentActive = false
		m.activeTools = nil
		var lines []string
		if f := m.flushPartial(); f != "" {
			lines = append(lines, f)
		}
		// An interrupted turn still committed real subagent work — losing the
		// block here would discard the record of what actually ran.
		if block := m.subagentSummaryBlock(); block != "" {
			lines = append(lines, block)
		}
		m.clearSubagentBlock()
		lines = append(lines, m.styles.Dim.Render("  ⎿ 已中断。"))
		return m, commit(strings.Join(lines, "\n"))

	case statusMsg:
		m.model = msg.model
		m.effort = msg.effort
		m.planMode = msg.planMode
		return m, nil

	case contextStateMsg:
		if msg.contextWindow >= 0 {
			m.contextWindow = msg.contextWindow
		}
		if msg.contextTokens == 0 {
			m.lastUsage = nil
		} else if msg.contextTokens > 0 {
			if m.lastUsage == nil {
				m.lastUsage = &agent.Usage{}
			}
			m.lastUsage.ContextTokens = msg.contextTokens
		}
		return m, nil

	case lockLostMsg:
		m.lockLost = msg.lost
		return m, nil

	case requestInputMsg:
		m.inputReply = msg.reply
		m.inputVisible = true
		m.clearAsk()
		m.exitArmed = false
		m.histIdx = -1
		m.ta.SetValue("")
		m.ta.Focus()
		m.feedQueuedRemote()
		return m, textarea.Blink

	case askQuestionMsg:
		m.inputReply = msg.reply
		m.inputVisible = true
		m.askActive = true
		m.askQuestion = msg.question
		m.askOptions = msg.options
		m.askSel = -1
		if msg.hasInitialSel && msg.initialSel >= 0 && msg.initialSel < len(msg.options) {
			m.askSel = msg.initialSel
		}
		m.askEfforts = msg.efforts
		m.askEffortSel = 0
		if msg.effortSel >= 0 && msg.effortSel < len(msg.efforts) {
			m.askEffortSel = msg.effortSel
		}
		m.askHeader = m.renderAskHeader()
		m.ta.SetValue("")
		m.ta.Focus()
		// Deliberately NOT feedQueuedRemote: a reply queued before this ask
		// opened was addressed to the SESSION, not to this question — feeding
		// it here would apply a mid-turn follow-up as the answer to whatever
		// the agent happens to ask next (PR #7 review round 2). Only a reply
		// arriving while the ask is already showing answers it, via the
		// immediate path in remoteInputMsg below.
		return m, textarea.Blink

	case remoteInputMsg:
		// A remote reply submits while a prompt or ask is actually waiting;
		// anything else (mid-turn, or later replies of one multi-message poll)
		// queues FIFO and is fed to the next PROMPT only — an acknowledged
		// remote message is never silently dropped (PR #7 review issue 1) and
		// never stolen by a question it was not meant for (round 2).
		if m.inputReply != nil && (m.inputVisible || m.askActive) {
			m.submitInput(inputResult{value: msg.text})
			return m, nil
		}
		m.remoteQueue = append(m.remoteQueue, msg.text)
		slog.Info("hook control reply queued (no prompt waiting)", "queue_len", len(m.remoteQueue), "preview", clip(msg.text, 80))
		return m, nil
	}

	// Forward anything else to the textarea while it is active.
	if m.inputVisible {
		var cmd tea.Cmd
		m.ta, cmd = m.ta.Update(msg)
		m.syncAskSelection()
		return m, cmd
	}
	return m, nil
}

func (m *tuiModel) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// Task-mode keys are handled first, but ONLY while the mode is engaged, so
	// every binding below behaves exactly as before outside it.
	if m.taskMode {
		if handled, model, cmd := m.handleTaskModeKey(msg); handled {
			return model, cmd
		}
	}
	key := msg.String()
	if key != "ctrl+c" {
		m.exitArmed = false
	}
	switch key {
	case "ctrl+t":
		if len(m.subagentTasks) == 0 {
			return m, nil
		}
		m.taskMode = !m.taskMode
		m.taskSel = 0
		return m, nil

	case "ctrl+c":
		switch {
		case m.askActive:
			m.submitInput(inputResult{err: errInterrupted})
			return m, nil
		case m.agentActive:
			select {
			case m.interruptCh <- struct{}{}:
			default:
			}
			return m, nil
		case m.waitActive:
			// A REPL-side wait (CI poll) takes the same interrupt path a running
			// turn does — before inputVisible, or Ctrl+C would clear the prompt
			// instead of stopping the wait (round-2 review issue 2).
			select {
			case m.interruptCh <- struct{}{}:
			default:
			}
			return m, nil
		case m.inputVisible:
			if strings.TrimSpace(m.ta.Value()) != "" {
				m.ta.SetValue("")
				m.suggestions = nil
				m.suggestIdx = 0
				return m, nil
			}
			if m.exitArmed {
				m.submitInput(inputResult{err: errInterrupted})
				return m, nil
			}
			m.exitArmed = true
			m.exitArmSeq++
			seq := m.exitArmSeq
			return m, tea.Tick(exitConfirmWindow, func(time.Time) tea.Msg { return exitDisarmMsg{seq: seq} })
		}
		return m, nil

	case "ctrl+d":
		if m.inputVisible && strings.TrimSpace(m.ta.Value()) == "" {
			m.submitInput(inputResult{err: io.EOF})
		}
		return m, nil

	case "ctrl+v":
		// Try to read an image from the system clipboard. If the clipboard
		// has an image, attach it and consume the event. If not, fall
		// through to the default handler so the textarea performs a normal
		// text paste.
		if m.inputVisible && m.tryPasteClipboardImage() {
			return m, nil
		}

	case "ctrl+r":
		// Toggle AI output between markdown and raw, and re-emit the last reply
		// in the new mode so you can flip the same message back and forth
		// (raw = copyable source, markdown = rendered).
		m.renderMD = !m.renderMD
		mode := "原始文本（可复制）"
		if m.renderMD {
			mode = "markdown"
		}
		lines := []string{m.styles.Dim.Render("  ⎿ 输出：" + mode)}
		if last := m.renderLastMessage(); last != "" {
			lines = append(lines, last)
		}
		return m, commit(strings.Join(lines, "\n"))

	case "tab":
		if len(m.suggestions) > 0 {
			m.applySuggestion()
			return m, nil
		}

	case "esc":
		if m.askActive && len(m.askEfforts) > 0 && m.ta.Value() == "" {
			m.submitInput(inputResult{})
			return m, nil
		}
		if len(m.suggestions) > 0 {
			m.suggestions = nil
			m.suggestIdx = 0
			return m, nil
		}
		// Clear pending clipboard images if any.
		if len(m.pendingImages) > 0 {
			m.pendingImages = nil
			return m, nil
		}

	case "enter":
		if !m.inputVisible {
			return m, nil
		}
		// Suggestion selected → complete instead of submitting.
		if len(m.suggestions) > 0 {
			m.applySuggestion()
			return m, nil
		}
		// Modifier+Enter inserts a newline.
		if msg.Mod != 0 {
			var cmd tea.Cmd
			m.ta, cmd = m.ta.Update(msg)
			m.updateSuggestions()
			m.syncAskSelection()
			return m, cmd
		}
		val := m.ta.Value()
		if m.askActive && strings.TrimSpace(val) == "" && m.askSel >= 0 && m.askSel < len(m.askOptions) {
			m.submitInput(inputResult{value: strconv.Itoa(m.askSel + 1)})
			return m, nil
		}
		// Allow submit with empty text if there are pending images.
		if !m.askActive && strings.TrimSpace(val) == "" && len(m.pendingImages) == 0 {
			return m, nil
		}
		if !m.askActive {
			m.recordHistory(val)
		}
		m.submitInput(inputResult{value: val})
		return m, nil

	case "up":
		if n := len(m.suggestions); n > 0 {
			m.suggestIdx = (m.suggestIdx - 1 + n) % n
			return m, nil
		}
		if m.moveAskSelection(-1) {
			return m, nil
		}
		if m.inputVisible && !m.askActive && !strings.Contains(m.ta.Value(), "\n") && len(m.history) > 0 {
			if m.histIdx == -1 {
				m.savedInput = m.ta.Value()
			}
			if m.histIdx < len(m.history)-1 {
				m.histIdx++
				m.ta.SetValue(m.history[m.histIdx])
				m.ta.CursorEnd()
			}
			return m, nil
		}

	case "down":
		if n := len(m.suggestions); n > 0 {
			m.suggestIdx = (m.suggestIdx + 1) % n
			return m, nil
		}
		if m.moveAskSelection(1) {
			return m, nil
		}
		if m.inputVisible && !m.askActive && m.histIdx >= 0 {
			m.histIdx--
			if m.histIdx == -1 {
				m.ta.SetValue(m.savedInput)
			} else {
				m.ta.SetValue(m.history[m.histIdx])
			}
			m.ta.CursorEnd()
			return m, nil
		}

	case "left":
		if m.moveAskEffort(-1) {
			return m, nil
		}

	case "right":
		if m.moveAskEffort(1) {
			return m, nil
		}
	}

	if m.inputVisible {
		var cmd tea.Cmd
		m.ta, cmd = m.ta.Update(msg)
		m.updateSuggestions()
		m.syncAskSelection()
		return m, cmd
	}
	return m, nil
}

// moveAskSelection steps the highlighted choice of an active ask. It only
// engages while the answer box is empty, so arrows still move the cursor
// through a typed multi-line answer. Reports whether the key was consumed.
func (m *tuiModel) moveAskSelection(delta int) bool {
	n := len(m.askOptions)
	if !m.askActive || n == 0 || m.ta.Value() != "" {
		return false
	}
	switch {
	case m.askSel < 0 && delta > 0:
		m.askSel = 0
	case m.askSel < 0:
		m.askSel = n - 1
	default:
		m.askSel = (m.askSel + delta + n) % n
	}
	m.askHeader = m.renderAskHeader()
	return true
}

func (m *tuiModel) moveAskEffort(delta int) bool {
	n := len(m.askEfforts)
	if !m.askActive || n == 0 || m.ta.Value() != "" {
		return false
	}
	m.askEffortSel = (m.askEffortSel + delta + n) % n
	m.askHeader = m.renderAskHeader()
	return true
}

// syncAskSelection drops the option highlight once the answer box has text:
// Enter submits the typed text then, and a lingering ▸ would claim otherwise.
func (m *tuiModel) syncAskSelection() {
	if m.askActive && m.askSel >= 0 && m.ta.Value() != "" {
		m.askSel = -1
		m.askHeader = m.renderAskHeader()
	}
}

// tryPasteClipboardImage attempts to read an image from the system clipboard.
// If successful, it saves the optimized image to a temp file (so vision MCP
// tools can access it by path), appends it to pendingImages, and inserts an
// [image:/path] token into the textarea. Returns false if the clipboard has
// no image or processing fails, so the caller falls through to text-paste.
func (m *tuiModel) tryPasteClipboardImage() bool {
	raw, err := imageproc.ReadClipboardImage()
	if err != nil || len(raw) == 0 {
		return false
	}

	result, err := imageproc.Optimize(raw, imageproc.DefaultOptions)
	if err != nil {
		return false
	}

	// Save to temp file so vision MCP tools can access by path.
	ext := ".jpg"
	if result.MimeType == "image/png" {
		ext = ".png"
	}
	tmpFile, err := os.CreateTemp("", "deepai-clipboard-*"+ext)
	if err != nil {
		return false
	}
	imgBytes, err := base64.StdEncoding.DecodeString(result.Base64)
	if err != nil {
		tmpFile.Close()
		os.Remove(tmpFile.Name())
		return false
	}
	if _, err := tmpFile.Write(imgBytes); err != nil {
		tmpFile.Close()
		os.Remove(tmpFile.Name())
		return false
	}
	tmpFile.Close()

	idx := len(m.pendingImages)
	m.pendingImages = append(m.pendingImages, models.MessageImage{
		MimeType: result.MimeType,
		Base64:   result.Base64,
	})
	// Insert path placeholder so the model can call MCP vision tools.
	m.ta.InsertString(fmt.Sprintf("[image#%d:%s] ", idx, tmpFile.Name()))
	return true
}

// submitInput delivers a result to the waiting ReadPrompt/AskQuestion call and
// hides the input box.
func (m *tuiModel) submitInput(r inputResult) {
	// Attach any pending clipboard images to the result (only for normal
	// prompt submissions, not for tool-question answers).
	if r.images == nil && len(m.pendingImages) > 0 && !m.askActive {
		r.images = m.pendingImages
	}
	if r.err == nil && strings.TrimSpace(r.value) != "" && len(m.askEfforts) > 0 && m.askEffortSel >= 0 && m.askEffortSel < len(m.askEfforts) {
		r.effort = m.askEfforts[m.askEffortSel]
	}
	if m.inputReply != nil {
		m.inputReply <- r
		m.inputReply = nil
	}
	m.inputVisible = false
	m.clearAsk()
	m.exitArmed = false
	m.ta.SetValue("")
	m.suggestions = nil
	m.suggestIdx = 0
	m.pendingImages = nil
}

func (m *tuiModel) clearAsk() {
	m.askActive = false
	m.askHeader = ""
	m.askQuestion = ""
	m.askOptions = nil
	m.askSel = -1
	m.askEfforts = nil
	m.askEffortSel = 0
}

// ticking reports whether something on screen needs the spinner and the
// once-a-second clock: an agent turn or a REPL-side wait.
func (m *tuiModel) ticking() bool { return m.agentActive || m.waitActive }

// feedQueuedRemote submits the oldest queued remote reply to a JUST-ARRIVED
// REPL prompt (the requestInputMsg handler calls it after wiring the reply
// channel). One item per prompt — the rest stay queued for the prompts after
// that, FIFO. Asks never consume the queue (see remoteQueue's comment).
func (m *tuiModel) feedQueuedRemote() {
	if len(m.remoteQueue) == 0 || m.inputReply == nil {
		return
	}
	next := m.remoteQueue[0]
	m.remoteQueue = m.remoteQueue[1:]
	slog.Info("hook control reply fed from queue", "preview", clip(next, 80))
	m.submitInput(inputResult{value: next})
}
func (m *tuiModel) recordHistory(val string) {
	if strings.TrimSpace(val) == "" {
		return
	}
	m.histIdx = -1
	// Re-running the previous input must not cost an extra Up per repeat.
	if len(m.history) > 0 && m.history[0] == val {
		return
	}
	m.history = append([]string{val}, m.history...)
	if len(m.history) > maxHistory {
		m.history = m.history[:maxHistory]
	}
}

// updateSuggestions recomputes the slash-command popup from the current input.
// Suggestions show only while the command token is being typed (leading "/",
// no space/newline yet); once the user moves on to arguments they disappear.
func (m *tuiModel) updateSuggestions() {
	prev := len(m.suggestions)
	m.suggestions = nil
	if m.askActive {
		m.suggestIdx = 0
		return
	}
	val := m.ta.Value()
	if !strings.HasPrefix(val, "/") || strings.ContainsAny(val, " \n") {
		m.suggestIdx = 0
		return
	}
	m.suggestions = matchSlashCommands(val[len("/"):])
	if len(m.suggestions) != prev || m.suggestIdx >= len(m.suggestions) {
		m.suggestIdx = 0
	}
}

// applySuggestion completes the input to the selected command and dismisses the
// popup, leaving a trailing space so the user can type arguments.
func (m *tuiModel) applySuggestion() {
	if m.suggestIdx < 0 || m.suggestIdx >= len(m.suggestions) {
		return
	}
	m.ta.SetValue("/" + m.suggestions[m.suggestIdx].Name + " ")
	m.ta.CursorEnd()
	m.suggestions = nil
	m.suggestIdx = 0
}

// maxSuggestionLines caps the slash-command popup. A bare "/" matches every
// command, which would otherwise shove the prompt up by two dozen rows.
const maxSuggestionLines = 8

// renderSuggestions draws the slash-command popup, highlighting the selection.
// When the matches exceed maxSuggestionLines, a window scrolls with the
// selection and a footer shows the position.
func (m *tuiModel) renderSuggestions() string {
	start, end := suggestionWindow(len(m.suggestions), m.suggestIdx, maxSuggestionLines)
	var lines []string
	for i := start; i < end; i++ {
		c := m.suggestions[i]
		line := m.fitLine(fmt.Sprintf("  /%s  %s", padRight(c.Name, 10), c.Desc), 1)
		if i == m.suggestIdx {
			lines = append(lines, m.styles.Highlight.Render("▸"+line))
		} else {
			lines = append(lines, m.styles.Dim.Render(" "+line))
		}
	}
	if n := len(m.suggestions); end-start < n {
		lines = append(lines, m.styles.Dim.Render(fmt.Sprintf("   ↑↓ %d/%d · Tab 补全 · Esc 关闭", m.suggestIdx+1, n)))
	}
	return strings.Join(lines, "\n")
}

// suggestionWindow returns the [start, end) slice of n items to show so that
// sel stays visible within at most limit rows.
func suggestionWindow(n, sel, limit int) (int, int) {
	if n <= limit {
		return 0, n
	}
	start := sel - limit/2
	if start < 0 {
		start = 0
	}
	if start+limit > n {
		start = n - limit
	}
	return start, start + limit
}

// lineBudget is the display width a single committed or live line may use
// before it is truncated. Falls back to the historical 120 columns until the
// first WindowSizeMsg arrives. Never wider than the screen, however narrow:
// a floor above the real width would silently void the one-row guarantee.
func (m *tuiModel) lineBudget() int {
	if m.width <= 0 {
		return 120
	}
	if m.width <= 1 {
		return 1
	}
	return m.width - 1
}

// fitLine truncates s (raw, no ANSI) so that, after reserved columns of
// prefix the caller adds, it still fits the terminal on one row.
func (m *tuiModel) fitLine(s string, reserved int) string {
	limit := m.lineBudget() - reserved
	if lipgloss.Width(s) <= limit {
		return s
	}
	if limit <= 1 {
		return truncateWidth(s, max(limit, 0))
	}
	return truncateWidth(s, limit-1) + "…"
}

// fitStyled is fitLine for a line that already carries ANSI styling (the
// busy and footer lines are assembled from differently styled parts).
func (m *tuiModel) fitStyled(s string) string {
	return lipgloss.NewStyle().MaxWidth(m.lineBudget()).Render(s)
}

func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// startTicks (re)starts the spinner and the once-a-second clock. A tick from
// the previous chain may still be queued — a turn ending and a CI wait
// starting are usually well under a second apart — so the clock chain is
// generation-tagged and a stale tick dies instead of renewing alongside the
// new one. The spinner deduplicates its own chains by tag.
func (m *tuiModel) startTicks() tea.Cmd {
	m.tickGen++
	return tea.Batch(m.sp.Tick, m.elapsedTick())
}

func (m *tuiModel) elapsedTick() tea.Cmd {
	gen := m.tickGen
	return tea.Tick(time.Second, func(time.Time) tea.Msg { return elapsedTickMsg{gen: gen} })
}

// flushPartial returns the styled trailing assistant line (if any) for commit
// and clears it.
func (m *tuiModel) flushPartial() string {
	if m.aiPartial == "" {
		return ""
	}
	raw := m.aiPartial
	m.aiPartial = ""
	m.liveMD, m.liveMDSrcLen = "", 0
	m.lastAIRaw = raw
	if m.renderMD {
		if md := m.renderMarkdown(raw); md != "" {
			return md
		}
	}
	return m.styles.Assistant.Render(raw)
}

// renderLastMessage formats the last AI reply in the current output mode
// (rendered markdown or raw source). Used by the ctrl+r toggle to re-show the
// same message after flipping modes. Empty when there is no prior reply.
func (m *tuiModel) renderLastMessage() string {
	if strings.TrimSpace(m.lastAIRaw) == "" {
		return ""
	}
	if m.renderMD {
		if md := m.renderMarkdown(m.lastAIRaw); md != "" {
			return md
		}
	}
	return m.lastAIRaw
}

func (m *tuiModel) handleAgentEvent(evt agent.AgentEvent) tea.Cmd {
	switch evt.Type {
	case agent.AgentEventTextChunk:
		if evt.Text == "" {
			return nil
		}
		// Accumulate the whole message; it is markdown-rendered and committed as
		// one block at the next message boundary (tool call, turn end). The live
		// region shows the raw stream until then.
		m.aiPartial += evt.Text
		return nil

	case agent.AgentEventToolCallStart:
		// Nested run_code child events (ParentID set) render indented and
		// never touch the top-level tool bookkeeping (§7.2 Phase 2).
		if te := evt.ToolEvent; te != nil && te.ParentID != "" {
			if line := m.nestedToolLine(te, true); line != "" {
				return m.commitWithFlush(line)
			}
			return nil
		}
		if name, _ := toolEventNamePreview(evt); name != "" {
			m.activeTools = append(m.activeTools, name)
		}
		line := m.toolStartLine(evt)
		if line == "" {
			return nil
		}
		return m.commitWithFlush(line)

	case agent.AgentEventToolCallEnd:
		if te := evt.ToolEvent; te != nil && te.ParentID != "" {
			if line := m.nestedToolLine(te, false); line != "" {
				return m.commitWithFlush(line)
			}
			return nil
		}
		if name, _ := toolEventNamePreview(evt); name != "" {
			m.finishActiveTool(name)
		}
		line := m.toolEndLine(evt)
		if line == "" {
			return nil
		}
		return m.commitWithFlush(line)

	case agent.AgentEventError:
		msg := evt.Err
		if evt.Error != nil {
			msg = evt.Error.Message
		}
		return m.commitWithFlush(m.styles.Error.Render("  错误：" + msg))

	case agent.AgentEventUsage:
		m.liveUsage = evt.Usage
		return nil

	case agent.AgentEventCompact:
		if evt.CompactStats == nil {
			return nil
		}
		if after := evt.CompactStats.AfterTokens; after > 0 {
			if m.liveUsage != nil {
				u := *m.liveUsage
				u.ContextTokens = after
				m.liveUsage = &u
			} else if m.lastUsage != nil {
				u := *m.lastUsage
				u.ContextTokens = after
				m.lastUsage = &u
			}
		}
		return m.commitWithFlush(m.styles.Compaction.Render(compactLine(evt.CompactStats)))
	}
	return nil
}

func (m *tuiModel) handleSubagentEvent(evt subagent.TaskEvent) tea.Cmd {
	switch evt.Type {
	case "task_started":
		desc := evt.Description
		if len([]rune(desc)) > 80 {
			desc = string([]rune(desc)[:77]) + "..."
		}
		// AgentType arrives as its own field now. It used to be scraped out of
		// the description by looking for "[...]", which mis-parsed any
		// description that merely contained a bracket.
		m.setSubagentLineWithInfo(evt.TaskID, desc, evt.AgentType)
		return nil

	case "task_running":
		m.recordSubagentProgress(evt)
		// lastMessage is the fallback rendering for an event source that fills
		// nothing but Message; "task started" is the pool's own placeholder and
		// says less than the phase the recorder just derived.
		if msg := strings.TrimSpace(evt.Message); msg != "" && msg != "task started" {
			m.setSubagentMessage(evt.TaskID, msg)
		}
		if len(evt.Skills) > 0 {
			label := strings.Join(evt.Skills, ", ")
			if evt.AgentType != "" {
				label += " [" + evt.AgentType + "]"
			}
			return m.commitWithFlush(m.styles.Highlight.Render("  ✦ 使用技能：" + label))
		}
		return nil

	// Terminal events resolve the entry in place and commit NOTHING: the whole
	// block is committed once when the turn ends (see subagentSummaryBlock).
	// Committing here as well would print every task twice.
	case "task_completed":
		desc := strings.TrimSpace(evt.Description)
		if desc == "" {
			desc = "done"
		}
		m.setSubagentWoundDown(evt.TaskID, evt.WoundDownReason)
		m.resolveSubagentLine(evt.TaskID, "done", desc)
		return nil
	case "task_timed_out":
		m.resolveSubagentLine(evt.TaskID, "failed", "超时："+evt.Error)
		return nil
	case "task_failed":
		errMsg := evt.Error
		if errMsg == "" {
			errMsg = evt.Message
		}
		m.resolveSubagentLine(evt.TaskID, "failed", errMsg)
		return nil
	case "task_cancelled":
		errMsg := evt.Error
		if errMsg == "" {
			errMsg = evt.Message
		}
		m.resolveSubagentLine(evt.TaskID, "cancelled", errMsg)
		return nil
	}
	return nil
}

// handleTaskModeKey consumes the inspector's bindings. The bool reports
// whether the key was consumed; anything it does not recognise falls through
// to the normal handler.
func (m *tuiModel) handleTaskModeKey(msg tea.KeyPressMsg) (bool, tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "ctrl+t":
		m.taskMode = false
		return true, m, nil
	case "up":
		if m.taskSel > 0 {
			m.taskSel--
		}
		return true, m, nil
	case "down":
		if m.taskSel < len(m.subagentTasks)-1 {
			m.taskSel++
		}
		return true, m, nil
	case "enter":
		if t := m.selectedTask(); t != nil {
			t.expanded = !t.expanded
		}
		return true, m, nil
	case "ctrl+x":
		t := m.selectedTask()
		// A finished task has nothing to cancel; sending anyway would race a
		// result that has already been recorded.
		if t == nil || t.status != "" {
			return true, m, nil
		}
		select {
		case m.cancelTaskCh <- t.taskID:
		default:
		}
		return true, m, nil
	}
	return false, m, nil
}

// selectedTask returns the entry under the cursor, or nil when the selection
// is stale (the block can be cleared while the mode is engaged).
func (m *tuiModel) selectedTask() *subagentTaskLine {
	if m.taskSel < 0 || m.taskSel >= len(m.subagentTasks) {
		return nil
	}
	return &m.subagentTasks[m.taskSel]
}

// subagentStallAfter is how long a running task may go without a single
// progress event before the detail line says so. Longer than the ping
// interval on the emitting side (pkg/agent's subagentPingInterval) by a wide
// margin, so ordinary jitter never trips it.
const subagentStallAfter = 45 * time.Second

// setPhase switches the task's activity, restarting the phase clock only on an
// actual change — a ping for the phase already showing must not reset the "how
// long has it been thinking" counter to zero every second.
func (t *subagentTaskLine) setPhase(phase string) {
	if t.phase == phase {
		return
	}
	t.phase = phase
	t.phaseSince = time.Now()
}

// recordSubagentProgress folds a progress event's structured fields into the
// task's live counters and activity ring.
func (m *tuiModel) recordSubagentProgress(evt subagent.TaskEvent) {
	for i := range m.subagentTasks {
		if m.subagentTasks[i].taskID != evt.TaskID {
			continue
		}
		t := &m.subagentTasks[i]
		if evt.AgentType != "" {
			t.agentType = evt.AgentType
		}
		if evt.ToolCalls > 0 {
			t.toolCalls = evt.ToolCalls
		}
		if evt.Tokens > 0 {
			t.tokens = evt.Tokens
		}
		// Any progress event at all proves the task is alive.
		t.lastPing = time.Now()

		switch evt.Phase {
		case subagent.PhaseThinking, subagent.PhaseGenerating:
			// A liveness ping carries no tool: whatever ran last has already
			// finished, so drop it from the line instead of leaving a stale
			// call on screen for the whole model turn.
			t.setPhase(evt.Phase)
			t.currentTool = ""
			t.toolArgs = ""
			return
		}

		if evt.ToolName == "" {
			return
		}
		if evt.ToolStatus == "running" {
			t.setPhase(subagent.PhaseTool)
			t.currentTool = evt.ToolName
			t.toolArgs = evt.ToolArgs
		} else {
			// The call is done; the model is thinking about its result. The
			// tool stays in the history below, just not on the status line.
			t.setPhase(subagent.PhaseThinking)
			t.currentTool = ""
			t.toolArgs = ""
		}
		t.history = append(t.history, subagentHistoryEntry{
			tool:       evt.ToolName,
			args:       evt.ToolArgs,
			status:     evt.ToolStatus,
			durationMS: evt.DurationMS,
		})
		if len(t.history) > maxSubagentHistory {
			// Drop the OLDEST: the recent entries answer "where is it now".
			t.history = t.history[len(t.history)-maxSubagentHistory:]
		}
		return
	}
}

// setSubagentMessage records the free-text progress line for the fallback
// render path.
func (m *tuiModel) setSubagentMessage(taskID, msg string) {
	for i := range m.subagentTasks {
		if m.subagentTasks[i].taskID == taskID {
			m.subagentTasks[i].lastMessage = msg
			return
		}
	}
}

// resolveSubagentLine marks a task finished without removing it, so the whole
// fan-out stays on screen until the turn ends.
func (m *tuiModel) resolveSubagentLine(taskID, status, note string) {
	for i := range m.subagentTasks {
		if m.subagentTasks[i].taskID == taskID {
			m.subagentTasks[i].status = status
			m.subagentTasks[i].endNote = note
			m.subagentTasks[i].currentTool = ""
			m.subagentTasks[i].phase = ""
			if m.subagentTasks[i].finishedAt.IsZero() {
				m.subagentTasks[i].finishedAt = time.Now()
			}
			return
		}
	}
}

// setSubagentWoundDown records why a task stopped early, before
// resolveSubagentLine marks it done. Separate from resolveSubagentLine because
// only a completion carries a reason — a failed or cancelled task already
// explains itself through endNote.
func (m *tuiModel) setSubagentWoundDown(taskID, reason string) {
	if strings.TrimSpace(reason) == "" {
		return
	}
	for i := range m.subagentTasks {
		if m.subagentTasks[i].taskID == taskID {
			m.subagentTasks[i].woundDown = reason
			return
		}
	}
}

// subagentWindDownNote renders the parenthetical for a forced wrap-up. An
// unrecognized reason still renders (verbatim) rather than being swallowed:
// the set lives in pkg/agent, and a new member silently reading as a clean
// completion is the failure this whole field exists to prevent.
func subagentWindDownNote(reason string) string {
	switch strings.TrimSpace(reason) {
	case "":
		return ""
	case "deadline":
		return "\uff08\u8d85\u65f6\u6536\u5c3e\uff09"
	case "tool_budget":
		return "\uff08\u9884\u7b97\u7528\u5c3d\uff09"
	default:
		return "\uff08" + reason + "\uff09"
	}
}

// subagentSummaryBlock renders the finished fan-out for scrollback. Returns ""
// when there is nothing to report, so a turn without subagents commits nothing.
func (m *tuiModel) subagentSummaryBlock() string {
	if len(m.subagentTasks) == 0 {
		return ""
	}
	var b strings.Builder
	for i, t := range m.subagentTasks {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(m.styles.Dim.Render(subagentSummaryLine(t, i == len(m.subagentTasks)-1)))
	}
	return b.String()
}

// clearSubagentBlock drops every entry. Called once the block has been
// committed at turn end.
func (m *tuiModel) clearSubagentBlock() {
	m.subagentTasks = nil
	// Nothing left to inspect: leaving the mode engaged would render a stale
	// selection and swallow the arrow keys.
	m.taskMode = false
	m.taskSel = 0
}

func subagentSummaryLine(t subagentTaskLine, last bool) string {
	branch := "\u251c\u2500"
	if last {
		branch = "\u2514\u2500"
	}
	mark := "\u2713"
	switch t.status {
	case "failed":
		mark = "\u2717"
	case "cancelled", "":
		// The block is only ever committed once the turn is over, so a task
		// still unresolved here is one the turn was interrupted out from
		// under: its terminal event either never fired or lost the race with
		// turnEnd. Marking it cancelled says that; the ellipsis mark it used
		// to get left the last thing on screen reading as a running task.
		mark = "\u2298"
	}
	desc := t.description
	if t.agentType != "" {
		desc = "[" + t.agentType + "] " + desc
	}
	line := fmt.Sprintf("  %s %s %s", branch, mark, desc)
	if t.toolCalls > 0 {
		line += fmt.Sprintf(" \u00b7 %d \u5de5\u5177", t.toolCalls)
	}
	if t.tokens > 0 {
		line += fmt.Sprintf(" \u00b7 %s", formatTokenCount(t.tokens))
	}
	if d := subagentTaskAge(t, time.Now()); d > 0 {
		line += fmt.Sprintf(" \u00b7 %ds", int(d.Seconds()))
	}
	if t.endNote != "" && t.status != "done" {
		line += " \u00b7 " + t.endNote
	}
	return line
}

// subagentDetailLine is the second line of a task entry: what it is doing now
// (or how it ended) plus the running totals. now is passed in rather than read
// here so every entry in one frame shares a single clock.
func subagentDetailLine(t subagentTaskLine, now time.Time, gutter string) string {
	var parts []string
	switch {
	case t.status == "done":
		// endNote is the task's own description for a completed task; echoing
		// it directly under the head line just prints it twice.
		parts = append(parts, "\u5b8c\u6210"+subagentWindDownNote(t.woundDown))
	case t.status != "" && t.endNote != "":
		parts = append(parts, t.endNote)
	case t.status != "":
		parts = append(parts, t.status)
	case t.currentTool != "":
		cur := t.currentTool
		if t.toolArgs != "" {
			cur += " " + t.toolArgs
		}
		parts = append(parts, cur+subagentPhaseAge(t, now))
	// A model turn is where a long task spends most of its time, and it used
	// to render as the last finished tool call sitting there unchanged. Name
	// the phase and clock it, so "not updating" is visibly distinct from
	// "stuck".
	case t.phase == subagent.PhaseThinking:
		parts = append(parts, "\u601d\u8003\u4e2d"+subagentPhaseAge(t, now))
	case t.phase == subagent.PhaseGenerating:
		parts = append(parts, "\u751f\u6210\u4e2d"+subagentPhaseAge(t, now))
	case t.lastMessage != "":
		parts = append(parts, t.lastMessage)
	default:
		parts = append(parts, "\u542f\u52a8\u4e2d\u2026")
	}
	// Silence long enough to be suspicious: distinguishes a model that is
	// still streaming from a provider that has stopped answering. Not applied
	// during a tool call — a slow tool (bash, a big read) produces no pings by
	// design, and its own phase clock above already shows how long it has run.
	if t.status == "" && t.phase != subagent.PhaseTool && !t.lastPing.IsZero() {
		if quiet := now.Sub(t.lastPing); quiet >= subagentStallAfter {
			parts = append(parts, fmt.Sprintf("\u65e0\u54cd\u5e94 %ds", int(quiet.Seconds())))
		}
	}
	if t.toolCalls > 0 {
		parts = append(parts, fmt.Sprintf("%d \u5de5\u5177", t.toolCalls))
	}
	if t.tokens > 0 {
		parts = append(parts, formatTokenCount(t.tokens))
	}
	parts = append(parts, fmt.Sprintf("%ds", int(subagentTaskAge(t, now).Seconds())))
	return gutter + "    " + strings.Join(parts, " \u00b7 ")
}

// subagentTaskAge is the task's wall time: frozen at resolution for a finished
// task, still running for a live one.
func subagentTaskAge(t subagentTaskLine, now time.Time) time.Duration {
	end := now
	if !t.finishedAt.IsZero() {
		end = t.finishedAt
	}
	return end.Sub(t.startedAt)
}

// subagentPhaseAge renders " 12s" for the current activity, or "" when the
// phase clock has not started. Kept separate from the task total so the line
// answers both "how long has this task run" and "how long has it been here".
func subagentPhaseAge(t subagentTaskLine, now time.Time) string {
	if t.phaseSince.IsZero() {
		return ""
	}
	return fmt.Sprintf(" %ds", int(now.Sub(t.phaseSince).Seconds()))
}

// subagentHistoryTail returns at most n most-recent entries.
func subagentHistoryTail(h []subagentHistoryEntry, n int) []subagentHistoryEntry {
	if len(h) <= n {
		return h
	}
	return h[len(h)-n:]
}

func subagentHistoryLine(h subagentHistoryEntry) string {
	mark := "\u2713"
	switch h.status {
	case "error":
		mark = "\u2717"
	case "running":
		mark = "\u22ef"
	}
	line := mark + " " + h.tool
	if h.args != "" {
		line += " " + h.args
	}
	if h.durationMS > 0 {
		line += fmt.Sprintf("  %dms", h.durationMS)
	}
	return line
}

// formatTokenCount keeps the status line narrow: 47000 -> "47k".
func formatTokenCount(n int) string {
	if n >= 1000 {
		return fmt.Sprintf("%dk", n/1000)
	}
	return fmt.Sprintf("%d", n)
}

// setSubagentLineWithInfo creates a new task entry with full metadata.
// Called only when a task first starts (task_started event).
func (m *tuiModel) setSubagentLineWithInfo(taskID, description, agentType string) {
	now := time.Now()
	m.subagentTasks = append(m.subagentTasks, subagentTaskLine{
		taskID:      taskID,
		description: description,
		agentType:   agentType,
		startedAt:   now,
		phaseSince:  now,
		lastPing:    now,
		// Distribute spinner phases so a fan-out doesn't pulse in lockstep.
		spinnerIdx: len(m.subagentTasks) % len(subagentSpinners),
	})
}

// finishActiveTool drops one in-flight call of the named tool. Parallel calls
// of the same tool are indistinguishable by name, and which one ended does not
// matter to the busy line — only how many remain.
func (m *tuiModel) finishActiveTool(name string) {
	for i, t := range m.activeTools {
		if t == name {
			m.activeTools = append(m.activeTools[:i], m.activeTools[i+1:]...)
			return
		}
	}
}

// commitWithFlush commits the trailing assistant partial (if any) before the
// given line, preserving output order.
func (m *tuiModel) commitWithFlush(line string) tea.Cmd {
	if f := m.flushPartial(); f != "" {
		return commit(f + "\n" + line)
	}
	return commit(line)
}

func (m *tuiModel) toolStartLine(evt agent.AgentEvent) string {
	name, preview := toolEventNamePreview(evt)
	if name == "" {
		return ""
	}
	// Bash commands get a full, shell-highlighted block instead of a truncated
	// inline preview so the user can see exactly what is being executed.
	if name == "bash" {
		if cmd := toolEventCommand(evt); strings.TrimSpace(cmd) != "" {
			return m.bashCommandBlock(cmd)
		}
	}
	// run_code scripts get the same block treatment, dim and unhighlighted:
	// the user must see what the script does before its writes land (§7.2).
	if name == "run_code" {
		if script := toolEventArgString(evt, "script"); strings.TrimSpace(script) != "" {
			return m.runCodeScriptBlock(script)
		}
	}
	if preview != "" {
		return m.styles.ToolCall.Render(fmt.Sprintf("  ⚙ %s(%s)…", name, preview))
	}
	return m.styles.ToolCall.Render(fmt.Sprintf("  ⚙ %s…", name))
}

// maxToolCmdLines caps how many command lines a bash block prints before
// collapsing the remainder into a "… (还有 N 行)" footer. Matches the diff
// block cap so multi-line tool output stays consistent in the transcript.
const maxToolCmdLines = 16

// bashCommandBlock renders a bash command as a "⚙ Bash" header followed by the
// full command, shell-syntax-highlighted, one bar-prefixed line per source line.
func (m *tuiModel) bashCommandBlock(cmd string) string {
	lines := strings.Split(strings.TrimRight(cmd, "\n"), "\n")
	var b strings.Builder
	b.WriteString(m.styles.ToolCall.Render("  ⚙ Bash"))
	bar := m.styles.Dim.Render("  │ ")
	shown := 0
	for _, ln := range lines {
		if shown >= maxToolCmdLines {
			break
		}
		// Truncate raw text (no ANSI yet) so width math and highlighting stay correct.
		ln = m.fitLine(ln, lipgloss.Width("  │ "))
		b.WriteString("\n")
		b.WriteString(bar)
		b.WriteString(highlightShellLine(ln))
		shown++
	}
	if more := len(lines) - shown; more > 0 {
		b.WriteString("\n")
		b.WriteString(m.styles.Dim.Render(fmt.Sprintf("  … (还有 %d 行)", more)))
	}
	return b.String()
}

// runCodeScriptBlock renders a "⚙ run_code" header followed by the script,
// one dim bar-prefixed line per source line — same shape as the bash block,
// no syntax highlighting (RUN_CODE_DESIGN §7.2 Phase 1).
func (m *tuiModel) runCodeScriptBlock(script string) string {
	lines := strings.Split(strings.TrimRight(script, "\n"), "\n")
	var b strings.Builder
	b.WriteString(m.styles.ToolCall.Render("  ⚙ run_code"))
	bar := m.styles.Dim.Render("  │ ")
	shown := 0
	for _, ln := range lines {
		if shown >= maxToolCmdLines {
			break
		}
		ln = m.fitLine(ln, lipgloss.Width("  │ "))
		b.WriteString("\n")
		b.WriteString(bar)
		b.WriteString(m.styles.Dim.Render(ln))
		shown++
	}
	if more := len(lines) - shown; more > 0 {
		b.WriteString("\n")
		b.WriteString(m.styles.Dim.Render(fmt.Sprintf("  … (还有 %d 行)", more)))
	}
	return b.String()
}

// toolEventCommand extracts the "command" argument from a bash tool-call event,
// handling both the ToolEvent and ToolCall carriers.
func toolEventCommand(evt agent.AgentEvent) string {
	var args map[string]any
	switch {
	case evt.ToolEvent != nil:
		args = evt.ToolEvent.Arguments
	case evt.ToolCall != nil:
		args = evt.ToolCall.Arguments
	}
	s, _ := args["command"].(string)
	return s
}

// toolEventArgString extracts a string argument from a tool-call event,
// handling both the ToolEvent and ToolCall carriers.
func toolEventArgString(evt agent.AgentEvent, key string) string {
	var args map[string]any
	switch {
	case evt.ToolEvent != nil:
		args = evt.ToolEvent.Arguments
	case evt.ToolCall != nil:
		args = evt.ToolCall.Arguments
	}
	s, _ := args[key].(string)
	return s
}

func (m *tuiModel) toolEndLine(evt agent.AgentEvent) string {
	if evt.ToolEvent == nil {
		return ""
	}
	te := evt.ToolEvent
	icon := "✓"
	useErr := te.Error != ""
	if useErr {
		icon = "✗"
	}
	var detail string
	if te.DurationMS > 0 {
		detail = fmt.Sprintf(" (%.1fs)", float64(te.DurationMS)/1000)
	}
	// For file edits (and, since M5, todo_write), show a colored rendering
	// instead of an opaque preview — renderToolDiff dispatches by tool name
	// and returns "" for anything else, falling through to ResultPreview.
	diff := ""
	if !useErr {
		var data map[string]any
		if te.Result != nil {
			data = te.Result.Data
		}
		diff = m.renderToolDiff(te.Name, te.Arguments, data)
	}
	// Errors and previews are hints, not the full result: keep them on one row
	// so multi-line output (most often an error's) doesn't break the
	// transcript's tree shape.
	if te.Error != "" {
		detail += " " + collapseSpace(te.Error)
	} else if diff == "" && te.ResultPreview != "" {
		detail += " → " + collapseSpace(te.ResultPreview)
	}
	line := m.fitLine(fmt.Sprintf("  ⎿ %s %s%s", icon, te.Name, detail), 0)
	if useErr {
		rendered := m.styles.Error.Render(line)
		if te.Name == "run_code" {
			if w := runCodeWritesLine(te); w != "" {
				rendered += "\n" + m.styles.Dim.Render("  "+w)
			}
		}
		return rendered
	}
	rendered := m.styles.ToolResult.Render(line)
	if diff != "" {
		rendered += "\n" + diff
	}
	// run_code: surface the writes: summary as its own row — what the script
	// wrote must be visible in the transcript even when the preview truncates
	// (RUN_CODE_DESIGN §7.2).
	if te.Name == "run_code" {
		if w := runCodeWritesLine(te); w != "" {
			rendered += "\n" + m.styles.Dim.Render("  "+w)
		}
	}
	if te.Name == "skill" {
		if used := skillUsageFromToolEvent(te); used != "" {
			rendered += "\n" + m.styles.Highlight.Render("  ✦ 使用技能："+used)
		}
	}
	return rendered
}

func skillUsageFromToolEvent(te *agent.ToolCallEvent) string {
	if te == nil || te.Error != "" || te.Result == nil {
		return ""
	}
	if s, _ := te.Result.Data["skill_label"].(string); s != "" {
		return s
	}
	if s, _ := te.Result.Data["skill_name"].(string); s != "" {
		return s
	}
	if s, _ := te.Result.Data["fork_skill_label"].(string); s != "" {
		if a, _ := te.Result.Data["fork_agent_type"].(string); a != "" {
			return s + " → " + a
		}
		return s
	}
	if s, _ := te.Arguments["name"].(string); s != "" {
		return s
	}
	return ""
}

// nestedToolLine renders one run_code child event (§7.2 Phase 2): indented
// one level deeper than the outer ⚙/⎿ lines, dim, so the transcript shows
// the script's calls as a subtree under the run_code block — same tree shape
// subagent visibility uses. isStart picks the ⚙/⎿ glyph pair.
func (m *tuiModel) nestedToolLine(te *agent.ToolCallEvent, isStart bool) string {
	if te == nil {
		return ""
	}
	if isStart {
		return m.styles.Dim.Render(fmt.Sprintf("    ⚙ %s [%s]…", te.Name, te.ID))
	}
	detail := ""
	if te.DurationMS > 0 {
		detail = fmt.Sprintf(" (%dms)", te.DurationMS)
	}
	if te.Error != "" {
		detail += " " + collapseSpace(te.Error)
	}
	// The nested ID suffix distinguishes parallel same-tool calls (two
	// edit_file ends in one batch): the start line already shows it, so the
	// end line must too or the pairs cannot be matched (review Low #2).
	return m.styles.Dim.Render(fmt.Sprintf("    ⎿ %s [%s]%s", te.Name, te.ID, detail))
}

// runCodeWritesLine pulls the "writes: …" summary out of a run_code result's
// rendered text (Content on success, Error on failure) — by contract it is
// the final line and survives every truncation (§6.3).
func runCodeWritesLine(te *agent.ToolCallEvent) string {
	src := ""
	if te.Result != nil {
		src = te.Result.Content
		if src == "" {
			src = te.Result.Error
		}
	}
	if src == "" {
		src = te.Error
	}
	var found string
	for _, ln := range strings.Split(src, "\n") {
		if strings.HasPrefix(ln, "writes:") {
			found = ln
		}
	}
	return found
}

func (m *tuiModel) statsLine() string {
	var parts []string
	parts = append(parts, fmt.Sprintf("第 %d 回合", m.turn))
	if m.lastUsage != nil {
		inLabel := "入 " + formatTokensPrecise(m.lastUsage.InputTokens)
		if m.lastUsage.CacheReadTokens > 0 {
			inLabel += fmt.Sprintf("（缓存 %s）", formatTokensPrecise(m.lastUsage.CacheReadTokens))
		}
		parts = append(parts, fmt.Sprintf("%s / 出 %s", inLabel, formatTokensPrecise(m.lastUsage.OutputTokens)))
	}
	parts = append(parts, formatDuration(time.Since(m.turnStart), true))
	return m.styles.Stats.Render("  " + strings.Join(parts, " · "))
}

// formatTokensPrecise is formatTokenCount with one decimal below 100k, for the
// per-turn stats where "1k" vs "1.9k" is a real difference.
func formatTokensPrecise(n int) string {
	switch {
	case n < 1000:
		return strconv.Itoa(n)
	case n < 100_000:
		return strconv.FormatFloat(float64(n)/1000, 'f', 1, 64) + "k"
	default:
		return formatTokenCount(n)
	}
}

// formatDuration renders "8.4s" / "42s" / "3m07s" / "1h02m". tenths keeps one
// decimal under a minute, for the final stats line where short turns matter.
func formatDuration(d time.Duration, tenths bool) string {
	switch {
	case d < time.Minute && tenths:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

func (m *tuiModel) renderAskHeader() string {
	var b strings.Builder
	b.WriteString(m.styles.Highlight.Render("  ? " + m.askQuestion))
	for i, opt := range m.askOptions {
		line := fmt.Sprintf("%d. %s", i+1, opt)
		if i == m.askSel {
			b.WriteString("\n" + m.styles.Highlight.Render("  ▸ "+line))
		} else {
			b.WriteString("\n    " + line)
		}
	}
	if len(m.askEfforts) > 0 {
		var eb strings.Builder
		eb.WriteString(m.styles.Dim.Render("  推理："))
		for i, ef := range m.askEfforts {
			if i > 0 {
				eb.WriteString("  ")
			}
			if i == m.askEffortSel {
				eb.WriteString(m.styles.Highlight.Render("[" + ef + "]"))
			} else {
				eb.WriteString(m.styles.Dim.Render(ef))
			}
		}
		b.WriteString("\n" + eb.String())
		b.WriteString("\n" + m.styles.Dim.Render("  ↑↓ 模型 · ←→ 推理强度 · Enter 确认 · Esc 取消"))
	} else if len(m.askOptions) > 0 {
		b.WriteString("\n" + m.styles.Dim.Render("  ↑↓ 选择 · Enter 确认 · 或直接输入编号 / 自定义回答"))
	}
	return b.String()
}

func (m *tuiModel) View() tea.View {
	var b, top strings.Builder

	// D5 (session-lock review round 2): a persistent banner, rendered on
	// EVERY frame — idle or mid-turn — for as long as m.lockLost is true.
	// Deliberately placed first/unconditionally, unlike everything else
	// below which is gated on agentActive/inputVisible: the whole point is
	// that this must NOT depend on, or be hidden by, whatever else the
	// live region is currently showing.
	if m.lockLost {
		// M-B (session-lock review round 3): recommend /fork FIRST — it is
		// the remedy that preserves this run's content (including a turn
		// whose output never reached the DB at all, dropped because writes
		// were suspended (sessionLockState.isSuspended) — see appendMessage's
		// doc comment); /new is the
		// "discard it" alternative, not the primary suggestion.
		top.WriteString(m.styles.Error.Render("  ⚠ 本会话锁已丢失，内容不会再被保存 — 运行 /fork 保存当前内容到新会话，或 /new 放弃并开始新会话"))
		top.WriteString("\n")
	}

	// Status line.
	if m.agentActive {
		b.WriteString(m.busyStatus())
		b.WriteString("\n")
	} else if m.waitActive {
		b.WriteString(m.waitStatus())
		b.WriteString("\n")
	}

	// Subagent live status (updates in place, not scrollback), one line per
	// in-flight task, in insertion (start) order. Capped at
	// maxLiveSubagentLines so a wide fan-out can't push the input prompt
	// off-screen; every task beyond the cap is still tracked in
	// m.subagentTasks (terminal events for hidden tasks still fire and
	// commit to scrollback normally) — only the live rendering is bounded.
	visible := m.subagentTasks
	overflow := 0
	if len(visible) > maxLiveSubagentLines {
		overflow = len(visible) - maxLiveSubagentLines
		visible = visible[:maxLiveSubagentLines]
	}
	now := time.Now()
	for i, task := range visible {
		branch := "\u251c\u2500"
		if i == len(visible)-1 && overflow == 0 {
			branch = "\u2514\u2500"
		}

		// Resolved tasks keep their slot with a terminal mark instead of a
		// spinner: the whole fan-out stays legible until the turn ends.
		mark := subagentSpinners[task.spinnerIdx]
		switch task.status {
		case "done":
			mark = "\u2713"
		case "failed":
			mark = "\u2717"
		case "cancelled":
			mark = "\u2298"
		}

		head := fmt.Sprintf("  %s %s %s", branch, mark, task.description)
		if task.agentType != "" {
			head = fmt.Sprintf("  %s %s [%s] %s", branch, mark, task.agentType, task.description)
		}
		if m.taskMode && i == m.taskSel {
			head += "  " + taskSelectionMarker
		}
		b.WriteString(m.styles.Dim.Render(head))
		b.WriteString("\n")

		gutter := "\u2502"
		if branch == "\u2514\u2500" {
			gutter = " " // the tree has closed; no bar below the last entry
		}
		b.WriteString(m.styles.Dim.Render("  " + subagentDetailLine(task, now, gutter)))
		b.WriteString("\n")

		if task.expanded {
			for _, h := range subagentHistoryTail(task.history, 8) {
				b.WriteString(m.styles.Dim.Render("  " + gutter + "    " + subagentHistoryLine(h)))
				b.WriteString("\n")
			}
		}
	}
	if overflow > 0 {
		b.WriteString(m.styles.Dim.Render(fmt.Sprintf("  \u2514\u2500 \u2026 还有 %d 个 [共 %d 个任务]", overflow, len(m.subagentTasks))))
		b.WriteString("\n")
	}
	if m.taskMode {
		b.WriteString(m.styles.Dim.Render("  [\u4efb\u52a1\u6a21\u5f0f \u00b7 \u2191\u2193 \u9009\u62e9 \u00b7 Enter \u5c55\u5f00 \u00b7 Ctrl+X \u53d6\u6d88 \u00b7 Esc \u9000\u51fa]"))
		b.WriteString("\n")
	}

	// Input region.
	if m.inputVisible {
		if m.askHeader != "" {
			b.WriteString(m.askHeader)
			b.WriteString("\n")
		}
		b.WriteString(m.ta.View())
		if len(m.pendingImages) > 0 {
			b.WriteString("\n")
			b.WriteString(m.renderPendingImages())
		}
		if len(m.suggestions) > 0 {
			b.WriteString("\n")
			b.WriteString(m.renderSuggestions())
		}
		if !m.askActive {
			b.WriteString("\n")
			b.WriteString(m.idleFooter())
		}
	}

	// The streaming text sits between the banner and the status line but needs
	// the row count of everything else first, so it is assembled last.
	avail := m.liveRows(lineCount(top.String()) + lineCount(b.String()))
	var out strings.Builder
	out.WriteString(top.String())
	if live := m.livePartialView(avail); live != "" {
		out.WriteString(live)
		out.WriteString("\n")
	}
	out.WriteString(b.String())
	return tea.NewView(out.String())
}

func (m *tuiModel) busyStatus() string {
	elapsed := m.elapsed
	if elapsed == 0 {
		elapsed = time.Since(m.turnStart)
	}
	parts := []string{
		m.sp.View(),
		m.styles.Dim.Render(fmt.Sprintf("%s %s", m.busyLabel(), formatDuration(elapsed, false))),
	}
	// Mid-turn both gauges read liveUsage (refreshed per LLM round-trip);
	// before a turn's first round-trip lastUsage is still the previous
	// turn's, whose context fill remains a fair approximation.
	if ctx := m.contextGauge(); ctx != "" {
		parts = append(parts, ctx)
	}
	parts = append(parts, m.styles.Dim.Render("· Ctrl+C 中断"))
	if u := m.liveUsage; u != nil && (u.InputTokens > 0 || u.OutputTokens > 0) {
		parts = append(parts, m.styles.Dim.Render("· "+usageGauge(u)))
	}
	if len(m.subagentTasks) > 0 && !m.taskMode {
		parts = append(parts, m.styles.Dim.Render("· Ctrl+T 任务"))
	}
	return m.fitStyled("  " + strings.Join(parts, " "))
}

// busyLabel names what the main agent is doing right now: the tool(s) it is
// waiting on, the reply it is streaming, or (before either) thinking.
func (m *tuiModel) busyLabel() string {
	switch n := len(m.activeTools); {
	case n == 1:
		return "运行 " + m.activeTools[0] + "…"
	case n > 1:
		return fmt.Sprintf("运行 %s +%d…", m.activeTools[0], n-1)
	case m.aiPartial != "":
		return "响应中…"
	default:
		return "思考中…"
	}
}

// waitStatus is the live line for a REPL-side wait (CI poll), so a minutes-long
// wait visibly ticks instead of reading as a hung prompt.
func (m *tuiModel) waitStatus() string {
	reason := m.waitReason
	if reason == "" {
		reason = "等待中"
	}
	label := fmt.Sprintf("%s… %s · Ctrl+C 停止", reason, formatDuration(time.Since(m.waitStart), false))
	return m.fitStyled("  " + m.sp.View() + " " + m.styles.Dim.Render(label))
}

// liveTail bounds the streaming preview to the last n terminal ROWS. Counting
// logical lines is not enough: one long paragraph wraps to many rows and
// would push the prompt off-screen just the same.
func (m *tuiModel) liveTail(s string, n int) string {
	if m.width > 0 {
		s = lipgloss.Wrap(s, m.lineBudget(), "")
	}
	return tailLines(s, n)
}

// liveMDThrottle bounds how often the growing aiPartial is re-run through
// glamour for the live region; the ~10fps spinner tick redraws right after a
// throttled frame.
const liveMDThrottle = 80 * time.Millisecond

// livePartialView renders the streaming assistant text into at most avail
// rows. With markdown on it shows the tail of the glamour render — the very
// text flushPartial commits — so committing does not reshuffle what the user
// was reading; glamour already wrapped to width, hence no second wrap.
func (m *tuiModel) livePartialView(avail int) string {
	if m.aiPartial == "" {
		return ""
	}
	if !m.renderMD {
		return m.styles.Assistant.Render(m.liveTail(m.aiPartial, avail))
	}
	if m.liveMDSrcLen != len(m.aiPartial) && (m.liveMD == "" || time.Since(m.liveMDAt) >= liveMDThrottle) {
		m.liveMD = m.renderMarkdown(m.aiPartial)
		m.liveMDSrcLen = len(m.aiPartial)
		m.liveMDAt = time.Now()
	}
	return tailLines(m.liveMD, avail)
}

// liveRows is how many terminal rows the streaming text may take: what is
// left of the window after the other live-region blocks (one spare row for a
// wrapped line), so a long reply fills the screen with the prompt still
// visible. Before the first WindowSizeMsg it falls back to the fixed window.
func (m *tuiModel) liveRows(other int) int {
	if m.height <= 0 {
		return 16
	}
	return max(4, m.height-other-1)
}

func lineCount(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

// contextGauge renders the context-window fill as a colored "· ctx N%", warning
// as it approaches the 0.75 auto-compaction threshold. Empty when unknown.
func (m *tuiModel) contextGauge() string {
	u := m.lastUsage
	if m.agentActive && m.liveUsage != nil {
		u = m.liveUsage
	}
	if m.contextWindow <= 0 || u == nil {
		return ""
	}
	ctxTokens := u.ContextTokens
	if ctxTokens <= 0 {
		ctxTokens = u.InputTokens
	}
	if ctxTokens <= 0 {
		return ""
	}
	pct := ctxTokens * 100 / m.contextWindow
	label := fmt.Sprintf("· ctx %d%%", pct)
	switch {
	case pct >= 75:
		return m.styles.Error.Render(label + "（即将压缩）")
	case pct >= 60:
		return m.styles.SeverityWarn.Render(label)
	default:
		return m.styles.Dim.Render(label)
	}
}

// usageGauge renders a running usage as "↧ 84.0k (缓存 95%) ↗ 1.2k". Every
// provider counts cached tokens inside InputTokens, so the cache share is
// CacheRead/Input; it is omitted when the provider reports no cache reads.
func usageGauge(u *agent.Usage) string {
	in := "↧ " + formatTokensPrecise(u.InputTokens)
	if u.InputTokens > 0 && u.CacheReadTokens > 0 {
		in += fmt.Sprintf(" (缓存 %d%%)", u.CacheReadTokens*100/u.InputTokens)
	}
	return in + " ↗ " + formatTokensPrecise(u.OutputTokens)
}

func (m *tuiModel) idleFooter() string {
	if m.exitArmed {
		return m.fitStyled(m.styles.SeverityWarn.Render("  再按一次 Ctrl+C 退出（Ctrl+D 也可退出）"))
	}
	mode := "编码"
	if m.planMode {
		mode = "计划"
	}
	model := m.model
	if model == "" {
		model = "模型"
	}
	effort := m.effort
	if effort == "" {
		effort = "默认"
	}
	out := "markdown"
	if !m.renderMD {
		out = "原始"
	}
	footer := m.styles.Dim.Render(fmt.Sprintf("  %s · 推理:%s · %s", model, effort, mode))
	if ctx := m.contextGauge(); ctx != "" {
		footer += " " + ctx
	}
	footer += " " + m.styles.Dim.Render(fmt.Sprintf("· Ctrl+R:%s · Ctrl+V:贴图 · /help", out))
	return m.fitStyled(footer)
}

// renderPendingImages shows a summary line for clipboard-attached images.
func (m *tuiModel) renderPendingImages() string {
	parts := make([]string, 0, len(m.pendingImages))
	for i, img := range m.pendingImages {
		// Approximate decoded size from base64 length.
		sizeKB := len(img.Base64) * 3 / 4 / 1024
		label := fmt.Sprintf("📎 image#%d %s ~%dKB", i+1, img.MimeType, sizeKB)
		parts = append(parts, m.styles.Highlight.Render(label))
	}
	hint := m.styles.Dim.Render("Enter 发送 · Ctrl+V 继续粘贴 · Esc 清除")
	return "  " + strings.Join(parts, "  ") + "\n  " + hint
}

// commit emits a permanent scrollback line above the live region.
func commit(text string) tea.Cmd {
	return tea.Printf("%s", text)
}

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

// toolEventNamePreview extracts the tool name and an argument preview from a
// tool-call event, handling both the ToolEvent and ToolCall carriers.
func toolEventNamePreview(evt agent.AgentEvent) (string, string) {
	if evt.ToolEvent != nil {
		return evt.ToolEvent.Name, toolArgsPreview(evt.ToolEvent.Arguments)
	}
	if evt.ToolCall != nil {
		return evt.ToolCall.Name, toolArgsPreview(evt.ToolCall.Arguments)
	}
	return "", ""
}

func compactLine(cs *agent.CompactStats) string {
	if cs.AfterTokens > 0 {
		return fmt.Sprintf("  上下文已压缩：%d 条消息，%.0f%% → %.0f%%（窗口 %d）",
			cs.MessagesAfter, cs.Ratio*100, cs.AfterRatio*100, cs.ContextWindow)
	}
	return fmt.Sprintf("  上下文已压缩：%d 条消息（%.0f%%，窗口 %d）",
		cs.MessagesAfter, cs.Ratio*100, cs.ContextWindow)
}

// renderBannerString renders the startup banner into a string for committing to
// the TUI scrollback.
func renderBannerString(info BannerInfo) string {
	var sb strings.Builder
	RenderBanner(&sb, info)
	return strings.TrimRight(sb.String(), "\n")
}

// isInteractiveTTY reports whether both stdin and stderr are terminals, which is
// required for the persistent Bubble Tea TUI (raw mode + redraw).
func isInteractiveTTY() bool {
	return isTTY() && IsTerminal(os.Stderr)
}

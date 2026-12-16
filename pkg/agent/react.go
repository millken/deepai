package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/millken/deepai/pkg/llm"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/sandbox"
	"github.com/millken/deepai/pkg/tools"
	builtin "github.com/millken/deepai/pkg/tools/builtin"
)

// DefaultOffloadDir is where large tool results are written when
// AgentConfig.OffloadDir is empty. recall_output reads this same directory.
func DefaultOffloadDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".deepai", "offload")
}

// defaultStreamIdleTimeout bounds the max silence BETWEEN chunks of a single
// streaming request (not the total request time — see Agent.streamIdleTimeout).
// Generous relative to any real provider's chunk cadence, so it only trips on
// a genuinely stalled request.
const defaultStreamIdleTimeout = 2 * time.Minute

// defaultMaxToolConcurrency bounds how many calls of a single parallel
// segment execute at once. 10 matches Claude Code's own default
// (CLAUDE_CODE_MAX_TOOL_USE_CONCURRENCY); DEEPAI_MAX_TOOL_CONCURRENCY
// overrides it here.
const defaultMaxToolConcurrency = 10

// resolveMaxToolConcurrency reads the env override once per Agent. A missing,
// unparseable, or non-positive value falls back to the default rather than
// silently disabling the cap.
func resolveMaxToolConcurrency() int {
	if raw := strings.TrimSpace(os.Getenv("DEEPAI_MAX_TOOL_CONCURRENCY")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return defaultMaxToolConcurrency
}

// Agent runs our custom ReAct loop while delegating model streaming and tool schemas to the LLM provider abstraction.
type Agent struct {
	llm                llm.LLMProvider
	tools              *tools.Registry
	sandbox            *sandbox.Sandbox
	logger             *slog.Logger
	agentType          AgentType
	model              string
	reasoningEffort    string
	systemPrompt       string
	turnInjectionExtra func() string
	temperature        *float64
	maxTokens          *int
	maxToolCalls       int
	maxTokensBudget    int
	requestTimeout     time.Duration
	// streamIdleTimeout bounds the max silence BETWEEN chunks of a single
	// streaming request — NOT the total request time (that's requestTimeout).
	// The HTTP client deliberately has no per-request timeout (pkg/llm/http.go),
	// so without this a stream that emits nothing can hang until the outer
	// deadline (or forever, if there is none). New() sets this via
	// ResolveStreamIdleTimeout (config_env.go), which defaults to
	// defaultStreamIdleTimeout unless DEEPAI_STREAM_IDLE_TIMEOUT overrides
	// it; not exposed via AgentConfig — tests in this package still set the
	// field directly (after New() runs) to shrink it for fast tests.
	streamIdleTimeout time.Duration
	// maxToolConcurrency caps how many calls of one parallel segment run at
	// once. Unbounded fan-out puts every call of a wide batch on the provider
	// (or the filesystem) simultaneously; a cap keeps a 12-way delegation from
	// behaving differently in kind from a 3-way one. Defaults to
	// defaultMaxToolConcurrency, overridable via DEEPAI_MAX_TOOL_CONCURRENCY;
	// tests in this package set the field directly.
	maxToolConcurrency int
	// wrapUpReserveFloor is the lower bound on the wall-clock reserve carved
	// out of ctx's deadline for the forced final-answer wrap-up turn (M6),
	// used whenever this Run has not yet observed a turn (turn 0) or its
	// slowest observed turn so far, times the headroom multiplier, is
	// smaller than this floor. Defaults to defaultWrapUpReserveFloor; tests
	// in this package set the field directly to shrink it, mirroring
	// streamIdleTimeout above.
	wrapUpReserveFloor time.Duration
	events             chan AgentEvent
	runMu              sync.Mutex
	eventsMu           sync.RWMutex
	eventsClosed       bool
	started            bool

	// Context compaction
	contextWindow       int
	compactionThreshold float64
	compactionKeepTail  int
	// aging derives a per-request compressed prompt view (T1/T4). nil = disabled.
	aging *AgingConfig
	// metrics is the Phase 0 measurement sink. nil = disabled (zero overhead).
	metrics MetricsSink
	// lastInputTokens is the provider's own reported input-token count from the
	// most recent response — authoritative for the model's real tokenizer, which
	// the byte heuristic underestimates for CJK/multi-byte text. lastTokenCount-
	// Msgs records how many messages that count covered, so growth since then can
	// be added without re-counting from scratch.
	lastInputTokens     int
	lastTokenCountMsgs  int
	lastHeuristicTokens int
	// compactionStalled is set when a compaction pass fails to bring the
	// ratio back under compactionThreshold. This is NOT necessarily a
	// permanent floor: the escalating retry loop inside the compaction
	// branch only tries to get the estimate under the raw context window
	// (afterEstimated <= a.contextWindow), so landing in the
	// [compactionThreshold, 1.0) band after a real, productive compaction is
	// routine, not a sign nothing more can ever be compacted. While
	// compactionStalled is set, the proactive branch is skipped so a session
	// genuinely stuck at its floor doesn't re-evaluate and re-compact
	// (including the synchronous, potentially 30s-timeout memory flush) on
	// every single subsequent turn for no benefit — but compactionStalledAt
	// (the canonical message count at the moment of stalling) lets the guard
	// clear itself once enough new messages have been appended that the
	// messages protected as "tail" at stall time have slid into the
	// compactable head region, so a long-running, still-growing session
	// keeps getting compacted every ~compactionKeepTail turns instead of
	// never again after the first inconclusive attempt.
	compactionStalled   bool
	compactionStalledAt int
	pressureNotified    bool

	// turnInjection is the per-Run trailing message carrying the volatile
	// content (date + memory injections) that used to be baked into the
	// system prompt (M4-2). Computed once at the top of Run (see the call
	// site there) and appended — never mutated in place — to every
	// (re)built provider view via appendTurnInjection, so the request prefix
	// (system prompt + tool schemas + canonical history) stays byte-stable
	// across an entire Run for automatic prefix caching. Zero value before
	// Run computes it is never observed by a request: buildTurnInjection
	// always returns a non-empty date line, and it is set before the turn
	// loop's first iteration. Exception: re-derived (still via
	// buildTurnInjection, not mutated directly) when a "skill" tool call
	// changes ActiveSkill() mid-Run, so the memory fence's activeSource
	// tracks the actual active skill — see the skill-result handling below.
	// "Once per Run" is therefore "once per activeSource segment": cheap,
	// since a skill load is rare, not a per-request event.
	turnInjection models.Message

	// Memory integration
	memoryInject func(ctx context.Context, sessionID, relevanceContext, activeSource string) string
	memoryFlush  func(ctx context.Context, sessionID, activeSource string, messages []models.Message)

	// Skill tracking for memory source tagging
	activeSkill atomic.Value // stores string

	// todos is the agent's current task list, written wholesale by the
	// todo_write tool (full-table replace — see pkg/tools/builtin/todo.go).
	// It rides the trailing turn injection (buildTurnInjection in
	// promptbuild.go), NEVER the system prompt: the list's bytes change on
	// every todo_write call, and the system prompt is the stable prefix
	// M4-2 made byte-identical across a whole session for OpenAI-compat
	// providers' automatic prefix caching (DeepSeek/Qwen/GLM). Set from the
	// carried session at construction time (see New(), mirroring
	// lastInputTokens/compactionStalled — unlike activeSkill it has no
	// systemPrompt-append ordering constraint, so it doesn't need to wait
	// for Run()) and mirrored back onto a.session.todos whenever a
	// "todo_write" tool result is processed (see the tool-result handling
	// below, alongside the "skill" case).
	todos []builtin.TodoItem

	// appliedSkillPrompt is the exact skill-body string last appended to
	// a.systemPrompt via AppendSystemPrompt (set alongside every such
	// append — Run()'s start-of-Run reapply from a carried session, and
	// the mid-Run skill-result handling below). It serves two purposes:
	//
	//   - Review M4-final F-M4-7: an EXACT-EQUALITY check (bodyAlreadyApplied)
	//     instead of re-deriving "is this body already applied?" via
	//     strings.Contains(a.systemPrompt, loadedSkillPrompt), which could
	//     false-positive on a short/degenerate body that happens to already
	//     be a substring of the base prompt, the file-op rule, or other
	//     assembled text — reporting "already applied" for a body that was
	//     never actually appended, and silently dropping a genuine reload.
	//
	//   - 2026-09 fix (only one active skill body at a time, skill catalog
	//     always kept): removeAppliedSkillBody uses this same exact string
	//     to excise the PREVIOUS body from a.systemPrompt, by exact suffix
	//     match against the "\n\n"-joined text AppendSystemPrompt would have
	//     produced, before a new body is appended in its place — again
	//     exact-match rather than substring, for the same false-positive
	//     reason.
	appliedSkillPrompt string
	appliedSkills      []appliedSkill

	// User interaction
	userInteraction tools.UserInteraction
	steer           SteerSource

	// Plan mode: restrict agent to read-only tools until user approves
	planMode  atomic.Bool
	fullTools *tools.Registry // saved full tool set, restored on exit
	workDir   string          // active project working directory
	planFile  string          // path to the current plan file
	// deferPlanApproval routes exit_plan_mode's approval decision to a gate
	// instead of the user (AgentConfig.DeferPlanApproval).
	deferPlanApproval      bool
	keepReadOnlyOnPlanExit bool

	// offloadDir is where tool results exceeding the offload threshold are
	// written to disk. Empty = offload disabled.
	offloadDir string
	// offloadBytes overrides offloadThresholdBytes. 0 keeps the default.
	// Negative disables offload.
	offloadBytes int

	// keepFullTurns is how many recent user turns stay verbatim in the
	// provider request. 0 disables the window. The REPL resolves an absent
	// config value to DefaultKeepFullTurns; a zero AgentConfig does not.
	keepFullTurns int
	summarizer    SessionSummarizer
	summary       *sessionSummary

	// imageDetail controls vision detail level ("low"/"high") for image
	// attachments in ChatRequest.
	imageDetail string

	// nonInteractive marks sub-agents (no user to interact with).
	nonInteractive bool

	// agentCatalog lists available sub-agent types for delegation guidance.
	agentCatalog []AgentInfo

	// Diagnostic: warn at most once when the events channel overflows so the
	// silent drop is visible in logs without flooding when the slow consumer
	// stays slow for many events in a row.
	eventDropWarned atomic.Bool

	// session carries state across successive single-use Agent Runs within
	// one conversation (M4-3: breaker, active skill, compaction anchors —
	// see SessionCarry's doc comment). nil unless AgentConfig.Session was
	// set (the REPL's normal case); every other caller, including every
	// subagent, leaves this nil and gets today's per-Run-only behavior.
	session *SessionCarry

	// readTracker backs the edit_file read gate (pkg/tools/readtracker.go):
	// an edit is rejected unless the target was read or written in this
	// session and is unchanged on disk. Rides the carried session when one
	// exists so reads survive the per-turn Agent churn; otherwise per-Run.
	readTracker *tools.ReadTracker

	// allTools is the unrestricted registry a.tools was narrowed from when
	// AgentConfig.ToolSearch is on: a.tools then holds only the core set plus
	// whatever tool_search has loaded so far, while this keeps the full set
	// tool_search searches. nil when ToolSearch is off (a.tools IS the set).
	allTools *tools.Registry
}

func New(cfg AgentConfig) *Agent {
	if err := ApplyAgentType(&cfg, cfg.AgentType); err != nil {
		cfg.AgentType = AgentTypeGeneral
		_ = ApplyAgentType(&cfg, AgentTypeGeneral)
	}
	// Opt-in token-efficiency features (metrics/aging) from env, unless the
	// caller set them explicitly. No-op by default.
	applyTokenEfficiencyDefaults(&cfg)
	// No default coercion: 0 (and any negative, which every read gates
	// behind `> 0`) means "no cap" — the deliberate default; a positive
	// value caps executed tool calls (see the wrap-up logic in Run).
	maxToolCalls := cfg.MaxToolCalls
	registry := cfg.Tools
	if registry == nil {
		registry = tools.NewRegistry()
	}
	if cfg.PresentFiles != nil {
		registry = cloneRegistryWithPresentFileTool(registry, cfg.PresentFiles)
	}
	// 0 means unlimited — the caller (e.g. interactive REPL) governs
	// lifetime via context cancellation (Ctrl+C). A positive value applies a
	// hard deadline per Run() invocation.
	requestTimeout := cfg.RequestTimeout
	// Auto-derive offload directory so all entry points (REPL, gateway,
	// subagent) get offload without each passing it explicitly.
	offloadDir := cfg.OffloadDir
	if offloadDir == "" {
		offloadDir = DefaultOffloadDir()
	}
	keepFullTurns := cfg.KeepFullTurns
	if keepFullTurns < 0 {
		keepFullTurns = 0
	}
	a := &Agent{
		llm:                 cfg.LLMProvider,
		tools:               registry,
		sandbox:             cfg.Sandbox,
		logger:              slog.Default().With("component", "agent"),
		agentType:           cfg.AgentType,
		model:               resolveModel(cfg.Model),
		reasoningEffort:     strings.TrimSpace(cfg.ReasoningEffort),
		systemPrompt:        strings.TrimSpace(cfg.SystemPrompt),
		turnInjectionExtra:  cfg.TurnInjectionExtra,
		temperature:         cfg.Temperature,
		maxTokens:           cfg.MaxTokens,
		maxToolCalls:        maxToolCalls,
		maxTokensBudget:     cfg.MaxTokensBudget,
		requestTimeout:      requestTimeout,
		streamIdleTimeout:   ResolveStreamIdleTimeout(),
		maxToolConcurrency:  resolveMaxToolConcurrency(),
		wrapUpReserveFloor:  defaultWrapUpReserveFloor,
		events:              make(chan AgentEvent, 128),
		contextWindow:       cfg.ContextWindow,
		compactionThreshold: resolveCompactionThreshold(cfg.CompactionThreshold),
		compactionKeepTail:  resolveCompactionKeepTail(cfg.CompactionKeepTail),
		aging:               cfg.Aging,
		metrics:             cfg.Metrics,
		memoryInject:        cfg.MemoryInject,
		memoryFlush:         cfg.MemoryFlush,
		userInteraction:     cfg.UserInteraction,
		steer:               cfg.Steer,
		workDir:             cfg.WorkDir,
		offloadDir:          offloadDir,
		offloadBytes:        cfg.OffloadBytes,
		keepFullTurns:       keepFullTurns,
		summarizer:          cfg.Summarizer,
		imageDetail:         cfg.ImageDetail,
		nonInteractive:      cfg.NonInteractive,
		agentCatalog:        cfg.AgentCatalog,
		session:             cfg.Session,
	}

	if cfg.Session != nil {
		if cfg.Session.readTracker == nil {
			cfg.Session.readTracker = tools.NewReadTracker()
		}
		a.readTracker = cfg.Session.readTracker
	} else {
		a.readTracker = tools.NewReadTracker()
	}
	if keepFullTurns > 0 {
		if cfg.Session != nil {
			if cfg.Session.summary == nil {
				cfg.Session.summary = &sessionSummary{}
			}
			a.summary = cfg.Session.summary
		} else {
			a.summary = &sessionSummary{}
		}
	}

	// M4-3: prime the compaction anchor/stall bookkeeping from the carried
	// session, if any, so this fresh Run's first estimate isn't blind to the
	// previous Run's real provider-reported count (see estimateContextTokens
	// and maybeCompact's doc comments). The active-skill/breaker carriage
	// happens in Run() instead (see the comments there) since the carried
	// skill body must be re-appended AFTER the caller's own post-New()
	// AppendSystemPrompt calls (e.g. the REPL appends the skill catalog and
	// the CLI/DEEPAI.md prompt after New() returns) so the skill body stays
	// the LAST thing appended to the system prompt — that's what lets
	// removeAppliedSkillBody (the inverse of AppendSystemPrompt) find and
	// excise it as a trailing suffix the next time the active skill changes.
	if cfg.Session != nil {
		a.lastInputTokens = cfg.Session.lastInputTokens
		a.lastTokenCountMsgs = cfg.Session.lastTokenCountMsgs
		a.lastHeuristicTokens = cfg.Session.lastHeuristicTokens
		a.compactionStalled = cfg.Session.compactionStalled
		a.compactionStalledAt = cfg.Session.compactionStalledAt
		// Unlike activeSkill/skillPrompt (primed in Run(), below), todos
		// carries with no ordering constraint on the caller's post-New()
		// AppendSystemPrompt calls — it never touches the system prompt at
		// all — so it can be primed here, at construction time, before the
		// first buildTurnInjection call in Run() ever runs.
		a.todos = cfg.Session.todos
	}

	// Register plan mode tools (agent self-references via closures). Skipped for
	// non-interactive agents (subagents): plan mode needs a user to approve the
	// plan, and without one the agent stalls in read-only exploration.
	if !cfg.NonInteractive {
		// Clone before registering: cfg.Tools may be a registry shared across
		// agents (e.g. the REPL reuses one process-wide registry every turn).
		// Registering into it directly would leak this agent's plan tools
		// (bound via closure to this agent) into every other agent sharing it.
		a.tools = a.tools.Clone()
		// A pinned plan file must be in place BEFORE enterPlanMode, which
		// only opens a timestamped one when none is set (see initPlanFile).
		a.planFile = cfg.PlanFile
		a.deferPlanApproval = cfg.DeferPlanApproval
		a.keepReadOnlyOnPlanExit = cfg.KeepReadOnlyOnPlanExit
		if !cfg.DisableEnterPlan {
			a.registerPlanTools()
		}

		// After the plan-tools Clone above, and before a PlanMode start: the
		// closure narrowToCoreTools binds must capture a.tools itself (a Clone
		// would orphan it), and enterPlanMode must narrow the already-core set
		// so a PlanMode:true start saves the core set as fullTools, not the
		// unrestricted registry.
		if cfg.ToolSearch {
			a.allTools = a.tools
			a.tools = a.narrowToCoreTools()
		}

		// Start in plan mode if requested (e.g. user typed /plan).
		if cfg.PlanMode {
			a.enterPlanMode()
		}
	}

	return a
}

// AppendSystemPrompt appends extra text to the agent's system prompt.
// Must be called before Run.
// ActiveSkill returns the name of the currently active skill, or "" if none.
func (a *Agent) ActiveSkill() string {
	if a == nil {
		return ""
	}
	v := a.activeSkill.Load()
	if v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

func (a *Agent) AppendSystemPrompt(extra string) {
	extra = strings.TrimSpace(extra)
	if extra == "" {
		return
	}
	if a.systemPrompt == "" {
		a.systemPrompt = extra
	} else {
		a.systemPrompt = a.systemPrompt + "\n\n" + extra
	}
}

// removeAppliedSkillBody undoes the LAST AppendSystemPrompt call that
// applied a skill body (a.appliedSkillPrompt), so a new body can be appended
// in its place without leaving the old one behind. This is the exact
// inverse of AppendSystemPrompt's "\n\n"-join contract, not a generic
// "remove this text" helper.
//
// 2026-09 fix (skill body: replace, not append; skill catalog: always kept):
// the skill system used to (a) append every loaded body without ever
// removing the previous one, so switching skills mid-session duplicated
// bodies, and (b) strip the "Available skills" catalog out of the system
// prompt entirely on first load, which permanently locked the session onto
// whichever skill loaded first — with the catalog gone, the model never
// sees another skill's description again and can't ask to switch. The fixed
// invariant is: at any moment, the system prompt carries the catalog PLUS
// the single active skill's body, and switching skills replaces the body
// in place. Keeping the catalog resident costs nothing but the (small,
// fixed) catalog text, and buys back both mid-session skill switching and a
// stable prompt prefix for caching purposes — a body-swap at the tail
// disturbs far less of the cached prefix than repeatedly carving a block out
// of the middle of the prompt would.
//
// Precondition this relies on: after construction, a skill body is always
// the LAST thing appended to a.systemPrompt. The only two call sites that
// append one (this file's Run()-start carried-skill reapply, and
// toolexec.go's applySkillResult) both call this function first, and no
// other code path calls AppendSystemPrompt once a Run is underway (the
// REPL's own catalog/DEEPAI.md appends happen once, synchronously, right
// after New() and before Run() is ever called — see the comment in New()).
// That invariant is what lets this match by exact suffix instead of
// searching for the body inside the prompt: a substring search would risk
// the same false-positive the appliedSkillPrompt doc comment already
// explains for bodyAlreadyApplied (a short/degenerate body colliding with
// unrelated text elsewhere in the assembled prompt).
//
// The precondition is asserted, not just assumed: if neither the
// whole-prompt nor the suffix match, something outside this file's control
// appended text after the recorded body (a violated invariant, not a normal
// state), and silently doing nothing would leave that stale body sitting in
// the system prompt forever with no signal — indistinguishable from the
// original "body only ever appended, never removed" bug this function
// exists to fix, just harder to notice. That case logs a Warn instead of
// silently no-op'ing. It deliberately does NOT scrub a.systemPrompt on a
// failed match — with no reliable anchor for where the stale body actually
// is, guessing at a removal risks cutting unrelated text instead.
//
// appliedSkillPrompt is left UNCHANGED (not cleared to "") when the match
// fails: clearing it would claim "nothing is applied", which is false — the
// old body is presumably still in there somewhere, we just couldn't confirm
// or excise it from the tail. Leaving the stale value in place at least
// keeps bodyAlreadyApplied's dedup working if the SAME body loads again
// right after (better to skip a re-append than to compound the mess with
// another copy). Both real call sites overwrite a.appliedSkillPrompt
// immediately after calling this anyway (with whatever body they just
// appended), so this choice only matters for a future call site that
// doesn't follow that pattern.
func (a *Agent) removeAppliedSkillBody() {
	if a.appliedSkillPrompt == "" {
		return
	}
	if a.systemPrompt == a.appliedSkillPrompt {
		// The body was the entirety of the system prompt (AppendSystemPrompt
		// takes this branch when a.systemPrompt was empty at append time).
		a.systemPrompt = ""
		a.appliedSkillPrompt = ""
		return
	}
	suffix := "\n\n" + a.appliedSkillPrompt
	if !strings.HasSuffix(a.systemPrompt, suffix) {
		a.logger.Warn("skill body not found at system prompt tail; leaving it in place",
			"applied_skill_body_len", len(a.appliedSkillPrompt),
			"system_prompt_len", len(a.systemPrompt))
		return
	}
	a.systemPrompt = a.systemPrompt[:len(a.systemPrompt)-len(suffix)]
	a.appliedSkillPrompt = ""
}

func cloneRegistryWithPresentFileTool(base *tools.Registry, presentFiles *tools.PresentFileRegistry) *tools.Registry {
	cloned := tools.NewRegistry()
	if base != nil {
		for _, tool := range base.List() {
			if tool.Name == "present_file" {
				continue
			}
			_ = cloned.Register(tool)
		}
	}
	_ = cloned.Register(tools.PresentFileTool(presentFiles))
	return cloned
}

// coreToolNames is what a ToolSearch agent carries in every request: every
// tool the system prompt names explicitly (file-op rule, todo guidance, the
// unconditional skill catalog, delegation), so the prompt never describes a
// tool the model cannot call this turn, and no mid-Run tool_search load can
// rewrite BuildSystemPrompt and break the per-Run prefix cache. Names absent
// from the base registry (skill/task/enter_plan_mode/run_code are registered
// conditionally) are skipped by RestrictTo, so listing them costs nothing
// where they are not registered. run_code is listed rather than left to
// tool_search because nothing motivates a model to search for it: it is an
// orchestration optimisation whose system-prompt guidance is itself gated on
// run_code being loaded, not a missing domain capability.
var coreToolNames = []string{
	"bash", "read_file", "edit_file", "write_file", "glob", "grep",
	"code_map", "recall_output", "ask_clarification", "present_file", "enter_plan_mode",
	"todo_write", "skill", "task", "run_code", "memory_file",
}

// narrowToCoreTools returns a fresh registry holding only coreToolNames from
// a.allTools plus tool_search bound to (a.allTools, the new registry), and
// replays the names a carried session already loaded. base itself is
// untouched — the REPL shares it across turns. onLoad mirrors every new
// load back onto the carry and invalidates the token anchor: the anchor's
// provider count was taken against the previous schema set, and the next
// estimate would otherwise miss the added schema bytes (or, across a user
// turn, still count unloaded ones).
func (a *Agent) narrowToCoreTools() *tools.Registry {
	loaded := a.allTools.RestrictTo(coreToolNames)
	_ = loaded.Register(builtin.ToolSearchTool(a.allTools, loaded, func(names []string) {
		if a.session != nil {
			a.session.loadedTools = append(a.session.loadedTools, names...)
		}
		a.setTokenAnchor(0, 0)
	}))
	if a.session != nil {
		for _, name := range a.session.loadedTools {
			if t := a.allTools.Get(name); t != nil {
				_ = loaded.Register(*t)
			}
		}
	}
	return loaded
}

func (a *Agent) Events() <-chan AgentEvent {
	return a.events
}

func (a *Agent) Run(ctx context.Context, sessionID string, messages []models.Message) (*RunResult, error) {
	if a == nil {
		return nil, fmt.Errorf("agent is nil")
	}
	a.runMu.Lock()
	if a.started {
		a.runMu.Unlock()
		return nil, errors.New("agent instances are single-use")
	}
	a.started = true
	a.runMu.Unlock()
	defer a.closeEvents()

	// M4-3: initialize skill tracking for this Run from the carried session
	// instead of unconditionally resetting to "" — a skill loaded by a
	// previous Run sharing this session (a different, single-use Agent
	// instance) must stay active here too, or M4-2's memory fence loses its
	// cross-turn activeSource. The "Available skills" catalog is NOT
	// touched here (2026-09 fix: it stays resident for the life of the
	// session so the model can switch skills at any time — see
	// removeAppliedSkillBody's doc comment). Reapplying session.skillPrompt
	// here (rather than in New()) is still deliberate: it must run AFTER
	// the caller's own post-New() AppendSystemPrompt calls (e.g. the REPL
	// appends the skill catalog and its own system prompt after New()
	// returns, before calling Run) so the reapplied body ends up as the
	// LAST thing appended — the trailing-suffix precondition
	// removeAppliedSkillBody depends on. Calling this in New() would append
	// the body before that later content, breaking that invariant.
	initialSkill := ""
	if a.session != nil {
		initialSkill = a.session.activeSkill
		if len(a.session.appliedSkills) > 0 {
			a.appliedSkills = slices.Clone(a.session.appliedSkills)
		} else if a.session.skillPrompt != "" {
			a.appliedSkills = []appliedSkill{{name: initialSkill, prompt: a.session.skillPrompt}}
		}
		if combined := joinAppliedSkills(a.appliedSkills); combined != "" {
			a.removeAppliedSkillBody()
			a.AppendSystemPrompt(combined)
			a.appliedSkillPrompt = combined
		}
	}
	a.activeSkill.Store(initialSkill)

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a.llm == nil {
		return nil, fmt.Errorf("agent llm provider is required")
	}
	if a.requestTimeout > 0 {
		if _, ok := ctx.Deadline(); !ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, a.requestTimeout)
			defer cancel()
		}
	}

	requestID := newAgentRequestID()

	emit := func(evt AgentEvent) {
		evt.RequestID = requestID
		if evt.SessionID == "" {
			evt.SessionID = sessionID
		}
		a.emit(evt)
	}

	runMessages := append([]models.Message(nil), messages...)

	// M4-2: compute the per-Run turn injection (date + memory) exactly ONCE,
	// from the runMessages present at Run start — see buildTurnInjection's
	// doc comment for the full rationale (prefix stability + the async
	// memory-extraction cadence making intra-run recomputation pointless).
	// Every (re)build of the provider view below appends this via
	// appendTurnInjection instead of BuildSystemPrompt baking volatile
	// content into the request prefix.
	a.turnInjection = a.buildTurnInjection(ctx, sessionID, runMessages)
	// Older turns are consolidated off the interactive path. The request
	// below already windows whatever summary is published; a job that
	// finishes during this Run shows up on the next request.
	a.maybeStartSessionSummary(ctx, runMessages)

	usage := &Usage{}
	// breaker holds all circuit-breaker state (validation-failure loop and
	// repeat-call loop). Both the serial and parallel tool-execution paths
	// below feed every (call, result) pair through breaker.observe in batch
	// order, so the two paths enforce identical limits from one implementation.
	//
	// M4-3: when a session is carried, reuse (and lazily create, once) its
	// breaker instead of a fresh one — the SAME *toolCallBreaker is then
	// mutated in place by this Run and read again, unchanged, by the next
	// Run sharing this session (see SessionCarry's doc comment for the
	// single-goroutine access contract this relies on). A subagent's
	// AgentConfig never sets Session (see subagent.go), so this is a no-op
	// there: every subagent Run still gets its own fresh breaker.
	var breaker *toolCallBreaker
	if a.session != nil {
		if a.session.breaker == nil {
			a.session.breaker = newToolCallBreaker()
		}
		breaker = a.session.breaker
	} else {
		breaker = newToolCallBreaker()
	}
	// taskCallCount is the per-Run fan-out cap counter (M2-2 12c): persists
	// across turns (NOT reset per turn), incremented only for "task" tool
	// calls, and checked before execution in both the serial and parallel
	// dispatch paths below. Both paths run on the single goroutine driving
	// this loop (the parallel path only fans out the actual tool.Execute
	// calls, deciding admission up front on this goroutine), so no atomic is
	// needed.
	taskCallCount := 0
	// toolCallsExecuted counts tool calls actually dispatched (by both the
	// parallel and serial paths below) against a.maxToolCalls — the
	// model-agnostic workload cap. A turn counter punishes models that issue
	// one tool call per turn (GLM/GPT: ~1 call/turn) relative to models that
	// batch parallel calls (Claude: 3+ calls/turn); counting calls instead
	// gives every model the same amount of real work before the cap trips.
	// Incremented only on the Run goroutine (the parallel path fans out
	// execution but decides admission up front on this goroutine), so no
	// atomic is needed — same contract as taskCallCount above.
	toolCallsExecuted := 0
	// wrapUp flips to true once the tool-call budget is exhausted: every
	// subsequent request is sent with an EMPTY tool list, a wrap-up notice
	// appended to the prompt VIEW (never the canonical runMessages — see the
	// view assembly below), and a stripped system prompt, forcing the model
	// to produce its final text answer. The run then ends normally through
	// the no-tool-calls path below instead of hard-failing and discarding
	// all work (the old "agent exceeded max turns" behavior, which left
	// FinalOutput empty — the last turn before the cap is always a
	// tool-call turn — so the subagent's entire output was dropped).
	wrapUp := false
	// woundDownReason records WHY wrapUp flipped to true — set exactly once,
	// at the transition, by whichever of the two triggers (the wall-clock
	// check or the pre-existing tool-call-budget check, both below) gets
	// there first; see WoundDownReason's doc comment.
	var woundDownReason WoundDownReason
	// wrapUpBudget is the wall-clock reserve computed at the moment the
	// DEADLINE trigger (not the tool-budget one) flips wrapUp — zero
	// otherwise. Reused as the bounded timeout for the wrap-up request's own
	// detached context; see buildTurnRequestCtx.
	var wrapUpBudget time.Duration
	// wrapUpCumulativeDeadline is the absolute wall-clock instant beyond
	// which the ENTIRE wall-clock wrap-up phase (the initial forced request
	// PLUS any compaction retries that re-enter it) must not run — set ONCE,
	// at the same moment wrapUpBudget is (the DEADLINE trigger only), to
	// time.Now().Add(reserve). Zero otherwise (including for the tool-budget
	// wrap-up path, which capCumulativeWrapUpBudget leaves untouched). See
	// capCumulativeWrapUpBudget's doc comment (F4, M6 review) for why this
	// exists: without it, each compaction-retry request during a deadline
	// wrap-up got a FULL FRESH wrapUpBudget again, so a Run could string
	// together several full reserves' worth of overshoot instead of one.
	var wrapUpCumulativeDeadline time.Time
	// turnDurations records the wall-clock time of every COMPLETED loop
	// iteration (one LLM turn plus any tool execution it triggered), so the
	// wall-clock wrap-up trigger below can size its reserve from THIS run's
	// own observed pace — see wrapUpReserve's doc comment for why a fixed
	// constant cannot fit every role (measured 22s-87s per turn).
	var turnDurations []time.Duration
	lastTurnStart := time.Now()
	// totalBudget snapshots the run's wall-clock window ONCE, before the
	// loop starts: time.Until(ctx.Deadline()) shrinks every turn, but the
	// "never reserve more than half the total budget" cap (wrapUpReserve)
	// must be relative to a FIXED total or the cap would shrink right along
	// with the remaining time and stop being a meaningful ceiling.
	var totalBudget time.Duration
	if deadline, ok := ctx.Deadline(); ok {
		totalBudget = time.Until(deadline)
	}
	// llmTurns counts LLM round-trips actually issued (incremented at the
	// Stream call, so compaction-retry `continue` paths count too — each one
	// re-sends a real request). Loop state like the counters above: only
	// mutated on the Run goroutine.
	llmTurns := 0
	// newRunResult builds the RunResult for every exit path of this loop so
	// the workload stats (ToolCalls/LLMTurns/BudgetExhausted) can never be
	// forgotten on one of them — the same consolidation role sumUsage plays
	// for token accounting.
	newRunResult := func(messages []models.Message, finalOutput string) *RunResult {
		return &RunResult{
			Messages:        messages,
			FinalOutput:     finalOutput,
			Usage:           usage,
			ToolCalls:       toolCallsExecuted,
			WoundDownReason: woundDownReason,
			LLMTurns:        llmTurns,
			BudgetExhausted: wrapUp,
		}
	}

	for turn := 0; ; turn++ {
		a.logger.Debug("turn start", "turn", turn, "model", a.model, "messages", len(runMessages))

		// Record the PREVIOUS iteration's wall-clock duration (turn 0 has
		// none yet — lastTurnStart was only just set, above the loop).
		if turn > 0 {
			turnDurations = append(turnDurations, time.Since(lastTurnStart))
		}
		lastTurnStart = time.Now()

		// Wall-clock wrap-up trigger (M6): once the remaining time until
		// ctx's deadline drops to or below the reserve this run's own
		// observed turn pace requires, force the same graceful no-tools
		// wrap-up the tool-call budget uses below — instead of letting the
		// NEXT turn's request get killed mid-generation by the deadline,
		// discarding whatever the model had already worked out. See
		// shouldTriggerWallClockWrapUp's doc comment for why this is gated
		// on ctx.Err() == nil: a context already cancelled or expired must
		// never detour through a forced extra request, only stop.
		if !wrapUp {
			ctxErr := ctx.Err()
			deadline, hasDeadline := ctx.Deadline()
			reserve := a.wrapUpReserve(turnDurations, totalBudget)
			if shouldTriggerWallClockWrapUp(ctxErr, deadline, hasDeadline, time.Until(deadline), reserve) {
				wrapUp = true
				woundDownReason = WoundDownReasonDeadline
				wrapUpBudget = reserve
				wrapUpCumulativeDeadline = time.Now().Add(reserve)
				if n, ok := a.steer.(SteerWrapUpNotifier); ok {
					n.MarkWrapUp()
				}
				a.logger.Warn("wall clock deadline approaching, forcing final answer without tools",
					"reserve", reserve, "remaining", time.Until(deadline), "turn", turn)
			}
		}

		// Safety valve: tool-call cap (0 = unlimited). Compaction/context-
		// overflow retries (the `continue` paths below) do not consume
		// budget — only real tool executions do.
		if a.maxToolCalls > 0 && toolCallsExecuted >= a.maxToolCalls && !wrapUp {
			wrapUp = true
			woundDownReason = WoundDownReasonToolBudget
			if n, ok := a.steer.(SteerWrapUpNotifier); ok {
				n.MarkWrapUp()
			}
			a.logger.Warn("tool call budget exhausted, forcing final answer without tools",
				"max_tool_calls", a.maxToolCalls, "executed", toolCallsExecuted, "turn", turn)
		}

		// Mid-turn user steering (BOT_NEXT_DESIGN §2.3): consume pending steer
		// messages after the previous turn's tool calls finish and before the
		// next LLM request is built. Skipped during wrapUp so unconsumed steer
		// messages remain in SteerSource for the caller to queue cleanly.
		if turn > 0 && !wrapUp && a.steer != nil {
			for _, st := range a.steer.DrainSteer() {
				if strings.TrimSpace(st.Content) == "" && len(st.Images) == 0 {
					continue
				}
				msgID := st.ID
				if msgID == "" {
					msgID = newAgentRequestID()
				}
				runMessages = append(runMessages, models.Message{
					ID:        msgID,
					SessionID: sessionID,
					Role:      models.RoleHuman,
					Content:   st.Content,
					Images:    st.Images,
					Metadata:  map[string]string{"source": "steer"},
					CreatedAt: time.Now().UTC(),
				})
				emit(AgentEvent{
					Type:      AgentEventSteerApplied,
					MessageID: msgID,
					Text:      st.Content,
				})
			}
		}

		// Token budget check
		if a.maxTokensBudget > 0 && usage.TotalTokens >= a.maxTokensBudget {
			err := fmt.Errorf("agent exceeded token budget (%d/%d)", usage.TotalTokens, a.maxTokensBudget)
			agentErr := &AgentError{
				Code:       "token_budget_exceeded",
				Message:    err.Error(),
				Suggestion: "Increase token budget or simplify the request.",
			}
			emit(AgentEvent{Type: AgentEventError, Err: err.Error(), Error: agentErr})
			return newRunResult(runMessages, ""), err
		}

		// Assemble the system prompt ONCE per turn, before the compaction check,
		// so the check measures the same prompt the request below actually
		// sends (BuildSystemPrompt layers the file-op rule, tool
		// recommendations, the delegation prompt + catalog, and plan-mode text
		// on top of the base a.systemPrompt — all of that was previously
		// invisible to the compaction trigger). M4-2: BuildSystemPrompt no
		// longer layers memory injections — those, plus the date, now live in
		// a.turnInjection (computed once per Run, above) and are appended to
		// the provider view below via appendTurnInjection instead of being
		// baked into this prefix, so this prefix stays byte-stable across an
		// entire Run (automatic prefix caching on OpenAI-compat providers).
		systemPrompt := a.BuildSystemPrompt()

		// T1/T4: derive a per-request compressed prompt view from the canonical
		// runMessages. When aging is disabled this is a zero-copy pass-through.
		// The canonical runMessages (persisted, replayed, mined for memory) are
		// never modified — only the view sent to the provider is compressed.
		// Computed before the compaction check (and recomputed after, if
		// compaction fires) so the check measures what is actually sent, not
		// canonical history that aging may have shrunk considerably. Does NOT
		// yet include a.turnInjection — maybeCompact appends it (via
		// appendTurnInjection) to both its internal estimate and its returned
		// view, exactly once, whether or not compaction actually fires.
		// With the verbatim window on, kept turns are not aged. Aging the
		// dropped prefix is pointless: windowPromptView replaces it with
		// the session summary. See promptViewForRequest.
		promptView := a.promptViewForRequest(runMessages)

		// Unstall check + threshold-triggered compaction (memory flush,
		// escalating retry, stall bookkeeping) — see maybeCompact.
		runMessages, promptView = a.maybeCompact(ctx, sessionID, turn, runMessages, promptView, systemPrompt, emit)

		// Wrap-up request shape (budget exhausted): no tools offered, a
		// notice appended to the prompt VIEW, and a stripped system prompt.
		// The notice deliberately never enters runMessages: the canonical
		// history is persisted and replayed by the REPL for the REST of the
		// session, while the budget is per-Run — a persisted "do not use
		// tools" instruction would poison every later turn (which re-offers
		// tools under a fresh budget). Keeping it view-only mirrors
		// a.turnInjection's volatile-content pattern (M4-2). Re-appended
		// every iteration because the view is rebuilt per turn (compaction
		// retries `continue` through here too).
		reqSystemPrompt := systemPrompt
		var reqTools []models.Tool
		if wrapUp {
			// F2 (M6 review): which notice to inject depends on WHY this run
			// is wrapping up — the tool-call-budget notice is a lie on the
			// wall-clock path (doubly so when a.maxToolCalls is 0/unlimited,
			// the eval harness's actual per-role configuration: the model
			// would be told "you have used your tool call limit ... (0
			// calls)" when no such limit exists at all, and the REAL
			// constraint — time — is never mentioned). See
			// deadlineWrapUpNotice's doc comment; the tool-budget notice
			// itself (toolBudgetExhaustedNotice) is UNCHANGED.
			if woundDownReason == WoundDownReasonDeadline {
				promptView = append(promptView, deadlineWrapUpNotice(sessionID))
			} else {
				promptView = append(promptView, toolBudgetExhaustedNotice(sessionID, a.maxToolCalls))
			}
			reqSystemPrompt = a.wrapUpSystemPrompt()
		} else {
			reqTools = a.tools.List()
		}

		// Phase 0 auxiliary metric: byte breakdown of the outgoing prompt.
		// Captured before the request; combined with the provider's real token
		// counts into one per-turn record once the response arrives.
		var pendingContext ContextBytes
		if a.metrics != nil {
			metricPrompt := systemPrompt
			if wrapUp {
				metricPrompt = reqSystemPrompt
			}
			pendingContext = computeContextBytes(promptView, metricPrompt, a.toolSchemaBytes())
		}

		req := llm.ChatRequest{
			Model:           a.model,
			Messages:        promptView,
			Tools:           reqTools,
			ReasoningEffort: a.reasoningEffort,
			Temperature:     a.temperature,
			MaxTokens:       a.maxTokens,
			SystemPrompt:    reqSystemPrompt,
			ImageDetail:     a.imageDetail,
		}

		aiMessageID := newMessageID("ai")

		// Per-request cancellable ctx (stream idle watchdog, plan #8): a
		// stream that goes silent must not be allowed to hang until the
		// outer deadline (or forever, if there is none — the HTTP client
		// deliberately has no per-request timeout, see pkg/llm/http.go).
		// cancel is handed to consumeStream below, which defers it so the
		// per-request ctx is released on every exit path from this turn's
		// stream consumption; on the early Stream()-error return here it is
		// called explicitly instead, since consumeStream is never reached.
		//
		// Normally a plain cancellable child of ctx — see
		// buildTurnRequestCtx's doc comment for the ONE exception (a
		// deadline-triggered wrap-up turn, M6), which detaches from ctx's
		// cancellation but stays bounded by wrapUpBudget instead.
		//
		// F4 (M6 review): the budget actually handed to buildTurnRequestCtx
		// is capCumulativeWrapUpBudget's answer, not the raw wrapUpBudget —
		// a compaction retry re-entering this same wrap-up phase (the
		// `continue` paths below) must NOT get a full fresh reserve again;
		// it gets only whatever remains of the ONE cumulative allowance
		// wrapUpCumulativeDeadline tracks. See that function's doc comment.
		effectiveWrapUpBudget := capCumulativeWrapUpBudget(wrapUpBudget, wrapUpCumulativeDeadline, time.Now())
		reqCtx, cancel := a.buildTurnRequestCtx(ctx, wrapUp, woundDownReason, effectiveWrapUpBudget)
		// errNormalizeCtx is normally the parent ctx — normalizeRunError's
		// "was THIS run's own deadline the cause?" check is meaningful
		// against it in the common case. The one exception (F1, M6 review):
		// a deadline-triggered wrap-up request runs on reqCtx, detached from
		// the parent's cancellation (see buildTurnRequestCtx) SPECIFICALLY
		// because the parent's deadline is expected to elapse while it is
		// still in flight — that is the wrap-up feature's whole point, not
		// an error. Normalizing against the parent ctx in that case means
		// normalizeRunError sees ctx.Err()==DeadlineExceeded on EVERY
		// wrap-up request that outlives the parent (the common case, not an
		// edge case) and rewrites ANY error — a real provider 503, a
		// connection failure, anything — into a generic *TimeoutError,
		// discarding the actual cause. Using reqCtx instead only reports a
		// timeout when THIS request's own wrapUpBudget is what actually
		// expired.
		errNormalizeCtx := ctx
		if wrapUp && woundDownReason == WoundDownReasonDeadline {
			errNormalizeCtx = reqCtx
		}
		llmTurns++
		llmStart := time.Now()
		stream, err := a.llm.Stream(reqCtx, req)
		if err != nil {
			cancel()
			if isContextOverflowError(err) {
				if compacted, stats, ok := a.compactOnOverflowWithStats(runMessages, systemPrompt, turn, "stream"); ok {
					runMessages = compacted
					emit(AgentEvent{Type: AgentEventCompact, CompactStats: stats})
					continue
				}
			}
			err = normalizeRunError(errNormalizeCtx, err, a.requestTimeout)
			if !errors.Is(err, context.Canceled) {
				a.logger.Warn("llm stream failed", "session_id", sessionID, "model", a.model, "turn", turn, "err", err)
			}
			emit(AgentEvent{Type: AgentEventError, Err: err.Error(), Error: newAgentError(err)})
			return newRunResult(runMessages, ""), err
		}

		streamRes := a.consumeStream(stream, cancel, emit, aiMessageID)
		llmDurationMs := time.Since(llmStart).Milliseconds()
		text := streamRes.text
		toolCalls := streamRes.toolCalls
		streamUsage := streamRes.usage
		stopReason := streamRes.stopReason

		if streamRes.err != nil {
			// Covers both a provider-surfaced chunk error (context overflow
			// or otherwise) and the stream idle watchdog's *TimeoutError —
			// both are handled identically to how the pre-existing chunk-
			// error branch always has: check for context overflow first
			// (compact-and-retry), otherwise normalize and fail the turn.
			if isContextOverflowError(streamRes.err) {
				if compacted, stats, ok := a.compactOnOverflowWithStats(runMessages, systemPrompt, turn, "chunk"); ok {
					runMessages = compacted
					emit(AgentEvent{Type: AgentEventCompact, CompactStats: stats})
					continue
				}
			}
			err := normalizeRunError(errNormalizeCtx, streamRes.err, a.requestTimeout)
			if !errors.Is(err, context.Canceled) {
				a.logger.Warn("llm stream failed", "session_id", sessionID, "model", a.model, "turn", turn, "err", err)
			}
			emit(AgentEvent{Type: AgentEventError, Err: err.Error(), Error: newAgentError(err)})
			return newRunResult(runMessages, wrapUpPartialOutput(wrapUp, text)), err
		}
		if err := ctx.Err(); err != nil && !deadlineWrapUpExpectedErr(wrapUp, woundDownReason, err) {
			err = normalizeRunError(ctx, err, a.requestTimeout)
			emit(AgentEvent{Type: AgentEventError, Err: err.Error(), Error: newAgentError(err)})
			return newRunResult(runMessages, wrapUpPartialOutput(wrapUp, text)), err
		}

		if streamUsage != nil {
			accumulateUsage(usage, streamUsage)
			if streamUsage.InputTokens > 0 {
				usage.ContextTokens = streamUsage.InputTokens
				if !wrapUp {
					sentHeuristic := estimateTokens(promptView, reqSystemPrompt, 0) + a.toolSchemaTokens()
					sentMsgs := max(len(promptView)-1, 0)
					a.setMeasuredTokenAnchor(streamUsage.InputTokens, sentMsgs, sentHeuristic, len(runMessages))
				}
			}
		}
		if streamUsage == nil || streamUsage.InputTokens <= 0 {
			usage.ContextTokens = a.estimateContextTokens(promptView, reqSystemPrompt)
		}
		emit(AgentEvent{Type: AgentEventUsage, MessageID: aiMessageID, Usage: cloneUsage(usage)})

		// Phase 0 primary metric: provider-reported tokens for this turn, joined
		// with the pre-request byte breakdown. Emitted even when the provider
		// omits usage (tokens = 0) so the byte buckets are still captured.
		if a.metrics != nil {
			m := TurnMetrics{
				Timestamp:  time.Now().UTC().Format(time.RFC3339),
				SessionID:  sessionID,
				Model:      a.model,
				AgentType:  string(a.agentType),
				Turn:       turn,
				DurationMs: llmDurationMs,
				Context:    pendingContext,
			}
			if streamUsage != nil {
				m.InputTokens = streamUsage.InputTokens
				m.OutputTokens = streamUsage.OutputTokens
				m.CacheReadTokens = streamUsage.CacheReadTokens
			}
			// If provider doesn't return input_tokens, estimate from bytes
			if m.InputTokens == 0 && pendingContext.TotalBytes > 0 {
				m.InputTokens = estimateInputTokens(pendingContext)
			}
			a.metrics.RecordTurn(m)
		}

		a.logger.Debug("llm response", "turn", turn, "text_len", len(text), "tool_calls", len(toolCalls), "stop", stopReason)
		assistantMetadata := map[string]string{"stop_reason": stopReason}
		if streamUsage != nil {
			if raw, err := json.Marshal(streamUsage); err == nil {
				assistantMetadata["usage_metadata"] = string(raw)
			}
		}
		assistantMessage := models.Message{
			ID:             aiMessageID,
			SessionID:      sessionID,
			Role:           models.RoleAI,
			Content:        text,
			ThinkingBlocks: streamRes.thinkingBlocks,
			ToolCalls:      toolCalls,
			Metadata:       assistantMetadata,
			CreatedAt:      time.Now().UTC(),
		}
		if assistantMessage.Content != "" || len(assistantMessage.ToolCalls) > 0 {
			runMessages = append(runMessages, assistantMessage)
		}

		if len(toolCalls) == 0 {
			// Only a genuine INPUT-overflow stop reason (the provider
			// rejected the request itself, no tool calls, no text) is worth
			// a compact-and-retry: compactMessages rewrites content but
			// preserves message *count*, so the previous gate here
			// (didCompact && len(compacted) < len(runMessages)) was
			// provably always false — the same defect compactOnOverflow's
			// comment documents for the chunk.Err path. Delegate to that
			// already-fixed helper (it does its own token-size comparison
			// and provider-anchor invalidation) and retry on success,
			// mirroring the chunk.Err overflow path above.
			if isInputContextOverflow(stopReason) {
				if compacted, stats, ok := a.compactOnOverflowWithStats(runMessages, systemPrompt, turn, "no-tool-calls"); ok {
					runMessages = compacted
					emit(AgentEvent{Type: AgentEventCompact, CompactStats: stats})
					continue
				}
			} else if isOutputTruncation(stopReason) {
				// The request fit fine; the provider truncated its
				// *response*. Compacting conversation history cannot fix
				// output truncation, so just warn and end the run below.
				a.logger.Warn("output truncated (max_tokens/length) and no tool calls; compaction cannot help output truncation", "turn", turn, "stop_reason", stopReason)
			}
			if strings.TrimSpace(assistantMessage.Content) == "" {
				// A turn that calls no tools AND produces no text is never a
				// legitimate success, wrap-up or not: every consumer of
				// FinalOutput (the task tool's caller, REPL rendering, eval
				// assertions) treats "" as "nothing happened", never as a
				// deliberate answer, and no role contract (.deepai/agents/
				// *.yaml, none of which even sets output_schema today) records
				// an empty final answer as valid. Before this guard moved out
				// of `if wrapUp`, a PLAIN final turn (no wrap-up at all) that
				// ended this way returned (assistantMessage.Content, nil) —
				// success, with the caller only finding out something was
				// wrong when its own downstream assertions failed on the
				// empty string. That is the exact shape a real eval run hit:
				// turn 0 called a tool, turn 1 ended the stream normally
				// (Stop: "stop") with no text and no tool calls, well before
				// any deadline or tool-call budget — Run reported success
				// with FinalOutput="" and err==nil.
				//
				// Known gap (out of scope here): this guard only fires at a
				// turn boundary. A single final turn that itself runs long
				// (streaming for a while before ending empty, or stalling)
				// isn't caught any sooner by this check — that needs watching
				// the wall clock DURING generation, which collides with
				// consumeStream's idle watchdog and belongs in its own pass.
				//
				// F2 (unchanged, 0d88bc5): a wrap-up's message names the REAL
				// trigger via woundDownReason — a wall-clock wrap-up has no
				// tool call budget to speak of (a.maxToolCalls may be
				// 0/unlimited), so that wording would be nonsensical there.
				var err error
				switch {
				case wrapUp && woundDownReason == WoundDownReasonDeadline:
					err = errors.New("agent's wall-clock deadline forced a wrap-up and the wrap-up turn produced no output")
				case wrapUp:
					err = fmt.Errorf("agent exceeded tool call budget (%d) and the wrap-up turn produced no output", a.maxToolCalls)
				default:
					err = errors.New("agent turn ended with no tool calls and no output")
				}
				emit(AgentEvent{Type: AgentEventError, Err: err.Error(), Error: newAgentError(err)})
				return newRunResult(runMessages, ""), err
			}
			emit(AgentEvent{
				Type:      AgentEventEnd,
				MessageID: aiMessageID,
				Text:      assistantMessage.Content,
				Usage:     cloneUsage(usage),
			})
			return newRunResult(runMessages, assistantMessage.Content), nil
		}

		if wrapUp {
			// A provider returned tool calls despite being offered none — only
			// possible for a misbehaving backend (the len(toolCalls)==0 branch
			// above already returned, so calls are non-empty here). Every
			// tool_use ID on the assistant message above still needs a
			// matching tool_result for the persisted history to stay
			// replayable, so synthesize refusals, then end the run with
			// whatever text came alongside them (graceful when there is any,
			// error only when there is nothing at all to hand back).
			// F2: same real-trigger naming as the empty-output branch above,
			// for both the synthesized-refusal reason string and the hard
			// error when there's no text alongside the refused calls either.
			refusalReason := fmt.Sprintf("not executed: tool call budget (%d) exhausted", a.maxToolCalls)
			if woundDownReason == WoundDownReasonDeadline {
				refusalReason = "not executed: wall-clock deadline forced a wrap-up"
			}
			runMessages = appendSynthesizedRefusals(runMessages, sessionID, toolCalls, refusalReason)
			if strings.TrimSpace(text) == "" {
				var err error
				if woundDownReason == WoundDownReasonDeadline {
					err = errors.New("agent's wall-clock deadline forced a wrap-up before a final answer was produced")
				} else {
					err = fmt.Errorf("agent exceeded tool call budget (%d)", a.maxToolCalls)
				}
				emit(AgentEvent{Type: AgentEventError, Err: err.Error(), Error: newAgentError(err)})
				return newRunResult(runMessages, ""), err
			}
			emit(AgentEvent{Type: AgentEventEnd, MessageID: aiMessageID, Text: text, Usage: cloneUsage(usage)})
			return newRunResult(runMessages, text), nil
		}

		// Parent-budget passthrough (plan §M2.2 carry-forward): compute the
		// REMAINING token budget once per batch, here on the Run goroutine —
		// usage is loop state and must not be read from inside the parallel
		// path's goroutines below. Injected into the tool ctx so a subagent
		// spawned via the task tool can't be handed an unlimited budget
		// underneath a parent that itself is running under MaxTokensBudget
		// (pkg/tools/subagent.go folds this into SubagentConfig.TokenBudget).
		// A parent without a budget (maxTokensBudget<=0) leaves ctx
		// untouched, so downstream behavior is unchanged.
		//
		// Staleness consequence (accepted): remaining is a snapshot of
		// usage as of the TOP of this batch, computed once and reused for
		// every call in it — a batch of N task calls (e.g. a ParallelSafe
		// fan-out) each independently sees that SAME pre-batch remaining,
		// not remaining-minus-what-earlier-calls-in-this-batch-already-
		// spent. Since none of those calls' own usage is known until they
		// complete, N concurrent subagents could jointly draw up to N times
		// the parent's actual remaining budget before anything notices.
		// This is bounded, not unbounded: the parent's own turn-top budget
		// check (`usage.TotalTokens >= a.maxTokensBudget`, above) rolls up
		// every subagent's usage via addSubagentUsage and will catch the
		// overage at the START of the NEXT turn, ending the run. Tightening
		// this further (e.g. reserving remaining/N per call, or serializing
		// budget decisions across a batch) is out of scope here.
		dispatchCtx := ctx
		if a.maxTokensBudget > 0 {
			remaining := a.maxTokensBudget - usage.TotalTokens
			if remaining < 0 {
				remaining = 0
			}
			dispatchCtx = tools.WithRemainingTokenBudget(ctx, remaining)
		}

		// Tool calls execution.
		// The batch is partitioned into maximal runs of CONSECUTIVE
		// ParallelSafe calls (see partitionToolCalls); each run executes
		// concurrently, each unsafe call executes alone, and the runs execute
		// in batch order so relative ordering is untouched. Requiring the
		// WHOLE batch to be parallel-safe meant a single bash call alongside
		// four task calls serialized all four subagents.
		//
		// ParallelSafe is a handler-level thread-safety promise, not a
		// side-effect-freedom promise: a ParallelSafe tool's Go code has no
		// shared mutable state that concurrent invocations could race on, but
		// its effects (e.g. task spawning subagents that write files or run
		// git) can still collide with each other across goroutines. That
		// cross-goroutine side-effect discipline is governed by prompt-level
		// constraints (see delegationStrategy's "Parallel delegation"
		// section), not by this loop.
		segments := a.partitionToolCalls(toolCalls)
		hasParallelRun := false
		for _, seg := range segments {
			if seg.parallel && seg.end-seg.start > 1 {
				hasParallelRun = true
				break
			}
		}
		if hasParallelRun {
			if len(segments) > 1 {
				a.logger.Debug("tool batch partitioned",
					"calls", len(toolCalls), "segments", len(segments))
			}
			runningCalls := make([]models.ToolCall, len(toolCalls))
			for i, call := range toolCalls {
				emit(AgentEvent{
					Type:      AgentEventToolCall,
					MessageID: aiMessageID,
					ToolCall:  &call,
					ToolEvent: newToolCallEvent(call, nil),
				})
				running := call
				running.Status = models.CallStatusRunning
				running.StartedAt = time.Now().UTC()
				runningCalls[i] = running
				emit(AgentEvent{
					Type:      AgentEventToolCallStart,
					ToolCall:  &running,
					ToolEvent: newToolCallEvent(running, nil),
				})
			}
			// Decide fan-out cap admission for the WHOLE batch up front, on
			// this single goroutine, before any tool actually executes. A
			// batch straddling the cap runs the calls under it and refuses
			// the calls over it (M2-2 12c) — admission order follows batch
			// order, not completion order.
			overCap := make([]bool, len(toolCalls))
			for i, call := range toolCalls {
				overCap[i] = taskCallOverCap(&taskCallCount, call)
			}
			// Budget counting happens here, on this goroutine, before fan-out:
			// only admitted calls (not task-cap refusals) execute and count.
			for i := range toolCalls {
				if !overCap[i] {
					toolCallsExecuted++
				}
			}

			// When the parent runs under a token budget, split the remaining
			// budget evenly across the task calls in this batch so N parallel
			// subagents can't jointly draw N×remaining. Non-task calls and
			// budget-less parents keep the shared dispatchCtx.
			taskCount := 0
			for i, call := range toolCalls {
				if !overCap[i] && call.Name == "task" {
					taskCount++
				}
			}
			perTaskCtx := dispatchCtx
			if taskCount > 1 && a.maxTokensBudget > 0 {
				remaining := a.maxTokensBudget - usage.TotalTokens
				if remaining < 0 {
					remaining = 0
				}
				perTaskCtx = tools.WithRemainingTokenBudget(ctx, remaining/taskCount)
			}

			results := make([]models.ToolResult, len(toolCalls))
			execFor := func(i int, call models.ToolCall) context.Context {
				if call.Name == "task" && taskCount > 1 {
					return perTaskCtx
				}
				return dispatchCtx
			}
			// runOne executes call i and reports its completion immediately,
			// so the UI reflects completion order instead of being pinned to
			// the slowest call in the segment — see emitToolCallEnd.
			runOne := func(i int) {
				if overCap[i] {
					results[i] = synthesizeTaskCapResult(toolCalls[i])
				} else {
					results[i] = a.runOneTool(execFor(i, toolCalls[i]), sessionID, toolCalls[i])
				}
				// Offload BEFORE reporting: the event must carry the offload
				// reference (path + head/tail), not the head of the raw
				// payload. handleResult's own offloadIfNeeded below is a
				// no-op once this one has run — see its doc comment.
				a.offloadIfNeeded(&results[i], a.offloadDir)
				emitToolCallEnd(emit, runningCalls[i], results[i])
			}
			// Segments run in batch order; only the parallel ones fan out.
			// This preserves the relative order of every call while still
			// overlapping the consecutive parallel-safe runs — a lone bash
			// call in a batch of task calls no longer serializes them all.
			limit := a.maxToolConcurrency
			if limit <= 0 {
				limit = defaultMaxToolConcurrency
			}
			for _, seg := range segments {
				if !seg.parallel || seg.end-seg.start == 1 {
					for i := seg.start; i < seg.end; i++ {
						runOne(i)
					}
					continue
				}
				var wg sync.WaitGroup
				sem := make(chan struct{}, limit)
				for i := seg.start; i < seg.end; i++ {
					// A call refused by the fan-out cap does no work at all:
					// runOne just synthesizes its refusal and reports it.
					// Resolve those inline, never through the semaphore —
					// queued behind admitted calls, a refusal that costs
					// nothing waited out an 18-minute subagent before its
					// tool_call_end was emitted, and the UI showed "⚙ task…"
					// for it the whole time.
					if overCap[i] {
						runOne(i)
						continue
					}
					wg.Add(1)
					go func() {
						defer wg.Done()
						sem <- struct{}{}
						defer func() { <-sem }()
						runOne(i)
					}()
				}
				wg.Wait()
			}

			// Per-result bookkeeping (usage rollup, offload, message
			// append, metrics, events, breaker observation) is identical to
			// the serial path below — run through the shared helper, in
			// batch order, so both paths enforce identical limits and
			// invariants from one implementation. See toolBatchState.
			batch := newToolBatchState(ctx, a, sessionID, turn, breaker, usage, emit, runMessages)
			for i, call := range toolCalls {
				obs := batch.handleResult(call, results[i])
				if obs.fatalErr != nil {
					// Invariant that matters here: every tool_use ID on the
					// assistant message that started this batch MUST have a
					// matching tool_result in runMessages, or the next
					// Anthropic request is malformed — and the REPL persists
					// runMessages even on error, so a dropped result would
					// permanently poison the session. results[i+1:] were
					// already computed by the goroutines above (the whole
					// batch runs concurrently before this observation loop
					// starts), so append them now (usage + offload only,
					// matching the original tail loop's scope) even though
					// the breaker already decided to stop, then flush any
					// pending hints only AFTER every tool result of this
					// batch — a hint (RoleHuman) must never land between the
					// assistant tool_calls message that started this batch
					// and any of its tool results (M1-7).
					batch.appendRemaining(toolCalls[i+1:], results[i+1:])
					batch.flushPendingHints()
					emit(AgentEvent{Type: AgentEventError, Err: obs.fatalErr.Error(), Error: obs.fatalAgentErr})
					return newRunResult(batch.runMessages, ""), obs.fatalErr
				}
			}
			batch.finishBatch()
			runMessages = batch.runMessages
			if err := ctx.Err(); err != nil {
				err = normalizeRunError(ctx, err, a.requestTimeout)
				emit(AgentEvent{Type: AgentEventError, Err: err.Error(), Error: newAgentError(err)})
				return newRunResult(runMessages, ""), err
			}
			continue
		}

		// Per-result bookkeeping mirrors the parallel path above — see
		// toolBatchState.
		batch := newToolBatchState(ctx, a, sessionID, turn, breaker, usage, emit, runMessages)
		for idx, call := range toolCalls {
			emit(AgentEvent{
				Type:      AgentEventToolCall,
				MessageID: aiMessageID,
				ToolCall:  &call,
				ToolEvent: newToolCallEvent(call, nil),
			})
			startedAt := time.Now().UTC()
			runningCall := call
			runningCall.Status = models.CallStatusRunning
			runningCall.StartedAt = startedAt
			emit(AgentEvent{
				Type:      AgentEventToolCallStart,
				ToolCall:  &runningCall,
				ToolEvent: newToolCallEvent(runningCall, nil),
			})

			var result models.ToolResult
			if taskCallOverCap(&taskCallCount, call) {
				// Fan-out cap (M2-2 12c): refuse without executing — never
				// reaches the subagent pool's StartTask.
				result = synthesizeTaskCapResult(call)
			} else {
				toolCallsExecuted++
				result = a.runOneTool(dispatchCtx, sessionID, call)
			}

			// Offload before reporting — same reason as the parallel path.
			a.offloadIfNeeded(&result, a.offloadDir)
			emitToolCallEnd(emit, runningCall, result)

			// A "skill" or "todo_write" result's cross-request side effects
			// (system prompt / turn injection updates) are applied inside
			// batch.handleResult below, not here — see its doc comment for
			// why that single call site covers both this serial path and
			// the parallel path's observation loop.
			obs := batch.handleResult(call, result)
			if obs.fatalErr != nil {
				// Invariant that matters here: every tool_use ID on the
				// assistant message that started this batch MUST have a
				// matching tool_result in runMessages, or the next Anthropic
				// request is malformed. Unlike the parallel path, the serial
				// loop never executed the remaining calls in this batch —
				// there are no computed results to append, so synthesize a
				// failed placeholder for each one instead, then flush any
				// pending hints only AFTER those synthesized results — a
				// hint (RoleHuman) must never land between the assistant
				// tool_calls message that started this batch and any of its
				// tool results (M1-7).
				batch.appendSynthesizedFailures(toolCalls[idx+1:])
				batch.flushPendingHints()
				emit(AgentEvent{Type: AgentEventError, Err: obs.fatalErr.Error(), Error: obs.fatalAgentErr})
				return newRunResult(batch.runMessages, ""), obs.fatalErr
			}

			if err := ctx.Err(); err != nil {
				// Same pairing invariant as the fatal branch above: the serial
				// loop never executed toolCalls[idx+1:], so synthesize a failed
				// placeholder for each one — runMessages is persisted even on
				// error, and a tool_use without its tool_result poisons every
				// later request of the session (issue #50).
				batch.appendSynthesizedFailures(toolCalls[idx+1:])
				batch.flushPendingHints()
				err = normalizeRunError(ctx, err, a.requestTimeout)
				emit(AgentEvent{Type: AgentEventError, Err: err.Error(), Error: newAgentError(err)})
				return newRunResult(batch.runMessages, ""), err
			}
		}
		batch.finishBatch()
		runMessages = batch.runMessages
	}
}

func (a *Agent) emit(evt AgentEvent) {
	a.eventsMu.RLock()
	defer a.eventsMu.RUnlock()
	if a.eventsClosed {
		return
	}
	select {
	case a.events <- evt:
	default:
		// Buffer full — a slow consumer (renderer / HTTP client) is falling
		// behind. We still drop to keep the agent live, but surface it once so
		// the missing chunks aren't completely silent. Final assistant text is
		// always re-emitted in AgentEventEnd.Text, so correctness is preserved.
		if a.eventDropWarned.CompareAndSwap(false, true) {
			a.logger.Warn("agent event channel full, dropping events", "event_type", evt.Type, "buffer_size", cap(a.events))
		}
	}
}

func (a *Agent) closeEvents() {
	a.eventsMu.Lock()
	defer a.eventsMu.Unlock()
	if a.eventsClosed {
		return
	}
	close(a.events)
	a.eventsClosed = true
}

// wrapUpPartialOutput is what Run hands back as FinalOutput when an error
// ends the run right after a turn generated some text. For a WRAP-UP turn
// (budget or deadline already spent, tools withdrawn) that text IS the final
// answer, merely cut short, so it is returned alongside the error for callers
// that would rather keep a truncated answer than none — a 50-tool-call evolve
// run once lost 96s of report this way. On any other turn the text is
// mid-thought narration and stays discarded: FinalOutput always means "the
// answer".
func wrapUpPartialOutput(wrapUp bool, text string) string {
	if !wrapUp || strings.TrimSpace(text) == "" {
		return ""
	}
	return text
}

// toolBudgetExhaustedNotice is the RoleHuman message appended to the prompt
// VIEW (never the canonical runMessages — see the wrap-up block in Run) when
// a run's tool-call budget (AgentConfig.MaxToolCalls) is exhausted, right
// before the wrap-up request that is sent without tools. It carries
// metaAgentInjected like the breaker's hints and lands in the same safe
// position they use — after the batch's tool results, never between an
// assistant tool_calls message and its results (M1-7).
func toolBudgetExhaustedNotice(sessionID string, maxToolCalls int) models.Message {
	return models.Message{
		ID:        newMessageID("human"),
		SessionID: sessionID,
		Role:      models.RoleHuman,
		Metadata:  map[string]string{metaAgentInjected: "true"},
		Content: fmt.Sprintf(
			"You have used your tool call limit for this task (%d calls). "+
				"Do not attempt any further tool calls. Give your final answer now, "+
				"in the exact output format your instructions specify (if a JSON "+
				"schema or structured format was required, your final answer MUST "+
				"still follow it): summarize what you accomplished, the key results "+
				"or findings, and anything you did not get to complete.",
			maxToolCalls),
		CreatedAt: time.Now().UTC(),
	}
}

// deadlineWrapUpNotice is deadline wrap-up's counterpart to
// toolBudgetExhaustedNotice (F2, M6 review): same shape (prompt-VIEW-only
// RoleHuman message, metaAgentInjected, "stop calling tools / give your
// final answer now / the schema-compliance carve-out"), but naming the REAL
// trigger — time, not a tool-call count that may not even exist
// (a.maxToolCalls is commonly 0/unlimited, e.g. every eval-harness role
// today, which made toolBudgetExhaustedNotice's "(0 calls)" wording read as
// an already-exhausted budget that was never real). The final sentence
// (schema-compliance carve-out + the summarize-what-you-accomplished ask) is
// copied verbatim from toolBudgetExhaustedNotice on purpose — only the
// opening sentence differs.
func deadlineWrapUpNotice(sessionID string) models.Message {
	return models.Message{
		ID:        newMessageID("human"),
		SessionID: sessionID,
		Role:      models.RoleHuman,
		Metadata:  map[string]string{metaAgentInjected: "true"},
		Content: "You are almost out of time for this task. " +
			"Do not attempt any further tool calls. Give your final answer now, " +
			"in the exact output format your instructions specify (if a JSON " +
			"schema or structured format was required, your final answer MUST " +
			"still follow it): summarize what you accomplished, the key results " +
			"or findings, and anything you did not get to complete.",
		CreatedAt: time.Now().UTC(),
	}
}

// wrapUpSystemPrompt builds the system prompt for the forced tool-less
// wrap-up request(s): the base a.systemPrompt (which already carries any
// applied skill body and a Strict OutputSchema's JSON instruction) plus an
// explicit no-tools line — but NONE of BuildSystemPrompt's layers (file-op
// rule, tool recommendations, delegation catalog, plan-mode "call
// exit_plan_mode"), all of which instruct tool use the request cannot back
// up and would contradict the wrap-up notice.
func (a *Agent) wrapUpSystemPrompt() string {
	extra := "You have no tools available for this request. Do not attempt tool calls; give your final answer now."
	if a.systemPrompt == "" {
		return extra
	}
	return a.systemPrompt + "\n\n" + extra
}

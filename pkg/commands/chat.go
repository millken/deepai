package commands

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/millken/deepai/pkg/agent"
	"github.com/millken/deepai/pkg/chat"
	"github.com/millken/deepai/pkg/clarification"
	"github.com/millken/deepai/pkg/claudeplugin"
	"github.com/millken/deepai/pkg/hook"
	"github.com/millken/deepai/pkg/llm"
	"github.com/millken/deepai/pkg/mcp"
	"github.com/millken/deepai/pkg/memory"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/runcode"
	"github.com/millken/deepai/pkg/skill"
	"github.com/millken/deepai/pkg/subagent"
	"github.com/millken/deepai/pkg/tools"
	"github.com/millken/deepai/pkg/tools/builtin"
	"github.com/spf13/cobra"
	_ "modernc.org/sqlite"
)

// Chat flags shared between root and chat subcommand.
var chatFlags struct {
	Query        string
	Resume       string
	Continue     bool
	ContinueAny  bool
	Fork         bool
	Force        bool
	Model        string
	MaxToolCalls int
}

// resumePickerSentinel is the value assigned to -r when used without an argument.
const resumePickerSentinel = "__picker__"

func registerResumeFlag(cmd *cobra.Command) {
	cmd.Flags().StringVarP(&chatFlags.Resume, "resume", "r", "", "Resume a session by ID or title (no arg: interactive picker)")
	if f := cmd.Flags().Lookup("resume"); f != nil {
		f.NoOptDefVal = resumePickerSentinel
	}
}

// registerSessionLockFlags adds the session-lock conflict flags (see
// models.ErrSessionLocked / pkg/chat's AcquireSessionLock): --fork and
// --force are the two ways out when -c/-r resolves to a session another live
// deepai process holds, and --continue-any widens -c from "latest session in
// this directory" back to the old, unscoped "latest session anywhere".
func registerSessionLockFlags(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&chatFlags.ContinueAny, "continue-any", false, "With --continue, resume the most recent session from any directory (pre-fix, unscoped behavior)")
	cmd.Flags().BoolVar(&chatFlags.Fork, "fork", false, "If the resolved session is locked by another deepai process, copy its history into a new session instead of failing")
	cmd.Flags().BoolVar(&chatFlags.Force, "force", false, "Take over a session lock held by another deepai process (unsafe if that process is still running)")
}

func addChat(topLevel *cobra.Command) {
	cmd := &cobra.Command{
		Use:    "chat",
		Short:  "Start an interactive chat session",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runChat(cmd.Context(), chatFlags.Query, chatFlags.Resume, chatFlags.Continue, chatFlags.ContinueAny, chatFlags.Fork, chatFlags.Force, chatFlags.Model, chatFlags.MaxToolCalls)
		},
	}

	cmd.Flags().StringVarP(&chatFlags.Query, "query", "q", "", "Single query (non-interactive mode)")
	registerResumeFlag(cmd)
	cmd.Flags().BoolVarP(&chatFlags.Continue, "continue", "c", false, "Continue most recent session")
	registerSessionLockFlags(cmd)
	cmd.Flags().StringVarP(&chatFlags.Model, "model", "m", "", "Override model from config")
	cmd.Flags().IntVar(&chatFlags.MaxToolCalls, "max-tool-calls", 0, "Max executed tool calls per run (0=unlimited)")
	registerMaxTurnsAlias(cmd)

	topLevel.AddCommand(cmd)
}

// RegisterChatFlags adds chat flags to a command (used by root to support bare `deepai -q`).
func RegisterChatFlags(cmd *cobra.Command) {
	cmd.Flags().StringVarP(&chatFlags.Query, "query", "q", "", "Single query (non-interactive mode)")
	registerResumeFlag(cmd)
	cmd.Flags().BoolVarP(&chatFlags.Continue, "continue", "c", false, "Continue most recent session")
	registerSessionLockFlags(cmd)
	cmd.Flags().StringVarP(&chatFlags.Model, "model", "m", "", "Override model from config")
	cmd.Flags().IntVar(&chatFlags.MaxToolCalls, "max-tool-calls", 0, "Max executed tool calls per run (0=unlimited)")
	registerMaxTurnsAlias(cmd)
}

// registerMaxTurnsAlias keeps the pre-rename --max-turns flag working as an
// alias of --max-tool-calls (same variable), hidden from help.
func registerMaxTurnsAlias(cmd *cobra.Command) {
	cmd.Flags().IntVar(&chatFlags.MaxToolCalls, "max-turns", 0, "Deprecated alias for --max-tool-calls")
	_ = cmd.Flags().MarkHidden("max-turns")
}

func runChat(ctx context.Context, query, resume string, continueLast, continueAny, forkSession, forceSession bool, modelOverride string, maxToolCalls int) error {
	cfg, err := LoadConfig(ConfigFile())
	if err != nil {
		return err
	}

	// Bridge config.yaml token-efficiency settings (token_metrics/token_aging)
	// to the env vars agent.New() reads, so they persist without shell exports.
	applyTokenEfficiencyEnv(cfg)

	if cfg.Provider == "" && len(cfg.Models) == 0 {
		fmt.Fprintln(os.Stderr, "  No provider configured. Run `deepai setup` first.")
		return fmt.Errorf("no provider configured")
	}

	// Build the model registry: explicit multi-model config takes precedence;
	// otherwise fall back to the top-level provider/model (backward compat).
	var modelRegistry *llm.ModelRegistry
	if len(cfg.Models) > 0 {
		// Resolve the default model alias from -m override or config Model.
		// Accept alias name, bare model name, or provider/model ref.
		defaultName := resolveDefaultAlias(cfg.Models, modelOverride, cfg.Model)
		modelRegistry, err = llm.NewModelRegistry(cfg.Models, defaultName)
		if err != nil {
			return fmt.Errorf("build model registry: %w", err)
		}

		// If -m specified a bare model name not in the registry, inject it as a
		// temporary entry under the top-level provider so the session can use it.
		if modelOverride != "" && !modelRegistry.Has(modelOverride) {
			def, _ := modelRegistry.Resolve(defaultName)
			provider := def.Provider
			if provider == "" {
				provider = cfg.Provider
			}
			tmpReg, err2 := llm.NewModelRegistry(append(cfg.Models, llm.ModelDef{
				Name: modelOverride, Provider: provider, Model: modelOverride, BaseURL: cfg.BaseURL,
			}), modelOverride)
			if err2 != nil {
				return fmt.Errorf("build model registry with -m override: %w", err2)
			}
			modelRegistry = tmpReg
		}
	} else {
		// Backward compat: single provider/model from top-level config.
		modelName := cfg.Model
		if modelOverride != "" {
			modelName = modelOverride
		}
		if modelName == "" {
			modelName = "default"
		}
		modelRegistry = llm.NewSingleModelRegistry(cfg.Provider, modelName, cfg.BaseURL)
	}

	// Safety floor: when the user has not configured a context window, the
	// agent's proactive compaction is disabled (react.go gates on >0) and a
	// long session can grow runMessages until the model itself rejects the
	// request. 192k just enables the 75%-threshold compaction loop for the
	// common large-context tier; smaller-window providers are still covered
	// because the estimate now anchors to the provider's reported token count
	// and the reactive overflow backstop retries with compaction. Users who
	// know their model's exact window can override via config.yaml.
	if cfg.ContextWindow <= 0 {
		cfg.ContextWindow = 192000
	}

	slog.Debug("chat config",
		"models", len(modelRegistry.List()),
		"default_model", modelRegistry.DefaultName(),
		"context_window", cfg.ContextWindow,
		"database_url_set", cfg.DatabaseURL != "",
	)

	// Get the default provider for tools that need a provider at registration
	// time (git_auto_commit) and for memory extractors.
	defaultProvider, defaultModelName, err := modelRegistry.ProviderFor(modelRegistry.DefaultName())
	if err != nil {
		return fmt.Errorf("resolve default model: %w", err)
	}

	workDir, err := os.Getwd()
	if err != nil {
		return err
	}

	registry := tools.NewRegistry()

	// Discover Claude plugins early — the agent catalog feeds the task tool's
	// advertised agent_type list. claudeplugin owns discovery/parsing.
	plugins, pluginProblems := claudeplugin.Discover(workDir)
	var pluginRoots, pluginAgentDirs []string
	var pluginCommandDirs []chat.PluginCommandDir
	pluginServers := map[string]mcp.ServerConfig{}
	for _, p := range plugins {
		pluginRoots = append(pluginRoots, p.SkillRoot())
		pluginAgentDirs = append(pluginAgentDirs, p.AgentDir())
		pluginCommandDirs = append(pluginCommandDirs, chat.PluginCommandDir{Plugin: p.Name, Dir: p.CommandDir()})
		servers, mcpProblem := p.MCPServers()
		if mcpProblem != "" {
			pluginProblems = append(pluginProblems, fmt.Sprintf("%s: %s", p.Name, mcpProblem))
			continue
		}
		for name, sc := range servers {
			pluginServers[name] = sc
		}
	}

	// Load file-based slash commands (user + project + plugin).
	commands, cmdProblems := chat.LoadCommands(workDir, pluginCommandDirs)
	pluginProblems = append(pluginProblems, cmdProblems...)

	// Enumerate advertised agents (project + plugin + builtin). The same
	// pluginAgentDirs slice is handed to the executor so advertising and
	// execution agree on each type's source.
	agentCatalog, agentProblems := agent.EnumerateAgentsReported(workDir, pluginAgentDirs)
	for _, p := range agentProblems {
		slog.Warn("agent config load issue", "err", p)
	}
	agentOpts := make([]tools.AgentOption, 0, len(agentCatalog))
	for _, a := range agentCatalog {
		agentOpts = append(agentOpts, tools.AgentOption{Type: string(a.Type), Description: a.Description})
	}
	// Load skills (plugin roots included; LoadAllReported appends /skills itself)
	// BEFORE registerChatTools: the subagent executor needs the registry
	// wired in (WithSkillRegistry) regardless of whether the skill TOOL ends
	// up registered below — a role's `skills:` preload doesn't depend on the
	// skill tool at all. Warnings are surfaced below for plugin-source dirs.
	skillReg := skill.NewRegistry()
	skillWarnings := skillReg.LoadAllReported(workDir, pluginRoots)
	for _, w := range skillWarnings {
		slog.Warn("skill load issue", "source", w.Source, "dir", w.Dir, "err", w.Msg)
	}

	// Load DEEPAI.md operator instructions once, for BOTH consumers: the REPL
	// agent's system prompt and every dispatched subagent's (WithInstructions
	// in registerChatTools) — a reviewer that never sees “使用中文” cannot obey it.
	var systemPrompt string
	for _, p := range []string{
		GlobalInstructions(),
		ProjectInstructions(workDir),
	} {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if content := strings.TrimSpace(string(data)); content != "" {
			if systemPrompt != "" {
				systemPrompt += "\n\n"
			}
			systemPrompt += content
		}
	}

	subPool := registerChatTools(registry, modelRegistry, defaultProvider, cfg.IsAutonomous(), workDir, cfg.ContextWindow, cfg.Temperature, pluginAgentDirs, agentOpts, skillReg, systemPrompt, resolveSubagentTimeout(cfg.SubagentTimeoutMinutes))
	if cfg.IsAutonomous() {
		slog.Info("autonomous mode enabled: ask_clarification will not block")
	}

	if skillReg.Count() > 0 {
		if err := registry.Register(skill.SkillToolWithRegistry(skillReg)); err != nil {
			slog.Warn("register skill tool failed", "err", err)
		}
		slog.Debug("loaded skills", "count", skillReg.Count(), "names", strings.Join(skillReg.AvailableNames(), ", "))
	}

	// Load MCP servers: disk config (<workdir>/.mcp.json, ~/.deepai/mcp.json)
	// plus plugin-bundled servers, merged. ctx is the session ctx — it is bound
	// to each server's lifetime, so it must outlive the REPL; closers tear
	// clients down at session end.
	mcpClosers, mcpReport := mcp.LoadWithServers(ctx, registry, workDir, pluginServers)
	defer func() {
		for _, closeFn := range mcpClosers {
			closeFn()
		}
	}()

	// Combine the startup report: plugin/skill problems first, then MCP summary.
	var reportParts []string
	for _, pp := range pluginProblems {
		reportParts = append(reportParts, "plugin "+pp)
	}
	for _, w := range skillWarnings {
		if w.Source == "plugin" {
			reportParts = append(reportParts, "plugin skill "+w.Dir+": "+w.Msg)
		}
	}
	if mcpReport != "" {
		reportParts = append(reportParts, mcpReport)
	}
	startupReport := strings.Join(reportParts, ", ")

	// Open unified SQLite database.
	dbPath := DBFile()
	// _txlock=immediate: see the matching DSN comment in
	// pkg/chat/session.go NewSQLiteSessionStore — this is the production
	// code path (the *sql.DB opened here is what chat.NewSQLiteSessionStoreFromDB
	// wraps below), so it must carry the same fix or the fix only exists in
	// tests and the migration-only helper, never in the shipped binary.
	dsn := dbPath + "?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()

	sessStore := chat.NewSQLiteSessionStoreFromDB(db)
	if err := sessStore.Migrate(); err != nil {
		return fmt.Errorf("migrate session schema: %w", err)
	}

	// Memory service: reuse the same DB.
	var memService *memory.Service
	var memExtractor memory.Extractor
	var prefExtractor memory.Extractor
	memStore := memory.NewSQLiteStoreFromDB(db)
	memService = memory.NewService(slog.Default(), memStore, nil)
	if err := memService.AutoMigrate(ctx); err != nil {
		slog.Warn("memory auto-migrate failed", "err", err)
	}
	memClient := memory.NewLLMClient(defaultProvider, defaultModelName)
	memExtractor = memClient
	// The same client answers the auto-refine gate. Without a reviewer the gate
	// fails open and every checkpoint extracts unconditionally, so wiring this is
	// what makes auto-refine an optimisation rather than a no-op.
	memService.WithReviewer(memClient)
	prefExtractor = memory.NewPreferenceExtractor(defaultProvider, defaultModelName)
	slog.Debug("memory service enabled", "store", dbPath)

	// Handle -r with no argument: interactive picker.
	if resume == resumePickerSentinel {
		sess, err := chat.PickSession(sessStore)
		if err != nil {
			return err
		}
		resume = sess.ID
	}

	// Hook wiring: nil unless configured — the REPL's nil branches then keep
	// everything off (docs/HOOKS.md).
	var hooksEmitter hook.Emitter
	if len(cfg.Notifications) > 0 {
		hooksEmitter = hook.NewDispatcher(cfg.Notifications)
	}
	var controlSource hook.Poller
	if src, ok := hook.NewControlSource(cfg.Control); ok {
		controlSource = src
	}
	var controlPoll time.Duration
	if cfg.Control != nil && cfg.Control.PollSeconds > 0 {
		controlPoll = time.Duration(cfg.Control.PollSeconds) * time.Second
	}

	replCfg := chat.ReplConfig{
		Provider:               cfg.Provider,
		ModelRegistry:          modelRegistry,
		DatabaseURL:            cfg.DatabaseURL,
		ContextWindow:          cfg.ContextWindow,
		MaxToolCalls:           maxToolCalls,
		RequestTimeout:         resolveRequestTimeout(cfg.RequestTimeout),
		Temperature:            cfg.Temperature,
		Query:                  query,
		ResumeSession:          resume,
		ContinueLast:           continueLast,
		ContinueAny:            continueAny,
		ForkSession:            forkSession,
		ForceSession:           forceSession,
		SystemPrompt:           systemPrompt,
		WorkDir:                workDir,
		ToolRegistry:           registry,
		SkillRegistry:          skillReg,
		MemoryService:          memService,
		MemoryAutoRefine:       !cfg.MemoryAutoRefineDisabled,
		MemoryRefineInterval:   resolveRefineInterval(cfg.MemoryRefineInterval),
		KeepFullTurns:          agent.ResolveKeepFullTurns(cfg.SessionKeepTurns),
		SessionSummaryDisabled: cfg.SessionSummaryDisabled,
		SessionSummaryModel:    strings.TrimSpace(cfg.SessionSummaryModel),
		ToolOffloadBytes:       cfg.ToolOffloadBytes,
		ToolSearch:             toolSearchEnabled(),
		MemoryExtractor:        memExtractor,
		PreferenceExtractor:    prefExtractor,
		SessionRepo:            sessStore,
		InputHistoryFile:       InputHistoryFile(),
		SandboxBaseDir:         SandboxDir(),
		MCPReport:              startupReport,
		Commands:               commands,
		AgentCatalog:           agentCatalog,
		TaskCanceller:          subPool,
		ReviewAfterEdit:        cfg.ReviewAfterEdit,
		ReviewTokenBudget:      resolveReviewTokenBudget(cfg.ReviewTokenBudget),
		ReviewTimeout:          resolveReviewTimeout(cfg.ReviewTimeoutMinutes),
		ReviewMaxToolCalls:     cfg.ReviewMaxToolCalls,
		ReviewModel:            strings.TrimSpace(cfg.ReviewModel),
		ReviewReasoningEffort:  strings.TrimSpace(cfg.ReviewReasoningEffort),
		PRReviewAuto:           !cfg.PRReviewAutoDisabled,
		PRAutoMerge:            cfg.PRAutoMerge,
		PRReviewRounds:         cfg.PRReviewRounds,
		PRReviewMinSeverity:    strings.TrimSpace(cfg.PRReviewMinSeverity),
		MissionOnPlan:          cfg.MissionOnPlan,
		Hooks:                  hooksEmitter,
		Control:                controlSource,
		ControlPollInterval:    controlPoll,
	}

	repl, err := chat.NewRepl(replCfg)
	if err != nil {
		return err
	}

	return repl.Run(ctx)
}

// registerChatTools returns the subagent pool so the REPL can cancel a single
// task from the UI; the pool is created here because this is where the tool
// registry is assembled.
func registerChatTools(registry *tools.Registry, modelRegistry *llm.ModelRegistry, defaultProvider llm.LLMProvider, autonomous bool, workDir string, contextWindow int, temperature *float64, pluginAgentDirs []string, agentOpts []tools.AgentOption, skillReg *skill.Registry, instructions string, subagentTimeout time.Duration) *subagent.Pool {
	mustRegisterTool(registry, builtin.BashTool())
	mustRegisterTool(registry, builtin.CIWaitTool())
	mustRegisterTool(registry, builtin.FigmaTool())
	mustRegisterTool(registry, clarification.AskClarificationToolWithMode(autonomous))

	// Subagent tools. pluginAgentDirs is the same slice EnumerateAgents used, so
	// advertised agents resolve to the same source at execution time.
	// WithSkillRegistry is unconditional — a role's `skills:` preload and a
	// task's fork-skill (`skill` arg) don't depend on whether the skill TOOL
	// itself got registered (that's gated on skillReg.Count() > 0, below).
	subExecutor := agent.NewSubagentExecutor(modelRegistry, registry, nil).
		WithWorkDir(workDir).
		WithContextWindow(contextWindow).
		WithMaxTokens(subagentMaxTokens()).
		WithTemperature(temperature).
		WithPluginAgentDirs(pluginAgentDirs).
		WithSkillRegistry(skillReg).
		WithInstructions(instructions)
	// subagentTimeout (0 = none) is the only deadline pkg/agent's wall-clock
	// wrap-up reads. The interactive default is 0: a dispatched coder runs
	// until it stops or the parent turn ends. A positive value, from
	// subagent_timeout in config.yaml, is what turns the wrap-up on.
	subPool := agent.NewSubagentPool(subExecutor, subagentTimeout)
	mustRegisterTool(registry, tools.TaskTool(subPool, agentOpts))
	mustRegisterTool(registry, tools.GitAutoCommitTool(defaultProvider))

	for _, tool := range builtin.FileTools() {
		mustRegisterTool(registry, tool)
	}
	mustRegisterTool(registry, builtin.RecallOutputTool(agent.DefaultOffloadDir()))
	for _, tool := range builtin.WebTools() {
		mustRegisterTool(registry, tool)
	}
	for _, tool := range builtin.DocxTools() {
		mustRegisterTool(registry, tool)
	}
	// todo_write reaches the main interactive agent through this registry,
	// not through any AgentTypeConfig.DefaultTools entry: the main REPL
	// agent never declares an AgentType (see pkg/chat/repl.go's
	// agent.AgentConfig literal), so ApplyAgentType's DefaultTools
	// restriction — which only applies to a DECLARED type — never even
	// consults it for this agent. DefaultTools is the subagent-restriction
	// mechanism instead (pkg/agent/subagent.go): a role with an explicit
	// `tools:` selector that omits todo_write does not get it, but this is
	// NOT a blanket guarantee that every subagent is denied the tool — a
	// project/plugin agent .md with no `tools:` frontmatter at all maps to a
	// nil selector (mapClaudeTools("") in agentmd.go), which
	// selectSubagentTools reads as "no restriction", handing that subagent
	// every registered tool, todo_write included. This is harmless in
	// practice (M5 design): a subagent has no SessionCarry, so a todo_write
	// call there only affects that one already-one-shot Run's own turn
	// injection and is never carried anywhere or aggregated into the
	// parent's view.
	mustRegisterTool(registry, builtin.TodoWriteTool())
	// run_code is opt-in (RUN_CODE_DESIGN §7.1): DEEPAI_RUN_CODE=1 (or config
	// run_code: true, bridged to the env at startup) registers it for the CLI
	// main agent only — the bot runtime's registerTools never includes it.
	// Registration alone grants nothing to subagents: selectSubagentTools
	// strips it unless a role's tools: selector names it explicitly.
	if runCodeEnabled() {
		mustRegisterTool(registry, runcode.RunCodeTool())
	}
	return subPool
}

// runCodeEnabled resolves the DEEPAI_RUN_CODE gate the same way the other
// DEEPAI_* toggles resolve: any non-empty truthy value enables.
func runCodeEnabled() bool {
	v := strings.TrimSpace(os.Getenv("DEEPAI_RUN_CODE"))
	switch strings.ToLower(v) {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

// toolSearchEnabled resolves the DEEPAI_TOOL_SEARCH gate the same way
// runCodeEnabled does.
func toolSearchEnabled() bool {
	v := strings.TrimSpace(os.Getenv("DEEPAI_TOOL_SEARCH"))
	switch strings.ToLower(v) {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

// subagentMaxTokens returns a fresh pointer to agent.ResolveMaxOutputTokens()
// for SubagentExecutor.WithMaxTokens, which takes *int. It exists only so
// this value is read from the one shared resolver rather than a local
// literal — see pkg/chat/repl.go's mainAgentMaxTokens, which the main agent
// must keep in step with. ResolveMaxOutputTokens honors an explicit
// DEEPAI_MAX_OUTPUT_TOKENS setting and otherwise falls back to
// agent.DefaultMaxOutputTokens; it never returns 0.
func subagentMaxTokens() *int {
	n := agent.ResolveMaxOutputTokens()
	return &n
}

// defaultRefineInterval is the auto-refine gate cadence when config says
// nothing. It matches the extraction cadence it replaces, so enabling the gate
// changes what a checkpoint costs, not how often one happens.
const defaultRefineInterval = 5

// resolveRefineInterval maps a config value to a usable cadence: absent (0)
// takes the default, negative disables auto-refine, positive is used as is.
//
// The zero case matters. Most config files never mention this key, so reading
// the field directly would hand the REPL an interval of 0. Guarding on
// "interval > 0" would then schedule neither a gated refine nor a fallback
// extraction, and memory would quietly stop being written.
func resolveRefineInterval(turns int) int {
	switch {
	case turns == 0:
		return defaultRefineInterval
	case turns < 0:
		return 0
	default:
		return turns
	}
}

// resolveRequestTimeout converts a config value (in minutes) to a duration.
// 0 means unlimited — the agent run is bounded only by context cancellation.
func resolveRequestTimeout(minutes int) time.Duration {
	if minutes > 0 {
		return time.Duration(minutes) * time.Minute
	}
	return 0
}

// resolveDefaultAlias resolves the default model alias from -m override or
// config top-level Model. Accepts: alias name, bare model name, or
// provider/model ref. Returns "" to let the registry pick the first entry.
func resolveDefaultAlias(defs []llm.ModelDef, modelOverride, configModel string) string {
	candidates := []string{modelOverride, configModel}
	for _, c := range candidates {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		// Exact alias match (case-insensitive).
		for _, d := range defs {
			if strings.EqualFold(d.Name, c) {
				return d.Name
			}
		}
		// Bare model name match.
		for _, d := range defs {
			if d.Model == c {
				return d.Name
			}
		}
		// provider/model ref match.
		if parts := strings.SplitN(c, "/", 2); len(parts) == 2 {
			for _, d := range defs {
				if strings.EqualFold(d.Provider, parts[0]) && d.Model == parts[1] {
					return d.Name
				}
			}
		}
	}
	return ""
}

func mustRegisterTool(registry *tools.Registry, tool models.Tool) {
	if err := registry.Register(tool); err != nil {
		panic(fmt.Sprintf("register tool %s: %v", tool.Name, err))
	}
}

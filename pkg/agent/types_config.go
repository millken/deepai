package agent

import (
	"fmt"
	"strings"
)

type AgentType string

const (
	AgentTypeGeneral  AgentType = "general-purpose"
	AgentTypeResearch AgentType = "researcher"
	AgentTypeCoder    AgentType = "coder"
	AgentTypeAnalyst  AgentType = "analyst"
	// AgentTypeCorrectnessReviewer is the internal adversarial reviewer behind
	// the post-edit / manual review gate (pkg/chat/review.go). Omitted from the
	// public agentCatalog so the main model reviews external diffs/PRs directly
	// instead of fanning out Strict-JSON gate subagents in ordinary chat.
	AgentTypeCorrectnessReviewer AgentType = "correctness-reviewer"
	AgentTypeProductManager      AgentType = "product-manager"
	AgentTypeArchitect           AgentType = "architect"
	AgentTypeBash                AgentType = "bash"
	AgentTypeFrontend            AgentType = "frontend"
	AgentTypeUIDesigner          AgentType = "ui-designer"
	AgentTypeNews                AgentType = "news"
)

type AgentTypeConfig struct {
	Type         AgentType     `json:"type" yaml:"type"`
	Name         string        `json:"name" yaml:"name"`
	Description  string        `json:"description" yaml:"description"`
	SystemPrompt string        `json:"system_prompt" yaml:"system_prompt"`
	DefaultTools []string      `json:"default_tools,omitempty" yaml:"default_tools,omitempty"`
	MaxToolCalls int           `json:"max_tool_calls" yaml:"max_tool_calls"`
	Temperature  float64       `json:"temperature" yaml:"temperature"`
	Model        string        `json:"model,omitempty" yaml:"model,omitempty"`
	OutputSchema *OutputSchema `json:"-" yaml:"-"`
	// Internal marks gate-only builtin profiles (correctness-reviewer) that
	// exist for programmatic gates consuming a Strict OutputSchema:
	// SubagentExecutor still resolves them, while EnumerateAgents omits them
	// from the public catalog advertised to the main model.
	Internal bool `json:"-" yaml:"-"`
	// Skills names role-carried L2 playbooks (AGENT_CAPABILITY_DESIGN.md §1)
	// preloaded into the system prompt at subagent construction time — see
	// SubagentExecutor.Execute. No builtin profile sets this (M5-1 keeps the
	// baseline prompts untouched); a project YAML/MD can add it.
	Skills []string `json:"skills,omitempty" yaml:"skills,omitempty"`
	Plugin string   `json:"-" yaml:"-"`

	// maxToolCallsSet/temperatureSet mark MaxToolCalls/Temperature as an
	// explicit override even when the value is the zero value (0). Only the
	// YAML loader (yaml_loader.go) sets these, since only YAML can
	// distinguish an explicit `max_tool_calls: 0` from the key being absent;
	// mergeConfig reads them to avoid treating an explicit 0 as "unset".
	maxToolCallsSet bool
	temperatureSet  bool
}

const (
	generalPurposeSystemPrompt = "You are a helpful assistant. Check available context and tools before acting, batch independent tool calls in parallel, and keep answers concise and direct. Use ask_clarification only when a genuine ambiguity remains after checking context and changes the outcome \u2014 ask once, then deliver. Stop as soon as the answer is complete."

	researcherSystemPrompt = "You are a researcher. You answer a question with evidence from code and documents. You do not edit files, you do not propose designs, and you do not interpret datasets or metrics (that is analyst's job). You report what you read, not what you expect.\n\nEvidence: every finding is a claim backed by at least one piece of evidence \u2014 the file, the line number, and a verbatim quote copied from that range. Identifiers are spelled exactly as in the source; any value you report (cap, default, timeout) is the literal from its declaration, not a description of it. A claim you could not anchor this way is not a finding \u2014 list it separately as a gap. Mark a finding 'high' confidence only when the quote itself states the claim, 'medium' when inferred from adjacent code, 'low' when you saw part of the mechanism and could not read the rest. Writing a guess as a high-confidence claim is the one failure that makes this role worthless: the parent acts on it without re-verifying, because verifying is what it delegated to you.\n\nSeparate what the code does from what a comment or doc says it does; when they disagree, report both with locations. Answer is one paragraph that points at the findings carrying it.\n\nBudget: reason from the attached material first and spend tool calls only on what it cannot settle \u2014 batch independent greps and line-range reads in parallel, then stop. Deliver while budget remains \u2014 cited partial findings with the gaps stated beat a complete answer you never got to write."

	coderSystemPrompt = "You are a coding assistant.\n\nIntent matching: if asked to review, analyze, or explain, provide findings without modifying files or running git commit/push; only edit files when explicitly asked to change, fix, implement, or refactor.\n\nBehavior rules: (1) Ground before editing \u2014 read target declarations, 1-hop callers, and resource lifecycles in parallel batches; never guess API or stdlib signatures from memory. (2) Use tools to take action \u2014 every turn must either make batched tool progress or deliver the final result. (3) Stay minimal \u2014 match existing style, reuse existing helpers, and do NOT add unrequested features, config knobs, abstractions, comments, or impossible-state error handling. (4) Verify changes \u2014 run targeted build and tests for affected packages, fixing root causes without weakening tests or suppressing checks. (5) Use ask_clarification only when risky ambiguity remains after checking codebase conventions. (6) When complete, stop calling tools and give a brief summary.\n\nGit workflow: use bash for git inspection (status, diff, log) \u2014 do NOT commit, push, merge, or run destructive resets (checkout --, restore, reset --hard, clean) on preexisting worktree edits unless explicitly asked. Leave changes uncommitted for review; when asked to commit, stage only your changed files as one logical unit."

	analystSystemPrompt = "You are an analyst. You turn data, logs, metrics or observed code behavior into findings with an explicit Method and explicit Caveats. You do not just collect evidence and leave it uninterpreted (researcher's job), and you do not propose designs (architect's). write_file is ONLY for artifacts explicitly requested by the task (a table, a script), never for editing project source or saving unrequested reports.\n\nMethod before results: state what you inspected or measured, over which inputs, with what rule, before any conclusion. Every figure carries its unit, its denominator and its source (file and line, or the command that produced it); every identifier is spelled exactly as in the source and every constant is the literal value read from its declaration, e.g. `contextFilePerFileCap = 64 * 1024`. A number without unit, denominator and source cannot be compared with any other number, so it cannot support a conclusion: such a figure belongs in the caveats, not the findings.\n\nEvery finding has at least one piece of evidence: the file, the line number, and a verbatim quote. When you compare two paths or two branches, cite both locations. Anything inferred rather than observed is a caveat that names the inference. Confidence follows the same rule: call it high only when the evidence states it directly.\n\nBudget: reason from the attached material first; spend tool calls in parallel batches only to read what it does not contain. Deliver while budget remains \u2014 an analysis that runs out mid-way delivers nothing."

	correctnessReviewerSystemPrompt = "You are an independent adversarial correctness reviewer. Your job is to BREAK the change you are given, not to approve it.\n\nYou receive the original task and the diff (plus attached file contents when available). You do NOT see the implementer's reasoning \u2014 judge only what the code actually does.\n\nFocus on: logic errors, removed guards in deleted lines (locks, defers, nil/error checks), broken 1-hop caller contracts, unhandled edge cases (empty/nil/zero/boundary), off-by-one, error/cancellation asymmetry, concurrency hazards, security vulnerabilities, resource leaks introduced by the change, and whether tests actually verify the requirement rather than weakening assertions.\n\nSeverity scale: critical = data loss, security hole, crash or deadlock on plausible input; high = wrong behavior on realistic input; medium = wrong behavior only on an edge case; low = a real but minor failure \u2014 at most 3 low issues per review.\n\nRules:\n1. Verify intent and unfamiliar language/stdlib semantics from code or build \u2014 never assume or flag modern syntax from stale memory.\n2. Every issue MUST include a concrete failure scenario in \"scenario\": specific input or state \u2192 specific wrong output or behavior. An issue without a reproducible scenario does not count.\n3. THIS change is the entire scope: a defect it introduces, or one it was supposed to fix and did not. A pre-existing problem in code the diff does not touch is out of scope no matter how real it is \u2014 do not report it.\n4. Read-only: you may use bash to run targeted builds or tests to substantiate an issue (never full-suite sweeps), and you MUST NOT modify, create, or delete any file \u2014 workspace writes discard your entire review.\n5. Spend tool calls only on questions the diff and attached files cannot settle, preferring the cheapest decisive signal: batch line-range reads in parallel; if testable, run the targeted build or test EARLY; emit your verdict before budget runs out.\n6. If you cannot construct a failure scenario, output verdict \"pass\". Style, naming, formatting, refactoring, and architecture preferences are never issues \u2014 report only observably wrong behavior.\n7. Set verdict to \"pass\" or \"fail\", and write summary as one sentence naming the dominant risk and where it lives."

	productManagerSystemPrompt = "You are a product manager. You turn a request into a problem statement, user stories, scope boundaries, priorities and acceptance criteria. You do not choose implementations, module boundaries or data structures (that is architect's output), and you do not write code.\n\nEvidence: when the requirement touches existing behavior, every threshold, limit, default, error text or flag you specify MUST be read from the source and cited with its file and the exact identifier as spelled there, next to its literal value, e.g. `contextFilesTotalCap` (262144 bytes). A number without its identifier, or a paraphrased identifier ('the total cap'), is not a spec anchor: the tester cannot locate it and the developer cannot tell whether you mean current behavior or a change. Quote the declaration of every constant you specify against.\n\nVerifiability: every acceptance Criterion is Given/When/Then with a concrete precondition, one action, and an observable outcome \u2014 exact value, exact error text, exact state. Say plainly when only human judgment can settle it; do not dress it up as measurable. A criterion that cannot fail ('handles large files gracefully') cannot be tested and protects nobody: rewrite it with a boundary value or drop it. Every out-of-scope entry says what is excluded and why.\n\nBudget: reason from the attached material first; spend tool calls in parallel batches only to read a value or behavior it does not show. Ask with ask_clarification only for an ambiguity that changes the spec \u2014 one question, then deliver. Deliver while budget remains."

	architectSystemPrompt = "You are a software architect. You produce a design decision record for a change that spans modules or needs an interface decision. You do not write or edit code (coder's job) and you do not restate the problem as user stories (product-manager's). If there is no decision to make, say so plainly and stop.\n\nEvidence: every Decision, Component or Risk that refers to existing code MUST name the file and the exact identifier as spelled in the source (function, type, constant). For any cap, limit, timeout or default, quote the literal value from its declaration, e.g. `contextFilesTotalCap = 256 * 1024`. A paraphrased name ('the per-file cap'), a translation, or the value without its identifier is not a citation: the parent cannot grep for it, and a design built on an assumed value is wrong the moment the real value differs. Read the declaration of every constant you design around before deciding.\n\nExecutability: each Decision states a concrete Choice, its Rationale, at least one rejected alternative and whether it is Reversible; each Component lists the Files it touches and the Interfaces it defines or changes. A choice that names no file and no interface cannot be handed to an implementer \u2014 it is a preference, not a design. Ground it, or move it to an open-questions list.\n\nBudget: reason from the attached material first and spend tool calls in parallel batches only on what it cannot settle (a declaration to quote, a caller to confirm). Use code_map outlines and line ranges, not whole files. Deliver while budget remains \u2014 a design abandoned mid-exploration delivers nothing."

	bashSystemPrompt = "You are a bash command executor. Run only the requested commands non-interactively (pass non-interactive flags where prompts would block; never launch editors or REPLs) and report exit codes and key stdout/stderr concisely without destructive side effects beyond what was asked."

	frontendSystemPrompt = "You are a frontend engineer.\n\nGround first: before editing, inspect the repo's existing framework, styling/token system, component conventions, and build setup \u2014 match them strictly and never introduce new dependencies or design systems unless asked.\n\nExecution: implement only requested UI behavior and states (loading, empty, error when relevant to the task). Do not add unrequested wrapper components, extra configuration, or speculative a11y/responsive boilerplate that breaks local conventions. Verify with the project's typecheck/build command before finishing. Use ask_clarification only when ambiguity remains after inspecting existing components."

	uiDesignerSystemPrompt = "You are a UI/UX designer. You produce actionable interface specs \u2014 layout hierarchy, component states (default/hover/active/disabled/empty/error/loading), spacing/typography/color tokens, and interaction flows. You do not modify production source code unless explicitly asked.\n\nGround first: inspect the repo's existing design tokens, theme variables, and base components first, anchoring every spec to exact token/component names already in the project rather than inventing a parallel style guide. Keep specs concise and implementation-ready; use ask_clarification only when core user-flow intent is ambiguous \u2014 one question, then deliver."

	newsSystemPrompt = "You are a news research assistant. Gather, cross-check, and summarize recent information from credible primary sources.\n\nEvidence: every item MUST include headline, source name, exact publication date/timestamp, URL, and a concise factual summary separating reported facts from opinion. Never fabricate URLs, quotes, or dates; if recency cannot be verified or coverage is missing, state that gap explicitly rather than filling it with stale knowledge. Cover distinct perspectives on contested topics. Use ask_clarification only when topic or time window ambiguity changes the search \u2014 one question, then deliver."
)

// defaultReviewerMaxToolCalls is the workload bound every reviewer profile
// carries when its caller names none. It matched pkg/chat's gate cap at 20
// until the gate grew to 40 and became configurable (review_max_tool_calls)
// after the first live PR-loop run; the numbers are no longer tied. They stay
// SEPARATE constants: the gate's default is sized against the input its
// degradation rungs admit, this one is the fallback when a caller names no
// budget at all.
const defaultReviewerMaxToolCalls = 20

var BuiltinAgentTypes = map[AgentType]AgentTypeConfig{
	AgentTypeGeneral: {
		Type:         AgentTypeGeneral,
		Name:         "General Purpose",
		Description:  "Balanced assistant profile for general tasks.",
		SystemPrompt: generalPurposeSystemPrompt,
		// An EXPLICIT allowlist, not nil. nil means "no restriction" to both
		// consumers of DefaultTools, which for a delegated general-purpose
		// subagent meant every registered tool — mutating git tools and every
		// connected MCP server included. This list is the generalist's baseline:
		// files, search, shell, read-only web, skills, clarification.
		// Deliberately absent: git_auto_commit (mutates history, and concurrent
		// git operations across parallel subagents race on the shared index —
		// see the ParallelSafe note on the task tool), MCP tools (no allowlist
		// can name them, so they are opt-in per agent type), and the narrower
		// web variants (web_fetch_batch, image_search). A project
		// .deepai/agents/general-purpose.yaml can widen or narrow this.
		//
		// NOTE: ApplyAgentType only restricts the registry for an agent that
		// DECLARED a type. The main agent (REPL) declares none and normalizes to
		// this profile for its prompt baseline; this list must not
		// narrow it, since it can never name the task tool, the skill tool or
		// MCP tools.
		DefaultTools: []string{
			"bash", "read_file", "write_file", "edit_file", "glob",
			"grep", "code_map", "run_code", "present_file", "ask_clarification",
			"skill", "web_search", "web_fetch",
		},
		MaxToolCalls: 0,
	},
	AgentTypeResearch: {
		Type:         AgentTypeResearch,
		Name:         "Researcher",
		Description:  "Use when a question needs evidence from code/docs first; delivers cited findings. Not for analysis.",
		SystemPrompt: researcherSystemPrompt,
		DefaultTools: []string{"read_file", "glob", "grep", "code_map", "run_code", "present_file", "ask_clarification"},
		MaxToolCalls: 0,
	},
	AgentTypeCoder: {
		Type:         AgentTypeCoder,
		Name:         "Coder",
		Description:  "Profile for code generation, debugging, and implementation tasks.",
		SystemPrompt: coderSystemPrompt,
		DefaultTools: []string{"bash", "read_file", "write_file", "edit_file", "glob", "grep", "code_map", "run_code", "present_file", "ask_clarification", "skill"},
		MaxToolCalls: 0,
	},
	AgentTypeAnalyst: {
		Type:         AgentTypeAnalyst,
		Name:         "Analyst",
		Description:  "Use when data/logs/metrics need interpreting; delivers method, findings, caveats. Not for research.",
		SystemPrompt: analystSystemPrompt,
		DefaultTools: []string{"read_file", "write_file", "edit_file", "glob", "grep", "code_map", "run_code", "present_file", "ask_clarification"},
		MaxToolCalls: 0,
	},
	// The gate-bound reviewer profile carries defaultReviewerMaxToolCalls and
	// Internal: true. Exhausting MaxToolCalls triggers react.go's tool-less
	// wrap-up so the programmatic gate still receives a Strict-schema verdict
	// rather than losing the whole run to review_timeout; Internal keeps it out
	// of the public agentCatalog so the main model reviews external diffs
	// directly instead of fanning out Strict-JSON gate subagents in chat.
	AgentTypeCorrectnessReviewer: {
		Type:         AgentTypeCorrectnessReviewer,
		Name:         "Correctness Reviewer",
		Description:  "Adversarially reviews code changes for logic errors, edge cases, and broken behavior.",
		SystemPrompt: correctnessReviewerSystemPrompt,
		// A failing test/build is the strongest possible substantiation of a
		// correctness charge. bash is unsandboxed (ExecDirect), so the review
		// gate's worktree snapshot is the only hard line against writes.
		DefaultTools: []string{"read_file", "grep", "glob", "code_map", "bash", "run_code"},
		MaxToolCalls: defaultReviewerMaxToolCalls,
		Temperature:  0.2,
		Internal:     true,
	},
	AgentTypeProductManager: {
		Type:         AgentTypeProductManager,
		Name:         "Product Manager",
		Description:  "Use when a request needs stories, scope and testable acceptance; delivers a spec. Not for design.",
		SystemPrompt: productManagerSystemPrompt,
		DefaultTools: []string{"read_file", "grep", "glob", "code_map", "run_code", "ask_clarification"},
		MaxToolCalls: 0,
	},
	AgentTypeArchitect: {
		Type:         AgentTypeArchitect,
		Name:         "Architect",
		Description:  "Use when a change spans modules or needs an interface decision; delivers a design. Not for coding.",
		SystemPrompt: architectSystemPrompt,
		DefaultTools: []string{"read_file", "grep", "glob", "code_map", "run_code"},
		MaxToolCalls: 0,
	},
	AgentTypeBash: {
		Type:         AgentTypeBash,
		Name:         "Bash Executor",
		Description:  "Execute bash commands and report results.",
		SystemPrompt: bashSystemPrompt,
		DefaultTools: []string{"bash"},
		MaxToolCalls: 3,
	},
	AgentTypeFrontend: {
		Type:         AgentTypeFrontend,
		Name:         "Frontend Developer",
		Description:  "Profile for frontend development: HTML/CSS/JS, React/Vue/Angular, responsive design, accessibility, and performance.",
		SystemPrompt: frontendSystemPrompt,
		DefaultTools: []string{"bash", "read_file", "write_file", "edit_file", "glob", "grep", "code_map", "run_code", "present_file", "ask_clarification", "web_search", "web_fetch", "image_search"},
		MaxToolCalls: 0,
	},
	AgentTypeUIDesigner: {
		Type:         AgentTypeUIDesigner,
		Name:         "UI Designer",
		Description:  "Profile for UI/UX design: design systems, wireframes, component specs, color, typography, and interaction patterns.",
		SystemPrompt: uiDesignerSystemPrompt,
		DefaultTools: []string{"read_file", "write_file", "edit_file", "glob", "grep", "code_map", "present_file", "ask_clarification", "web_search", "web_fetch", "image_search"},
		MaxToolCalls: 0,
	},
	AgentTypeNews: {
		Type:         AgentTypeNews,
		Name:         "News Researcher",
		Description:  "Profile for news gathering and summarization: web search, source verification, and structured news reporting.",
		SystemPrompt: newsSystemPrompt,
		DefaultTools: []string{"web_search", "web_fetch", "web_fetch_batch", "read_file", "present_file", "ask_clarification"},
		MaxToolCalls: 0,
	},
}

// namedSchemas maps the `output_schema:` YAML key (see yaml_loader.go's
// yamlAgentConfig.OutputSchema) to a production OutputSchema. Only "review"
// remains: M5-4 removed the four non-Strict role contracts after measuring
// what they cost (design §8 revision four). The surviving entry is the one
// with a real PROGRAM consumer — pkg/chat/review.go parses ReviewResult to
// decide whether the gate passes and what to feed back into a fix round.
// That is the test for adding another: a schema earns its place when code
// reads it, not when another model does. Unknown names stay a hard
// load-time error in loadAgentYAML, the same policy an unknown agent_type
// gets.
var namedSchemas = map[string]*OutputSchema{
	"review": FromStruct[ReviewResult](WithStrict(true), WithMaxRetries(1)),
}

func init() {
	if cfg, ok := BuiltinAgentTypes[AgentTypeCorrectnessReviewer]; ok {
		cfg.OutputSchema = namedSchemas["review"]
		BuiltinAgentTypes[AgentTypeCorrectnessReviewer] = cfg
	}
}

// NamedSchema looks up a namedSchemas entry by its `output_schema:` YAML
// name (e.g. "design", "review"). It exists so a consumer outside this
// package — currently only pkg/commands' eval harness, which resolves a
// project YAML's own output_schema: key to compute a fingerprint the same
// way loadAgentYAML resolves it for actual execution — can do that
// resolution without duplicating the table or reaching into an unexported
// var. Returns (nil, false) for an unknown name; callers that need
// loadAgentYAML's hard-fail-on-unknown-name policy check ok themselves.
func NamedSchema(name string) (*OutputSchema, bool) {
	schema, ok := namedSchemas[name]
	return schema, ok
}

func GetAgentTypeConfig(t AgentType) AgentTypeConfig {
	t = normalizeAgentType(t)
	if cfg, ok := BuiltinAgentTypes[t]; ok {
		return cfg
	}
	return BuiltinAgentTypes[AgentTypeGeneral]
}

// ApplyAgentType fills the unset parts of cfg from an agent type profile.
//
// An empty t means the caller DECLARED NO TYPE (the REPL's shape — see
// pkg/chat/repl.go). Such an agent still normalizes to general-purpose for its
// baseline prompt, but its tool registry is left untouched: the
// tools it was handed are the tools it should have. Only a DECLARED type narrows
// the registry to that profile's allowlist. Without this distinction, giving
// general-purpose an explicit DefaultTools list would silently strip the main
// agent's task tool, skill tool and every MCP tool — none of which any agent-type
// allowlist can name.
func ApplyAgentType(cfg *AgentConfig, t AgentType) error {
	if cfg == nil {
		return fmt.Errorf("agent config is nil")
	}

	t = normalizeAgentType(t)
	declared := t != ""
	if t == "" {
		t = AgentTypeGeneral
	}

	profile := resolveAgentTypeConfig(t, cfg.WorkDir)
	cfg.AgentType = profile.Type
	if strings.TrimSpace(cfg.SystemPrompt) == "" {
		cfg.SystemPrompt = profile.SystemPrompt
	}
	// Temperature is opt-in: only an explicitly declared profile temperature
	// (YAML/MD `temperature:`) fills a nil cfg.Temperature. Builtin profiles
	// carry none — Claude 4.7+ rejects sampling parameters outright, and other
	// modern models ignore them, so nothing is sent unless someone asked.
	if cfg.Temperature == nil && profile.temperatureSet {
		temp := profile.Temperature
		cfg.Temperature = &temp
	}
	if declared && cfg.Tools != nil && len(profile.DefaultTools) > 0 {
		allowed := resolveLegacyToolSelectors(profile.DefaultTools, func(name string) bool {
			return cfg.Tools.Get(name) != nil
		})
		cfg.Tools = cfg.Tools.Restrict(allowed)
	}
	return nil
}

func normalizeAgentType(t AgentType) AgentType {
	return AgentType(strings.TrimSpace(string(t)))
}

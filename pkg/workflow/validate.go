package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/stdlib"
	"github.com/millken/deepai/pkg/models"
)

// ValidateOptions configures static full-pipeline validation of a .dwf.js script.
type ValidateOptions struct {
	WorkDir         string
	PluginAgentDirs []string
	AvailableTools  []models.Tool
	Filename        string
	ScriptPath      string
	Typecheck       bool
	TSCPath         string
	// ValidateAgent checks defineAgent specs; nil skips defineAgent validation.
	ValidateAgent func(agentType string, toolSelectors []string, workDir string, pluginAgentDirs []string, availableTools []models.Tool) error
}

// ValidationReport summarizes the static declarations discovered in a workflow.
type ValidationReport struct {
	Header        Header   `json:"header"`
	Schemas       []string `json:"schemas"`
	Agents        []string `json:"agents"`
	Boards        []string `json:"boards"`
	TypecheckNote string   `json:"typecheckNote,omitempty"`
	Errors        []string `json:"errors,omitempty"`
}

// ValidateFile reads and statically validates a .dwf.js workflow file without
// executing workflow(fn) or performing any I/O.
func ValidateFile(path string, opts ValidateOptions) (ValidationReport, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return ValidationReport{}, fmt.Errorf("read workflow %q: %w", path, err)
	}
	if strings.TrimSpace(opts.Filename) == "" {
		opts.Filename = filepath.Base(path)
	}
	if strings.TrimSpace(opts.ScriptPath) == "" {
		opts.ScriptPath = path
	}
	return ValidateSource(string(data), opts)
}

// ValidateSource validates header YAML, argument defaults/enums, and evaluates
// the script's top-level declaration block in a zero-I/O validation QuickJS VM
// to verify every defineSchema, defineAgent, artifact.board, and single
// workflow(fn) registration.
func ValidateSource(source string, opts ValidateOptions) (ValidationReport, error) {
	var rep ValidationReport

	header, err := ParseHeader(source)
	if err != nil {
		rep.Errors = append(rep.Errors, err.Error())
		return rep, err
	}
	rep.Header = header

	// Resolve default args (using zero values for required args without defaults)
	// so top-level expressions referencing args.* evaluate cleanly.
	defaultArgs, err := resolveValidationArgs(header)
	if err != nil {
		rep.Errors = append(rep.Errors, err.Error())
		return rep, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rt := quickjs.New(quickjs.WithMemoryLimit(workflowMemoryLimit))
	defer rt.Close()

	if err := stdlib.Console(rt, io.Discard, io.Discard); err != nil {
		return rep, fmt.Errorf("validator console init: %w", err)
	}

	schemas := map[string]struct{}{}
	agents := map[string]struct{}{}
	boards := map[string]struct{}{}
	workflowCount := 0
	var errs []string

	_ = rt.Set("__wfValPhase", func(_ string) string {
		return "WorkflowPhaseError: phase() cannot be called during top-level declaration; move it inside workflow(async () => { ... })"
	})
	_ = rt.Set("__wfValLog", func(_ string) {})
	_ = rt.Set("__wfValDefineSchema", func(name, schemaJSON string) string {
		name = strings.TrimSpace(name)
		if name == "" {
			errMsg := "defineSchema: name is required"
			errs = append(errs, errMsg)
			return errMsg
		}
		if _, dup := schemas[name]; dup {
			errMsg := fmt.Sprintf("defineSchema: duplicate schema %q", name)
			errs = append(errs, errMsg)
			return errMsg
		}
		if err := validateJSONObjectSchema([]byte(schemaJSON)); err != nil {
			errMsg := fmt.Sprintf("defineSchema(%q): %v", name, err)
			errs = append(errs, errMsg)
			return errMsg
		}
		schemas[name] = struct{}{}
		rep.Schemas = append(rep.Schemas, name)
		return ""
	})
	_ = rt.Set("__wfValDefineAgent", func(payloadJSON string) string {
		var p defineAgentPayload
		if err := decodeStrictJSON(payloadJSON, &p); err != nil {
			errMsg := fmt.Sprintf("defineAgent: invalid spec: %v", err)
			errs = append(errs, errMsg)
			return errMsg
		}
		p.Name = strings.TrimSpace(p.Name)
		if p.Name == "" {
			errMsg := "defineAgent: name is required"
			errs = append(errs, errMsg)
			return errMsg
		}
		if _, dup := agents[p.Name]; dup {
			errMsg := fmt.Sprintf("defineAgent: duplicate agent %q", p.Name)
			errs = append(errs, errMsg)
			return errMsg
		}
		if opts.ValidateAgent != nil {
			if err := opts.ValidateAgent(p.Type, p.Tools, opts.WorkDir, opts.PluginAgentDirs, opts.AvailableTools); err != nil {
				errMsg := fmt.Sprintf("defineAgent(%q): %v", p.Name, err)
				errs = append(errs, errMsg)
				return errMsg
			}
		}
		agents[p.Name] = struct{}{}
		rep.Agents = append(rep.Agents, p.Name)
		return ""
	})
	_ = rt.Set("__wfValDefineBoard", func(payloadJSON string) string {
		var p boardPayload
		if err := decodeStrictJSON(payloadJSON, &p); err != nil {
			errMsg := fmt.Sprintf("artifact.board: invalid spec: %v", err)
			errs = append(errs, errMsg)
			return errMsg
		}
		p.ID = strings.TrimSpace(p.ID)
		if p.ID == "" {
			errMsg := "artifact.board: id is required"
			errs = append(errs, errMsg)
			return errMsg
		}
		if _, dup := boards[p.ID]; dup {
			errMsg := fmt.Sprintf("artifact.board: duplicate board %q", p.ID)
			errs = append(errs, errMsg)
			return errMsg
		}
		if strings.TrimSpace(p.Key) == "" {
			errMsg := fmt.Sprintf("artifact.board(%q): key field is required", p.ID)
			errs = append(errs, errMsg)
			return errMsg
		}
		boards[p.ID] = struct{}{}
		rep.Boards = append(rep.Boards, p.ID)
		return ""
	})
	_ = rt.Set("__wfValRegisterWorkflow", func() string {
		workflowCount++
		if workflowCount > 1 {
			errMsg := "WorkflowPhaseError: workflow(fn) may only be called once per script"
			errs = append(errs, errMsg)
			return errMsg
		}
		return ""
	})

	if _, err := rt.EvalFileContext(ctx, "workflow_validate_prelude.js", validatePrelude); err != nil {
		rep.Errors = append(rep.Errors, err.Error())
		return rep, err
	}

	argsJSON, _ := json.Marshal(defaultArgs)
	runMetaJSON, _ := json.Marshal(map[string]any{
		"id":        "validate",
		"shortId":   "val000",
		"name":      header.Name,
		"workDir":   opts.WorkDir,
		"outDir":    filepath.Join(DefaultRunsDir(opts.WorkDir), "validate"),
		"startedAt": time.Now().UTC().Format(time.RFC3339),
	})
	initGlobals := fmt.Sprintf(
		"globalThis.args = Object.freeze(%s);\nglobalThis.run = Object.freeze(%s);\n0\n",
		string(argsJSON),
		string(runMetaJSON),
	)
	if _, err := rt.EvalFileContext(ctx, "workflow_validate_globals.js", initGlobals); err != nil {
		rep.Errors = append(rep.Errors, err.Error())
		return rep, err
	}

	filename := strings.TrimSpace(opts.Filename)
	if filename == "" {
		filename = "workflow.dwf.js"
	}
	evalFailed := false
	if _, err := rt.EvalFileContext(ctx, filename, source); err != nil {
		msg := err.Error()
		if jsErr, ok := err.(*quickjs.Error); ok {
			msg = jsErr.Stack()
		}
		errs = append(errs, msg)
		evalFailed = true
	}

	if workflowCount == 0 && !evalFailed {
		errs = append(errs, "WorkflowPhaseError: workflow(fn) was never registered")
	}

	if opts.Typecheck {
		note, tcErrs := runTypecheck(source, opts)
		if note != "" {
			rep.TypecheckNote = note
		}
		errs = append(errs, tcErrs...)
	}

	slices.Sort(rep.Schemas)
	slices.Sort(rep.Agents)
	slices.Sort(rep.Boards)
	rep.Errors = errs

	if len(errs) > 0 {
		return rep, fmt.Errorf("workflow validation failed:\n- %s", strings.Join(errs, "\n- "))
	}
	return rep, nil
}

func resolveValidationArgs(header Header) (map[string]any, error) {
	resolved := make(map[string]any, len(header.Args))
	for name, spec := range header.Args {
		typ := spec.Type
		if typ == "" {
			typ = "string"
		}
		if spec.Default != nil {
			v, err := coerceValue(name, typ, spec.Default)
			if err != nil {
				return nil, err
			}
			resolved[name] = v
			continue
		}
		switch typ {
		case "number":
			resolved[name] = float64(0)
		case "boolean":
			resolved[name] = false
		default:
			resolved[name] = ""
		}
	}
	return resolved, nil
}

func findTSC(explicitPath, workDir, scriptPath string) (string, bool) {
	if p := strings.TrimSpace(explicitPath); p != "" {
		if resolved, err := exec.LookPath(p); err == nil {
			return resolved, true
		}
		return "", false
	}
	var candidates []string
	if strings.TrimSpace(workDir) != "" {
		candidates = append(candidates, filepath.Join(workDir, "node_modules", ".bin", "tsc"))
	}
	if strings.TrimSpace(scriptPath) != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(scriptPath), "node_modules", ".bin", "tsc"))
	}
	for _, c := range candidates {
		if resolved, err := exec.LookPath(c); err == nil {
			return resolved, true
		}
	}
	if resolved, err := exec.LookPath("tsc"); err == nil {
		return resolved, true
	}
	return "", false
}

func runTypecheck(source string, opts ValidateOptions) (string, []string) {
	tscBin, ok := findTSC(opts.TSCPath, opts.WorkDir, opts.ScriptPath)
	if !ok {
		return "tsc not found in PATH or node_modules/.bin/tsc; typecheck skipped (未做类型检查)", nil
	}

	filename := strings.TrimSpace(opts.Filename)
	if filename == "" {
		filename = "workflow.dwf.js"
	}

	var dtsArg, scriptArg string
	var cleanup func()
	displayName := filename

	if strings.TrimSpace(opts.WorkDir) != "" {
		_, _ = EnsureDTS(opts.WorkDir)
	}

	if strings.TrimSpace(opts.ScriptPath) != "" {
		displayName = opts.ScriptPath
		candidateDTS := filepath.Join(filepath.Dir(opts.ScriptPath), "workflow.d.ts")
		if info, err := os.Stat(candidateDTS); err == nil && !info.IsDir() {
			dtsArg = candidateDTS
			scriptArg = opts.ScriptPath
		}
	}

	if scriptArg == "" {
		tmpDir, err := os.MkdirTemp("", "deepai-wf-tsc-*")
		if err != nil {
			return "", []string{fmt.Sprintf("typecheck setup failed: %v", err)}
		}
		cleanup = func() { _ = os.RemoveAll(tmpDir) }
		dtsArg = filepath.Join(tmpDir, "workflow.d.ts")
		if err := os.WriteFile(dtsArg, []byte(WorkflowDTS), 0o644); err != nil {
			cleanup()
			return "", []string{fmt.Sprintf("typecheck write workflow.d.ts failed: %v", err)}
		}
		base := filepath.Base(filename)
		if base == "" || base == "." || base == string(filepath.Separator) {
			base = "workflow.dwf.js"
		}
		scriptArg = filepath.Join(tmpDir, base)
		if err := os.WriteFile(scriptArg, []byte(source), 0o644); err != nil {
			cleanup()
			return "", []string{fmt.Sprintf("typecheck write script failed: %v", err)}
		}
	}
	if cleanup != nil {
		defer cleanup()
	}

	tcCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(tcCtx, tscBin,
		"--noEmit",
		"--allowJs",
		"--checkJs",
		"--target", "es2022",
		"--lib", "es2023",
		"--skipLibCheck",
		dtsArg,
		scriptArg,
	)
	if strings.TrimSpace(opts.WorkDir) != "" {
		cmd.Dir = opts.WorkDir
	}
	outBytes, err := cmd.CombinedOutput()
	if err == nil {
		return "", nil
	}
	if tcCtx.Err() != nil {
		return "", []string{fmt.Sprintf("typecheck timed out: %v", tcCtx.Err())}
	}

	out := string(outBytes)
	if cleanup != nil {
		out = strings.ReplaceAll(out, scriptArg, displayName)
		out = strings.ReplaceAll(out, filepath.ToSlash(scriptArg), displayName)
		out = strings.ReplaceAll(out, dtsArg, "workflow.d.ts")
		out = strings.ReplaceAll(out, filepath.ToSlash(dtsArg), "workflow.d.ts")
	}

	diags := parseTSCDiagnostics(out)
	if len(diags) == 0 {
		return "", []string{fmt.Sprintf("typecheck failed: %v", err)}
	}
	return "", diags
}

func parseTSCDiagnostics(raw string) []string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var diags []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			diags = append(diags, "typecheck: "+cur.String())
			cur.Reset()
		}
	}
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		isContinuation := strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")
		if isContinuation && cur.Len() > 0 {
			cur.WriteByte('\n')
			cur.WriteString(line)
			continue
		}
		flush()
		cur.WriteString(strings.TrimSpace(line))
	}
	flush()
	return diags
}

const validatePrelude = `
class WorkflowPhaseError extends Error {
  constructor(message) { super(message); this.name = "WorkflowPhaseError"; }
}
class GlobTruncatedError extends Error {
  constructor(message) { super(message); this.name = "GlobTruncatedError"; }
}
class ActorBusyError extends Error {
  constructor(message) { super(message); this.name = "ActorBusyError"; }
}
class SchemaValidationError extends Error {
  constructor(message, violations, finalText) {
    super(message);
    this.name = "SchemaValidationError";
    this.violations = violations || message;
    this.finalText = finalText || "";
  }
}
class TokenBudgetExceededError extends Error {
  constructor(message) { super(message); this.name = "TokenBudgetExceededError"; }
}
globalThis.WorkflowPhaseError = WorkflowPhaseError;
globalThis.GlobTruncatedError = GlobTruncatedError;
globalThis.ActorBusyError = ActorBusyError;
globalThis.SchemaValidationError = SchemaValidationError;
globalThis.TokenBudgetExceededError = TokenBudgetExceededError;

function __wfAssertKeys(apiName, opts, allowed) {
  if (opts === undefined || opts === null) return {};
  if (typeof opts !== "object" || Array.isArray(opts)) {
    throw new Error(apiName + ": options must be an object");
  }
  const keys = Object.keys(opts);
  for (let i = 0; i < keys.length; i++) {
    const k = keys[i];
    if (allowed.indexOf(k) === -1) {
      throw new Error(apiName + ": unknown option '" + k + "' (allowed: " + allowed.join(", ") + ")");
    }
  }
  return opts;
}

function __forbidTopLevel(apiName) {
  throw new WorkflowPhaseError(apiName + "() cannot be called during top-level declaration; move it inside workflow(async () => { ... })");
}

globalThis.phase = () => __forbidTopLevel("phase");
globalThis.log = (m) => __wfValLog(String(m));
globalThis.report = () => __forbidTopLevel("report");

globalThis.files = Object.freeze({
  glob: () => __forbidTopLevel("files.glob"),
  read: () => __forbidTopLevel("files.read"),
});

globalThis.git = Object.freeze({
  status: () => __forbidTopLevel("git.status"),
  worktreeAdd: () => __forbidTopLevel("git.worktreeAdd"),
  worktreeRemove: () => __forbidTopLevel("git.worktreeRemove"),
});

globalThis.world = Object.freeze({
  run: () => __forbidTopLevel("world.run"),
});

globalThis.defineSchema = (name, schemaObj) => {
  const errMsg = __wfValDefineSchema(String(name || ""), JSON.stringify(schemaObj));
  if (errMsg) throw new Error(errMsg);
  return Object.freeze({ __wfSchema: String(name) });
};

globalThis.defineAgent = (name, spec) => {
  const s = __wfAssertKeys("defineAgent", spec, ["type", "system", "tools", "confineWrites", "model", "effort", "maxToolCalls", "tokenBudget"]);
  const payload = {
    name: String(name || ""),
    type: s.type ? String(s.type) : "",
    system: s.system ? String(s.system) : "",
    tools: Array.isArray(s.tools) ? s.tools.map(String) : [],
    confineWrites: Boolean(s.confineWrites),
    model: s.model ? String(s.model) : "",
    effort: s.effort ? String(s.effort) : "",
    maxToolCalls: typeof s.maxToolCalls === "number" ? s.maxToolCalls : 0,
    tokenBudget: typeof s.tokenBudget === "number" ? s.tokenBudget : 0,
  };
  const errMsg = __wfValDefineAgent(JSON.stringify(payload));
  if (errMsg) throw new Error(errMsg);
  return Object.freeze({
    name: payload.name,
    spawn: () => __forbidTopLevel("Role.spawn"),
  });
};

globalThis.artifact = Object.freeze({
  board: (id, spec) => {
    const s = __wfAssertKeys("artifact.board", spec, ["title", "key", "status", "columns", "cardTitle", "detail"]);
    const errMsg = __wfValDefineBoard(JSON.stringify({
      id: String(id || ""),
      title: s.title ? String(s.title) : "",
      key: s.key ? String(s.key) : "",
      status: s.status ? String(s.status) : "",
      columns: Array.isArray(s.columns) ? s.columns : [],
      cardTitle: s.cardTitle ? String(s.cardTitle) : "",
      detail: s.detail ? String(s.detail) : "",
    }));
    if (errMsg) throw new Error(errMsg);
  },
  markdown: () => __forbidTopLevel("artifact.markdown"),
  json: () => __forbidTopLevel("artifact.json"),
});

globalThis.workflow = (fn) => {
  if (typeof fn !== "function") {
    throw new WorkflowPhaseError("workflow(fn) requires an async function argument");
  }
  const errMsg = __wfValRegisterWorkflow();
  if (errMsg) throw new WorkflowPhaseError(errMsg);
};
0
`

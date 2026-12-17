package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/stdlib"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/subagent"
)

const (
	workflowMemoryLimit = 256 << 20 // 256 MiB
	defaultMaxLogBytes  = 1 << 20   // 1 MiB
	settledChBuffer     = 64
)

// RunnerConfig configures a workflow Runner.
type RunnerConfig struct {
	WorkDir             string
	RunsDir             string
	Executor            subagent.Executor
	MaxAgentConcurrency int
	MaxWorldConcurrency int
	MaxTokensBudget     int64
	Timeout             time.Duration
	MaxLogBytes         int
	OnEvent             func(Event)
	OnSubagentEvent     func(subagent.TaskEvent)
}

// RunOptions holds the per-run script and arguments.
type RunOptions struct {
	Name     string
	Filename string
	Script   string
	RawArgs  map[string]string
	DryRun   bool
}

// RunResult is the final output of a workflow execution.
type RunResult struct {
	Summary RunSummary
	Value   any
	Logs    string
	Err     error
}

// Runner executes scripted .dwf.js workflows inside an isolated QuickJS VM.
type Runner struct {
	cfg RunnerConfig
}

// NewRunner creates a workflow Runner.
func NewRunner(cfg RunnerConfig) *Runner {
	return &Runner{cfg: cfg}
}

type cappedWriter struct {
	mu    sync.Mutex
	buf   strings.Builder
	limit int
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.limit <= 0 || w.buf.Len() >= w.limit {
		return len(p), nil
	}
	if w.buf.Len()+len(p) > w.limit {
		w.buf.WriteString(models.TruncateBytes(string(p), w.limit-w.buf.Len()))
		w.limit = 0
		w.buf.WriteString("\n[log truncated]")
		return len(p), nil
	}
	w.buf.WriteString(string(p))
	return len(p), nil
}

func (w *cappedWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

type settledItem struct {
	id        int
	ok        bool
	valueJSON string
}

type vmResult struct {
	outcome Outcome
	value   any
	errText string
}

// Run parses the workflow header, validates arguments, executes the two-phase
// script inside a single-goroutine QuickJS event loop, guarantees strict
// worker teardown before closing RunStore, and returns the RunResult.
func (r *Runner) Run(parentCtx context.Context, opts RunOptions) (RunResult, error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if strings.TrimSpace(r.cfg.WorkDir) == "" {
		return RunResult{}, fmt.Errorf("workflow RunnerConfig.WorkDir is required")
	}

	header, err := ParseHeader(opts.Script)
	if err != nil {
		return RunResult{}, err
	}
	resolvedArgs, err := ResolveArgs(header, opts.RawArgs, opts.DryRun)
	if err != nil {
		return RunResult{}, err
	}

	name := strings.TrimSpace(opts.Name)
	if name == "" {
		name = strings.TrimSpace(header.Name)
	}
	if name == "" {
		name = "workflow"
	}
	filename := strings.TrimSpace(opts.Filename)
	if filename == "" {
		filename = name + ".dwf.js"
	}

	runsDir := strings.TrimSpace(r.cfg.RunsDir)
	if runsDir == "" {
		runsDir = DefaultRunsDir(r.cfg.WorkDir)
	}
	store, err := newRunStore(runsDir, name, r.cfg.WorkDir, r.cfg.OnEvent)
	if err != nil {
		return RunResult{}, err
	}

	maxLogBytes := r.cfg.MaxLogBytes
	if maxLogBytes <= 0 {
		maxLogBytes = defaultMaxLogBytes
	}
	logs := &cappedWriter{limit: maxLogBytes}

	host, err := newWorkflowHost(r.cfg, store, logs)
	if err != nil {
		_, _ = store.Finish(OutcomeError, err.Error())
		return RunResult{}, err
	}

	runCtx := parentCtx
	var timeoutCancel context.CancelFunc
	if r.cfg.Timeout > 0 {
		runCtx, timeoutCancel = context.WithTimeout(parentCtx, r.cfg.Timeout)
		defer timeoutCancel()
	}
	vmCtx, vmCancel := context.WithCancel(runCtx)
	var workersWG sync.WaitGroup

	vmOut := driveWorkflowVM(parentCtx, vmCtx, &workersWG, host, filename, opts.Script, resolvedArgs, name, logs)

	// Strict teardown order:
	// 1. Cancel vmCtx so all in-flight workers and subprocesses terminate.
	// 2. Wait for every worker goroutine to exit cleanly.
	// 3. Flush & close events.jsonl and persist summary.json.
	vmCancel()
	workersWG.Wait()

	summary, finishErr := store.Finish(vmOut.outcome, vmOut.errText)
	var runErr error
	if vmOut.outcome != OutcomeOK {
		if vmOut.errText != "" {
			runErr = errors.New(vmOut.errText)
		} else {
			runErr = fmt.Errorf("workflow terminated with outcome %s", vmOut.outcome)
		}
	} else if finishErr != nil {
		runErr = finishErr
	}
	return RunResult{
		Summary: summary,
		Value:   vmOut.value,
		Logs:    logs.String(),
		Err:     runErr,
	}, runErr
}

const workflowPrelude = `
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

let __wfStage = "declare";
let __wfBodyFn = null;
globalThis.__wfDone = null;
const __wfWaiters = Object.create(null);

function __wfRequireDeclare(apiName) {
  if (__wfStage !== "declare") {
    throw new WorkflowPhaseError(apiName + "() must be called at top level before workflow(fn) executes");
  }
}

function __wfRequireExecute(apiName) {
  if (__wfStage !== "execute") {
    throw new WorkflowPhaseError(apiName + "() cannot be called during top-level declaration; move it inside workflow(async () => { ... })");
  }
}

function __wfAsync(op, payload) {
  __wfRequireExecute(op);
  return new Promise((resolve, reject) => {
    const id = __wfHostAsync(op, JSON.stringify(payload || {}));
    __wfWaiters[id] = { resolve, reject };
  });
}

globalThis.__wfSettle = (id, valueJSON, ok) => {
  const w = __wfWaiters[id];
  if (!w) return;
  delete __wfWaiters[id];
  const parsed = valueJSON ? JSON.parse(valueJSON) : null;
  if (ok) {
    w.resolve(parsed);
    return;
  }
  const msg = (parsed && parsed.message) ? parsed.message : String(parsed || "host error");
  const typ = parsed && parsed.type;
  let err;
  switch (typ) {
    case "GlobTruncatedError":
      err = new GlobTruncatedError(msg);
      break;
    case "ActorBusyError":
      err = new ActorBusyError(msg);
      break;
    case "SchemaValidationError":
      err = new SchemaValidationError(msg, parsed.violations, parsed.finalText);
      break;
    case "TokenBudgetExceededError":
      err = new TokenBudgetExceededError(msg);
      break;
    case "WorkflowPhaseError":
      err = new WorkflowPhaseError(msg);
      break;
    default:
      err = new Error(msg);
      break;
  }
  w.reject(err);
};

globalThis.phase = (name) => {
  __wfRequireExecute("phase");
  __wfHostPhase(String(name || ""));
};

globalThis.log = (message) => {
  __wfHostLog(typeof message === "string" ? message : JSON.stringify(message));
};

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

globalThis.files = Object.freeze({
  glob: (pattern, opts) => {
    const o = __wfAssertKeys("files.glob", opts, ["root", "includeHidden", "maxResults"]);
    return __wfAsync("files.glob", {
      pattern: String(pattern || ""),
      root: o.root ? String(o.root) : "",
      includeHidden: Boolean(o.includeHidden),
      maxResults: typeof o.maxResults === "number" ? o.maxResults : 0,
    });
  },
  read: (path, opts) => {
    const o = __wfAssertKeys("files.read", opts, ["startLine", "endLine"]);
    return __wfAsync("files.read", {
      path: String(path || ""),
      startLine: typeof o.startLine === "number" ? o.startLine : 0,
      endLine: typeof o.endLine === "number" ? o.endLine : 0,
    });
  },
});

globalThis.git = Object.freeze({
  status: (opts) => {
    const o = __wfAssertKeys("git.status", opts, ["cwd"]);
    return __wfAsync("git.status", { cwd: o.cwd ? String(o.cwd) : "" });
  },
  worktreeAdd: (relPath, opts) => {
    const o = __wfAssertKeys("git.worktreeAdd", opts, ["branch", "base", "reuse"]);
    return __wfAsync("git.worktreeAdd", {
      relPath: String(relPath || ""),
      branch: String(o.branch || ""),
      base: o.base ? String(o.base) : "HEAD",
      reuse: Boolean(o.reuse),
    });
  },
  worktreeRemove: (relPath, opts) => {
    const o = __wfAssertKeys("git.worktreeRemove", opts, ["force"]);
    return __wfAsync("git.worktreeRemove", {
      relPath: String(relPath || ""),
      force: Boolean(o.force),
    });
  },
});

globalThis.world = Object.freeze({
  run: (cmd, argv, opts) => {
    const o = __wfAssertKeys("world.run", opts, ["cwd", "env", "mutex", "timeoutMs", "tail"]);
    return __wfAsync("world.run", {
      cmd: String(cmd || ""),
      argv: Array.isArray(argv) ? argv.map(String) : [],
      cwd: o.cwd ? String(o.cwd) : "",
      env: o.env || null,
      mutex: o.mutex ? String(o.mutex) : "",
      timeoutMs: typeof o.timeoutMs === "number" ? o.timeoutMs : 0,
      tail: typeof o.tail === "number" ? o.tail : 0,
    });
  },
});

globalThis.defineSchema = (name, schemaObj) => {
  __wfRequireDeclare("defineSchema");
  const errMsg = __wfHostDefineSchema(String(name || ""), JSON.stringify(schemaObj));
  if (errMsg) throw new Error(errMsg);
  return Object.freeze({ __wfSchema: String(name) });
};

globalThis.defineAgent = (name, spec) => {
  __wfRequireDeclare("defineAgent");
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
  const errMsg = __wfHostDefineAgent(JSON.stringify(payload));
  if (errMsg) throw new Error(errMsg);

  return Object.freeze({
    name: payload.name,
    spawn: (label, runtimeOpts) => {
      __wfRequireExecute("Role.spawn");
      const ro = __wfAssertKeys("Role.spawn", runtimeOpts, ["cwd", "maxToolCalls", "tokenBudget"]);
      const resJSON = __wfHostSpawn(JSON.stringify({
        role: payload.name,
        label: label ? String(label) : "",
        cwd: ro.cwd ? String(ro.cwd) : "",
        maxToolCalls: typeof ro.maxToolCalls === "number" ? ro.maxToolCalls : null,
        tokenBudget: typeof ro.tokenBudget === "number" ? ro.tokenBudget : null,
      }));
      const res = JSON.parse(resJSON);
      if (res.error) throw new Error(res.error);
      const actorId = res.id;
      return Object.freeze({
        id: actorId,
        label: label ? String(label) : payload.name,
        ask: (prompt, askOpts) => {
          const ao = __wfAssertKeys("actor.ask", askOpts, ["schema", "contextFiles", "timeoutMs"]);
          let schemaName = "";
          if (ao.schema !== undefined && ao.schema !== null) {
            if (typeof ao.schema === "object" && typeof ao.schema.__wfSchema === "string") {
              schemaName = ao.schema.__wfSchema;
            } else {
              throw new Error("actor.ask: schema option must be a handle returned by defineSchema()");
            }
          }
          return __wfAsync("actor.ask", {
            actorId,
            prompt: String(prompt || ""),
            schemaName,
            contextFiles: Array.isArray(ao.contextFiles) ? ao.contextFiles.map(String) : [],
            timeoutMs: typeof ao.timeoutMs === "number" ? ao.timeoutMs : 0,
          });
        },
      });
    },
  });
};

globalThis.artifact = Object.freeze({
  board: (id, spec) => {
    __wfRequireDeclare("artifact.board");
    const s = __wfAssertKeys("artifact.board", spec, ["title", "key", "status", "columns", "cardTitle", "detail"]);
    const errMsg = __wfHostDefineBoard(JSON.stringify({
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
  markdown: (id, content, opts) => {
    const o = __wfAssertKeys("artifact.markdown", opts, ["title", "description", "primary"]);
    return __wfAsync("artifact.markdown", {
      id: String(id || ""),
      content: String(content || ""),
      title: o.title ? String(o.title) : "",
      description: o.description ? String(o.description) : "",
      primary: Boolean(o.primary),
    });
  },
  json: (id, value) => {
    return __wfAsync("artifact.json", {
      id: String(id || ""),
      value: value === undefined ? null : value,
    });
  },
});

globalThis.report = (item, boardId) => {
  __wfRequireExecute("report");
  const errMsg = __wfHostReport(JSON.stringify(item), boardId ? String(boardId) : "");
  if (errMsg) throw new Error(errMsg);
};

globalThis.workflow = (fn) => {
  __wfRequireDeclare("workflow");
  if (typeof fn !== "function") {
    throw new WorkflowPhaseError("workflow(fn) requires an async function argument");
  }
  if (__wfBodyFn !== null) {
    throw new WorkflowPhaseError("workflow(fn) may only be called once per script");
  }
  __wfBodyFn = fn;
};

globalThis.__wfStart = () => {
  if (__wfBodyFn === null) {
    globalThis.__wfDone = JSON.stringify({ ok: false, error: "WorkflowPhaseError: workflow(fn) was never registered" });
    return;
  }
  __wfStage = "execute";
  Promise.resolve().then(() => __wfBodyFn()).then(
    (value) => {
      try {
        globalThis.__wfDone = JSON.stringify({ ok: true, value: value === undefined ? null : value });
      } catch (e) {
        globalThis.__wfDone = JSON.stringify({ ok: false, error: "unserializable workflow return value: " + String(e) });
      }
    },
    (e) => {
      try {
        let msg;
        if (e && e.name) {
          const head = e.name + ": " + (e.message || "");
          const stack = typeof e.stack === "string" ? e.stack : "";
          msg = stack.startsWith(head) ? stack : (stack ? head + "\n" + stack : head);
        } else {
          msg = String(e);
        }
        globalThis.__wfDone = JSON.stringify({ ok: false, error: msg });
      } catch (_) {
        globalThis.__wfDone = '{"ok":false,"error":"unserializable workflow error"}';
      }
    }
  );
};
0
`

func driveWorkflowVM(
	parentCtx context.Context,
	vmCtx context.Context,
	workersWG *sync.WaitGroup,
	host *workflowHost,
	filename string,
	script string,
	resolvedArgs map[string]any,
	name string,
	logs *cappedWriter,
) vmResult {
	rt := quickjs.New(quickjs.WithMemoryLimit(workflowMemoryLimit))
	defer rt.Close()

	if err := stdlib.Console(rt, logs, logs); err != nil {
		return vmResult{outcome: OutcomeError, errText: fmt.Sprintf("workflow console init: %v", err)}
	}

	settledCh := make(chan settledItem, settledChBuffer)
	nextID := 0
	inFlight := 0

	// Bind sync host functions.
	_ = rt.Set("__wfHostPhase", func(phaseName string) {
		host.handlePhase(phaseName)
	})
	_ = rt.Set("__wfHostLog", func(msg string) {
		host.handleLog(msg)
	})
	_ = rt.Set("__wfHostDefineSchema", func(schemaName, schemaJSON string) string {
		if err := host.handleDefineSchema(schemaName, schemaJSON); err != nil {
			return err.Error()
		}
		return ""
	})
	_ = rt.Set("__wfHostDefineAgent", func(payloadJSON string) string {
		if err := host.handleDefineAgent(payloadJSON); err != nil {
			return err.Error()
		}
		return ""
	})
	_ = rt.Set("__wfHostSpawn", func(payloadJSON string) string {
		id, err := host.handleSpawn(payloadJSON)
		if err != nil {
			b, _ := json.Marshal(map[string]string{"error": err.Error()})
			return string(b)
		}
		b, _ := json.Marshal(map[string]string{"id": id})
		return string(b)
	})
	_ = rt.Set("__wfHostDefineBoard", func(payloadJSON string) string {
		if err := host.handleDefineBoard(payloadJSON); err != nil {
			return err.Error()
		}
		return ""
	})
	_ = rt.Set("__wfHostReport", func(itemJSON, boardID string) string {
		if err := host.handleReport(itemJSON, boardID); err != nil {
			return err.Error()
		}
		return ""
	})

	// Bind async host dispatcher: starts a tracked worker immediately (no wave barrier).
	_ = rt.Set("__wfHostAsync", func(op, payloadJSON string) int {
		nextID++
		id := nextID
		inFlight++
		acquiredActor, busyErr := host.tryAcquireActorBusy(op, payloadJSON)
		workersWG.Go(func() {
			if acquiredActor != nil {
				defer acquiredActor.busy.Store(false)
			}
			var val any
			var err error
			if busyErr != nil {
				err = busyErr
			} else {
				val, err = host.dispatchAsync(vmCtx, op, payloadJSON)
			}
			var item settledItem
			item.id = id
			if err != nil {
				item.ok = false
				if he, ok := errors.AsType[*hostError](err); ok {
					b, _ := json.Marshal(he)
					item.valueJSON = string(b)
				} else {
					b, _ := json.Marshal(hostError{Type: "Error", Message: err.Error()})
					item.valueJSON = string(b)
				}
			} else {
				item.ok = true
				b, merr := json.Marshal(val)
				if merr != nil {
					item.ok = false
					eb, _ := json.Marshal(hostError{Type: "Error", Message: fmt.Sprintf("marshal host result: %v", merr)})
					item.valueJSON = string(eb)
				} else {
					item.valueJSON = string(b)
				}
			}
			select {
			case settledCh <- item:
			case <-vmCtx.Done():
			}
		})
		return id
	})

	// Evaluate prelude.
	if _, err := rt.EvalFileContext(vmCtx, "workflow_prelude.js", workflowPrelude); err != nil {
		return classifyVMError(parentCtx, err)
	}

	// Inject frozen globalThis.args and globalThis.run.
	argsJSON, _ := json.Marshal(resolvedArgs)
	runMetaJSON, _ := json.Marshal(map[string]any{
		"id":        host.store.RunID(),
		"shortId":   host.store.ShortID(),
		"name":      name,
		"workDir":   host.workDir,
		"outDir":    host.outDir,
		"startedAt": host.store.StartedAt().Format(time.RFC3339),
	})
	initGlobals := fmt.Sprintf(
		"globalThis.args = Object.freeze(%s);\nglobalThis.run = Object.freeze(%s);\n0\n",
		string(argsJSON),
		string(runMetaJSON),
	)
	if _, err := rt.EvalFileContext(vmCtx, "workflow_globals.js", initGlobals); err != nil {
		return classifyVMError(parentCtx, err)
	}

	// Phase 1: evaluate user script top-level declarations directly at line 1.
	if _, err := rt.EvalFileContext(vmCtx, filename, script); err != nil {
		return classifyVMError(parentCtx, err)
	}

	settleFn, err := rt.Get("__wfSettle")
	if err != nil {
		return classifyVMError(parentCtx, err)
	}

	// Phase 2: invoke registered workflow(fn) body and pump microtasks.
	if _, err := rt.EvalFileContext(vmCtx, "workflow_driver.js", "__wfStart(); 0"); err != nil {
		return classifyVMError(parentCtx, err)
	}
	if err := rt.RunJobsContext(vmCtx); err != nil {
		return classifyVMError(parentCtx, err)
	}

	// Single-goroutine streaming event loop.
	for {
		if vmCtx.Err() != nil {
			return classifyVMError(parentCtx, vmCtx.Err())
		}
		if ok, raw := readWFDone(rt); ok {
			return parseWFDone(raw)
		}
		if inFlight == 0 {
			if rt.HasPendingJobs() {
				if err := rt.RunJobsContext(vmCtx); err != nil {
					return classifyVMError(parentCtx, err)
				}
				continue
			}
			return vmResult{
				outcome: OutcomeStalled,
				errText: "workflow stalled: unresolved promise with no in-flight host operations",
			}
		}

		select {
		case item := <-settledCh:
			inFlight--
			if _, err := settleFn.CallContext(vmCtx, item.id, item.valueJSON, item.ok); err != nil {
				return classifyVMError(parentCtx, err)
			}
			if err := rt.RunJobsContext(vmCtx); err != nil {
				return classifyVMError(parentCtx, err)
			}
		case <-vmCtx.Done():
			return classifyVMError(parentCtx, vmCtx.Err())
		}
	}
}

type wfDoneEnvelope struct {
	OK    bool            `json:"ok"`
	Value json.RawMessage `json:"value"`
	Error string          `json:"error"`
}

func readWFDone(rt *quickjs.Runtime) (bool, string) {
	v, err := rt.Get("__wfDone")
	if err != nil || v.IsNullish() {
		return false, ""
	}
	s := v.String()
	if !json.Valid([]byte(s)) {
		return true, `{"ok":false,"error":"failed to serialize workflow result"}`
	}
	return true, s
}

func parseWFDone(raw string) vmResult {
	var env wfDoneEnvelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		return vmResult{outcome: OutcomeError, errText: fmt.Sprintf("parse workflow result: %v", err)}
	}
	if env.OK {
		var val any
		if len(env.Value) > 0 {
			_ = json.Unmarshal(env.Value, &val)
		}
		return vmResult{outcome: OutcomeOK, value: val}
	}
	if isMemoryError(env.Error) {
		return vmResult{outcome: OutcomeMemory, errText: env.Error}
	}
	return vmResult{outcome: OutcomeError, errText: env.Error}
}

var memoryErrorMarkers = []string{"out of memory", "invalid string length", "memory limit", "memory allocation of"}

func isMemoryError(msg string) bool {
	if msg == "" {
		return false
	}
	low := strings.ToLower(msg)
	for _, m := range memoryErrorMarkers {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}

func classifyVMError(parentCtx context.Context, err error) vmResult {
	if errors.Is(err, quickjs.ErrMemoryLimit) {
		return vmResult{outcome: OutcomeMemory, errText: err.Error()}
	}
	if _, isJSErr := errors.AsType[*quickjs.Error](err); !isJSErr {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			if parentCtx.Err() != nil {
				return vmResult{outcome: OutcomeCancelled, errText: "workflow cancelled"}
			}
			return vmResult{outcome: OutcomeTimeout, errText: "workflow timed out"}
		}
	}
	msg := err.Error()
	if jsErr, ok := errors.AsType[*quickjs.Error](err); ok {
		msg = jsErr.Stack()
	}
	if isMemoryError(msg) {
		return vmResult{outcome: OutcomeMemory, errText: msg}
	}
	return vmResult{outcome: OutcomeError, errText: msg}
}

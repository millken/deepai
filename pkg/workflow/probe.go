package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/stdlib"
)

const (
	probeTimeout      = 60 * time.Second
	probeMaxWorldRuns = 10
)

// ProbeOutput is the JSON result returned by workflow_probe.
type ProbeOutput struct {
	OK         bool   `json:"ok"`
	Result     any    `json:"result,omitempty"`
	Logs       string `json:"logs,omitempty"`
	Error      string `json:"error,omitempty"`
	WorldCalls int    `json:"world_calls"`
}

// RunProbe executes a read-only probe script in a restricted QuickJS VM where
// only args, log, files.glob, files.read, git.status, and world.run (capped at
// 10 calls, 60s total timeout) are enabled. defineAgent, defineSchema,
// git.worktreeAdd/Remove, artifact.*, and workflow() are physically disabled.
func RunProbe(parentCtx context.Context, workDir, script string) ProbeOutput {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return ProbeOutput{OK: false, Error: fmt.Sprintf("resolve workDir: %v", err)}
	}
	realWorkDir, err := filepath.EvalSymlinks(absWorkDir)
	if err != nil {
		realWorkDir = absWorkDir
	}

	probeCtx, cancel := context.WithTimeout(parentCtx, probeTimeout)
	defer cancel()

	logs := &cappedWriter{limit: defaultMaxLogBytes}
	// Minimal host without RunStore/Executor: only files.glob/read, git.status, world.run.
	host := &workflowHost{
		workDir:     absWorkDir,
		realWorkDir: realWorkDir,
		outDir:      absWorkDir,
		realOutDir:  realWorkDir,
		store:       &RunStore{workDir: absWorkDir, outDir: absWorkDir},
		logs:        logs,
		worldSem:    make(chan struct{}, 4),
		namedMus:    make(map[string]chan struct{}),
	}

	var worldCalls atomic.Int32
	var workersWG sync.WaitGroup
	vmCtx, vmCancel := context.WithCancel(probeCtx)

	out := driveProbeVM(parentCtx, vmCtx, &workersWG, host, script, logs, &worldCalls)
	vmCancel()
	workersWG.Wait()

	res := ProbeOutput{
		OK:         out.outcome == OutcomeOK,
		Result:     out.value,
		Logs:       logs.String(),
		Error:      out.errText,
		WorldCalls: int(worldCalls.Load()),
	}
	if !res.OK && res.Error == "" {
		res.Error = fmt.Sprintf("probe terminated with outcome %s", out.outcome)
	}
	return res
}

const probePrelude = `
class WorkflowProbeError extends Error {
  constructor(message) { super(message); this.name = "WorkflowProbeError"; }
}
class GlobTruncatedError extends Error {
  constructor(message) { super(message); this.name = "GlobTruncatedError"; }
}
globalThis.WorkflowProbeError = WorkflowProbeError;
globalThis.GlobTruncatedError = GlobTruncatedError;
globalThis.args = Object.freeze({});
globalThis.__probeDone = null;
const __probeWaiters = Object.create(null);

function __probeDisabled(api) {
  throw new WorkflowProbeError(api + " is disabled in workflow_probe (read-only recon only)");
}

function __probeAsync(op, payload) {
  return new Promise((resolve, reject) => {
    const id = __probeHostAsync(op, JSON.stringify(payload || {}));
    __probeWaiters[id] = { resolve, reject };
  });
}

globalThis.__probeSettle = (id, valueJSON, ok) => {
  const w = __probeWaiters[id];
  if (!w) return;
  delete __probeWaiters[id];
  const parsed = valueJSON ? JSON.parse(valueJSON) : null;
  if (ok) { w.resolve(parsed); return; }
  const msg = (parsed && parsed.message) ? parsed.message : String(parsed || "probe error");
  if (parsed && parsed.type === "GlobTruncatedError") {
    w.reject(new GlobTruncatedError(msg));
    return;
  }
  if (parsed && parsed.type === "WorkflowProbeError") {
    w.reject(new WorkflowProbeError(msg));
    return;
  }
  w.reject(new Error(msg));
};

globalThis.log = (m) => __probeHostLog(typeof m === "string" ? m : JSON.stringify(m));
globalThis.phase = () => __probeDisabled("phase()");
globalThis.report = () => __probeDisabled("report()");
globalThis.defineSchema = () => __probeDisabled("defineSchema()");
globalThis.defineAgent = () => __probeDisabled("defineAgent()");
globalThis.workflow = () => __probeDisabled("workflow()");

globalThis.files = Object.freeze({
  glob: (pattern, opts) => {
    const o = opts || {};
    return __probeAsync("files.glob", {
      pattern: String(pattern || ""),
      root: o.root ? String(o.root) : "",
      includeHidden: Boolean(o.includeHidden),
      maxResults: typeof o.maxResults === "number" ? o.maxResults : 0,
    });
  },
  read: (path, opts) => {
    const o = opts || {};
    return __probeAsync("files.read", {
      path: String(path || ""),
      startLine: typeof o.startLine === "number" ? o.startLine : 0,
      endLine: typeof o.endLine === "number" ? o.endLine : 0,
    });
  },
});

globalThis.git = Object.freeze({
  status: (opts) => {
    const o = opts || {};
    return __probeAsync("git.status", { cwd: o.cwd ? String(o.cwd) : "" });
  },
  worktreeAdd: () => __probeDisabled("git.worktreeAdd()"),
  worktreeRemove: () => __probeDisabled("git.worktreeRemove()"),
});

globalThis.world = Object.freeze({
  run: (cmd, argv, opts) => {
    const o = opts || {};
    return __probeAsync("world.run", {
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

globalThis.artifact = Object.freeze({
  board: () => __probeDisabled("artifact.board()"),
  markdown: () => __probeDisabled("artifact.markdown()"),
  json: () => __probeDisabled("artifact.json()"),
});
0
`

const probeInvokeTemplate = `
(async () => {
  try {
    const __res = await (async () => {
__PROBE_SCRIPT__
    })();
    globalThis.__probeDone = JSON.stringify({ ok: true, value: __res === undefined ? null : __res });
  } catch (e) {
    let msg = e && e.name ? (e.name + ": " + (e.message || "")) : String(e);
    if (e && typeof e.stack === "string" && e.stack) {
      msg = e.stack.startsWith(msg) ? e.stack : msg + "\n" + e.stack;
    }
    globalThis.__probeDone = JSON.stringify({ ok: false, error: msg });
  }
})();
0
`

func driveProbeVM(
	parentCtx context.Context,
	vmCtx context.Context,
	workersWG *sync.WaitGroup,
	host *workflowHost,
	script string,
	logs *cappedWriter,
	worldCalls *atomic.Int32,
) vmResult {
	rt := quickjs.New(quickjs.WithMemoryLimit(workflowMemoryLimit))
	defer rt.Close()

	if err := stdlib.Console(rt, logs, logs); err != nil {
		return vmResult{outcome: OutcomeError, errText: fmt.Sprintf("probe console init: %v", err)}
	}

	settledCh := make(chan settledItem, settledChBuffer)
	nextID := 0
	inFlight := 0

	_ = rt.Set("__probeHostLog", func(msg string) {
		_, _ = logs.Write([]byte(msg + "\n"))
	})

	_ = rt.Set("__probeHostAsync", func(op, payloadJSON string) int {
		nextID++
		id := nextID
		inFlight++
		workersWG.Go(func() {
			var val any
			var err error
			switch op {
			case "files.glob":
				val, err = host.opFilesGlob(vmCtx, payloadJSON)
			case "files.read":
				val, err = host.opFilesRead(vmCtx, payloadJSON)
			case "git.status":
				val, err = host.opGitStatus(vmCtx, payloadJSON)
			case "world.run":
				if worldCalls.Add(1) > probeMaxWorldRuns {
					err = &hostError{
						Type:    "WorkflowProbeError",
						Message: fmt.Sprintf("world.run limit exceeded in workflow_probe (max %d calls)", probeMaxWorldRuns),
					}
				} else {
					val, err = host.opWorldRun(vmCtx, payloadJSON)
				}
			default:
				err = &hostError{
					Type:    "WorkflowProbeError",
					Message: fmt.Sprintf("operation %q is disabled in workflow_probe", op),
				}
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
					eb, _ := json.Marshal(hostError{Type: "Error", Message: merr.Error()})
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

	if _, err := rt.EvalFileContext(vmCtx, "workflow_probe_prelude.js", probePrelude); err != nil {
		return classifyVMError(parentCtx, err)
	}
	settleFn, err := rt.Get("__probeSettle")
	if err != nil {
		return classifyVMError(parentCtx, err)
	}

	invoke := strings.Replace(probeInvokeTemplate, "__PROBE_SCRIPT__", script, 1)
	if _, err := rt.EvalFileContext(vmCtx, "workflow_probe.js", invoke); err != nil {
		return classifyVMError(parentCtx, err)
	}
	if err := rt.RunJobsContext(vmCtx); err != nil {
		return classifyVMError(parentCtx, err)
	}

	for {
		if vmCtx.Err() != nil {
			return classifyVMError(parentCtx, vmCtx.Err())
		}
		if v, gerr := rt.Get("__probeDone"); gerr == nil && !v.IsNullish() {
			return parseWFDone(v.String())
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
				errText: "workflow_probe stalled: unresolved promise with no in-flight operations",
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

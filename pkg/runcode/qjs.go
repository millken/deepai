package runcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/stdlib"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools"
)

// jsMemoryLimit is the per-runtime JS heap cap (§6.1): 256 MiB.
const jsMemoryLimit = 256 << 20

// maxReturnBytes is the 1 MiB hard cap on the script's return value (§6.1).
const maxReturnBytes = 1 << 20

// defaultMaxLogBytes is the 1 MiB default cap on captured console.log output
// (§6.1). Aligned with maxReturnBytes so logs up to the agent's offload
// threshold stay intact in-context and larger logs offload cleanly to disk for
// recall_output.
const defaultMaxLogBytes = 1 << 20

const enginePrelude = `
globalThis.__rcWaiters = {};
globalThis.__rcSettle = (id, valueJSON, ok) => {
  const w = __rcWaiters[id]; if (!w) return; delete __rcWaiters[id];
  const value = valueJSON ? JSON.parse(valueJSON) : null;
  if (ok) { w.resolve(value); return; }
  const e = new Error(value && value.message || String(value));
  if (value) { e.tool = value.tool; e.text = value.text; e.data = value.data; }
  w.reject(e);
};
globalThis.tools = new Proxy({}, { get: (t, name) => (args) => new Promise((resolve, reject) => {
  const id = __rcHost(String(name), JSON.stringify(args || {}));
  __rcWaiters[id] = {resolve, reject};
})});
globalThis.__rcDone = null;
0
`

const engineInvoke = `
globalThis.__rcRun = async (fn) => {
  try {
    globalThis.__rcDone = JSON.stringify({ ok: true, value: await fn() });
  } catch (e) {
    try {
      let msg;
      if (e && e.name) {
        const head = e.name + ": " + (e.message || "");
        const stack = typeof e.stack === "string" ? e.stack : "";
        msg = stack.startsWith(head) ? stack : (stack ? head + "\n" + stack : head);
      } else {
        msg = String(e);
      }
      globalThis.__rcDone = JSON.stringify({ ok: false, error: msg });
    } catch (_) {
      globalThis.__rcDone = '{"ok":false,"error":"unserializable script error"}';
    }
  }
};
__rcRun(async () => {
__RC_SCRIPT__
});
0
`

const scriptMark = "__RC_SCRIPT__"

var scriptLineOffset = strings.Count(strings.SplitN(engineInvoke, scriptMark, 2)[0], "\n")

var vmLineRe = regexp.MustCompile(`run_code\.js:(\d+)`)

func adjustStackLines(msg string) string {
	return vmLineRe.ReplaceAllStringFunc(msg, func(m string) string {
		n, err := strconv.Atoi(m[strings.LastIndex(m, ":")+1:])
		if err != nil || n <= scriptLineOffset {
			return m
		}
		return "run_code.js:" + strconv.Itoa(n-scriptLineOffset)
	})
}

type qjsEngine struct{}

// NewEngine returns the run_code script engine.
func NewEngine() Engine { return qjsEngine{} }

type cappedWriter struct {
	mu    sync.Mutex
	buf   strings.Builder
	limit int
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.limit <= 0 {
		return len(p), nil
	}
	if w.buf.Len() >= w.limit {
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

type vmRequest struct {
	id       int
	name     string
	argsJSON string
	parallel bool
	started  bool
	poison   string
}

type vmResult struct {
	outcome Outcome
	value   any
	errText string
}

// Run drives the VM on an inner goroutine under a shared deadline context: pure
// JS execution preempts cleanly on callCtx expiry without leaking goroutines,
// while the outer select still returns on time if a nested host tool call
// blocks ignoring ctx cancellation.
func (e qjsEngine) Run(ctx context.Context, script string, host Host, lim Limits) RunOutput {
	start := time.Now()
	if lim.Timeout <= 0 {
		lim.Timeout = 120 * time.Second
	}
	jrn := newJournal(tools.NestedEventSinkFromContext(ctx))
	maxLogBytes := lim.MaxLogBytes
	if maxLogBytes <= 0 {
		maxLogBytes = defaultMaxLogBytes
	}
	logs := &cappedWriter{limit: maxLogBytes}
	resCh := make(chan vmResult, 1)
	preludeDone := make(chan error, 1)
	budgetCh := make(chan context.Context, 1)

	go driveVM(ctx, script, host, lim, jrn, logs, resCh, preludeDone, budgetCh)

	select {
	case err := <-preludeDone:
		if err != nil {
			out := classifyVMError(ctx, err)
			return e.build(RunOutput{
				Outcome: out.outcome,
				Err:     adjustStackLines(out.errText),
				Logs:    logs.String(),
				Calls:   jrn.snapshot(false),
			}, start)
		}
	case <-ctx.Done():
		close(budgetCh)
		return e.aborted(ctx, jrn, logs, start)
	}

	callCtx, cancel := context.WithTimeout(ctx, lim.Timeout)
	defer cancel()
	budgetCh <- callCtx

	select {
	case out := <-resCh:
		res := RunOutput{
			Outcome: out.outcome,
			Value:   out.value,
			Logs:    logs.String(),
			Err:     adjustStackLines(out.errText),
			Calls:   jrn.snapshot(false),
			Elapsed: time.Since(start),
		}
		if ctx.Err() != nil && res.Outcome == OutcomeTimeout {
			res.Outcome = OutcomeCancelled
		}
		if res.Outcome == OutcomeError && isMemoryError(res.Err) {
			res.Outcome = OutcomeMemory
		}
		return res
	case <-callCtx.Done():
		return e.aborted(ctx, jrn, logs, start)
	}
}

func (e qjsEngine) aborted(ctx context.Context, jrn *journal, logs *cappedWriter, start time.Time) RunOutput {
	outcome := OutcomeTimeout
	if ctx.Err() != nil {
		outcome = OutcomeCancelled
	}
	return e.build(RunOutput{
		Outcome: outcome,
		Logs:    logs.String(),
		Calls:   jrn.snapshot(true),
		Elapsed: time.Since(start),
	}, start)
}

func (e qjsEngine) build(res RunOutput, start time.Time) RunOutput {
	if res.Elapsed == 0 {
		res.Elapsed = time.Since(start)
	}
	if res.Outcome == OutcomeOK && isMemoryError(res.Err) {
		res.Outcome = OutcomeMemory
	}
	return res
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
				return vmResult{outcome: OutcomeCancelled}
			}
			return vmResult{outcome: OutcomeTimeout}
		}
	}
	msg := formatVMError(err)
	if isMemoryError(msg) {
		return vmResult{outcome: OutcomeMemory, errText: msg}
	}
	return vmResult{outcome: OutcomeError, errText: msg}
}

func formatVMError(err error) string {
	if jsErr, ok := errors.AsType[*quickjs.Error](err); ok {
		return jsErr.Stack()
	}
	return err.Error()
}

func driveVM(ctx context.Context, script string, host Host, lim Limits, jrn *journal, logs *cappedWriter, resCh chan<- vmResult, preludeDone chan<- error, budgetCh <-chan context.Context) {
	rt := quickjs.New(quickjs.WithMemoryLimit(jsMemoryLimit))
	defer rt.Close()

	if err := stdlib.Console(rt, logs, logs); err != nil {
		preludeDone <- fmt.Errorf("engine console init: %w", err)
		return
	}

	var reqs []vmRequest
	nextID := 0
	executed := 0
	limitHit := false

	if err := rt.Set("__rcHost", func(name string, rest ...quickjs.Value) int {
		argsJSON := "{}"
		if len(rest) > 0 && rest[0].IsString() {
			if s := rest[0].String(); json.Valid([]byte(s)) {
				argsJSON = s
			}
		}
		id := nextID
		nextID++
		visible, parallel := host.ToolInfo(name)
		if !visible {
			reqs = append(reqs, vmRequest{id: id, poison: fmt.Sprintf("tool not available in run_code: %s", name)})
			return id
		}
		if lim.MaxToolCalls > 0 && executed >= lim.MaxToolCalls {
			limitHit = true
			reqs = append(reqs, vmRequest{id: id, poison: fmt.Sprintf("tool call limit exceeded (max_tool_calls=%d)", lim.MaxToolCalls)})
			return id
		}
		executed++
		reqs = append(reqs, vmRequest{id: id, name: name, argsJSON: argsJSON, parallel: parallel, started: true})
		return id
	}); err != nil {
		preludeDone <- fmt.Errorf("engine host bind: %w", err)
		return
	}

	if _, err := rt.EvalFileContext(ctx, "run_code_prelude.js", enginePrelude); err != nil {
		preludeDone <- err
		return
	}
	preludeDone <- nil

	callCtx, ok := <-budgetCh
	if !ok {
		return
	}

	invoke := strings.Replace(engineInvoke, scriptMark, script, 1)
	if _, err := rt.EvalFileContext(callCtx, "run_code.js", invoke); err != nil {
		resCh <- classifyVMError(ctx, err)
		return
	}

	settle, err := rt.Get("__rcSettle")
	if err != nil {
		resCh <- classifyVMError(ctx, err)
		return
	}

	for {
		if callCtx.Err() != nil {
			resCh <- classifyVMError(ctx, callCtx.Err())
			return
		}
		if ok, s := readDone(rt); ok {
			out := parseDone(s)
			if limitHit && out.outcome == OutcomeOK {
				out.outcome = OutcomeCallLimit
				out.errText = fmt.Sprintf("tool call limit exceeded (max_tool_calls=%d)", lim.MaxToolCalls)
			}
			resCh <- out
			return
		}
		if len(reqs) == 0 {
			if rt.HasPendingJobs() {
				if err := rt.RunJobsContext(callCtx); err != nil {
					resCh <- classifyVMError(ctx, err)
					return
				}
				continue
			}
			<-callCtx.Done()
			resCh <- classifyVMError(ctx, callCtx.Err())
			return
		}
		batch := reqs
		reqs = nil
		for _, it := range executeBatch(callCtx, host, jrn, batch, lim.MaxConcurrency) {
			if serr := settleOne(callCtx, settle, it); serr != nil {
				resCh <- classifyVMError(ctx, serr)
				return
			}
		}
		if err := rt.RunJobsContext(callCtx); err != nil {
			resCh <- classifyVMError(ctx, err)
			return
		}
	}
}

type doneEnvelope struct {
	OK    bool            `json:"ok"`
	Value json.RawMessage `json:"value"`
	Error string          `json:"error"`
}

func readDone(rt *quickjs.Runtime) (bool, string) {
	v, err := rt.Get("__rcDone")
	if err != nil || v.IsNullish() {
		return false, ""
	}
	s := v.String()
	if !json.Valid([]byte(s)) {
		return true, `{"ok":false,"error":"failed to serialize script result"}`
	}
	return true, s
}

func parseDone(s string) vmResult {
	var env doneEnvelope
	if err := json.Unmarshal([]byte(s), &env); err != nil {
		return vmResult{outcome: OutcomeError, errText: fmt.Sprintf("failed to parse script result: %v", err)}
	}
	if env.OK {
		var value any
		if len(env.Value) > 0 {
			_ = json.Unmarshal(env.Value, &value)
		}
		if s, ok := value.(string); ok {
			if len(s) > maxReturnBytes {
				return vmResult{outcome: OutcomeError, errText: fmt.Sprintf("return value exceeds the 1 MiB cap (%d bytes)", len(s))}
			}
		} else if b, err := json.Marshal(value); err == nil && len(b) > maxReturnBytes {
			return vmResult{outcome: OutcomeError, errText: fmt.Sprintf("return value exceeds the 1 MiB cap (%d bytes)", len(b))}
		}
		return vmResult{outcome: OutcomeOK, value: value}
	}
	return vmResult{outcome: OutcomeError, errText: env.Error}
}

func settleOne(ctx context.Context, settle quickjs.Value, it settleItem) error {
	if _, err := settle.CallContext(ctx, it.id, it.valueJSON, it.ok); err != nil {
		return fmt.Errorf("settle call %d: %w", it.id, err)
	}
	return nil
}

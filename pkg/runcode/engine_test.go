package runcode

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// Spike S1 (§3.3): creating a runtime must be far below one model round trip
// (p50 < 30ms).
func TestSpikeS1_ColdRuntimeCreation(t *testing.T) {
	warm := quickjs.New(quickjs.WithMemoryLimit(jsMemoryLimit))
	warm.Close()

	durs := make([]time.Duration, 0, 100)
	for range 100 {
		t0 := time.Now()
		rt := quickjs.New(quickjs.WithMemoryLimit(jsMemoryLimit))
		durs = append(durs, time.Since(t0))
		rt.Close()
	}
	slices.Sort(durs)
	p50 := durs[50]
	t.Logf("S1: runtime x100 p50=%v p90=%v max=%v", p50, durs[90], durs[99])
	if p50 >= 30*time.Millisecond {
		t.Fatalf("S1 FAIL: p50 %v >= 30ms", p50)
	}
}

// Spike S2 (§3.3): host functions only REGISTER a request and hand control
// back to the VM; tools execute only after the driver's eval has returned,
// and a Promise.all batch overlaps in wall time.
func TestSpikeS2_DrainThenBatch(t *testing.T) {
	h := newEchoHost()
	for _, n := range []string{"a", "b", "c"} {
		h.declare(n, true, true)
	}
	h.delay = 150 * time.Millisecond

	var registeredAt []time.Time
	rt := quickjs.New(quickjs.WithMemoryLimit(jsMemoryLimit))
	defer rt.Close()

	var reqs []vmRequest
	nextID := 0
	if err := rt.Set("__rcHost", func(name string, rest ...quickjs.Value) int {
		argsJSON := "{}"
		if len(rest) > 0 && rest[0].IsString() {
			if s := rest[0].String(); json.Valid([]byte(s)) {
				argsJSON = s
			}
		}
		id := nextID
		nextID++
		visible, parallel := h.ToolInfo(name)
		reqs = append(reqs, vmRequest{id: id, name: name, argsJSON: argsJSON, parallel: parallel && visible, started: visible})
		registeredAt = append(registeredAt, time.Now())
		return id
	}); err != nil {
		t.Fatalf("bind __rcHost: %v", err)
	}

	if _, err := rt.EvalFile("s2_prelude.js", enginePrelude); err != nil {
		t.Fatalf("prelude: %v", err)
	}
	invoke := strings.Replace(engineInvoke, scriptMark, `
		const r = await Promise.all([tools.a({}), tools.b({}), tools.c({})]);
		return r.length;
	`, 1)
	if _, err := rt.EvalFile("run_code.js", invoke); err != nil {
		t.Fatalf("invoke: %v", err)
	}
	evalReturned := time.Now()

	jrn := newJournal(nil)
	settle, err := rt.Get("__rcSettle")
	if err != nil {
		t.Fatalf("get __rcSettle: %v", err)
	}
	items := executeBatch(context.Background(), h, jrn, reqs, 10)
	for _, it := range items {
		if err := settleOne(context.Background(), settle, it); err != nil {
			t.Fatalf("settle: %v", err)
		}
	}
	if err := rt.RunJobsContext(context.Background()); err != nil {
		t.Fatalf("run jobs: %v", err)
	}

	ok, doneJSON := readDone(rt)
	if !ok {
		t.Fatal("script never finished")
	}
	var env doneEnvelope
	if err := json.Unmarshal([]byte(doneJSON), &env); err != nil || !env.OK {
		t.Fatalf("done envelope: %v %s", err, doneJSON)
	}

	for _, ts := range registeredAt {
		if !ts.Before(evalReturned) {
			t.Fatal("host function ran a tool or blocked past eval return")
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.calls) != 3 {
		t.Fatalf("executed %v, want 3", h.calls)
	}
	var maxStart, minEnd time.Time
	for i, n := range []string{"a", "b", "c"} {
		ts := h.batchTimes[n]
		if i == 0 || ts[0].After(maxStart) {
			maxStart = ts[0]
		}
		if i == 0 || ts[1].Before(minEnd) {
			minEnd = ts[1]
		}
		if ts[0].Before(evalReturned) {
			t.Fatal("tool executed before the VM handed control back")
		}
	}
	if !maxStart.Before(minEnd) {
		t.Fatalf("no overlap: last start %v >= earliest end %v", maxStart, minEnd)
	}
}

// Spike S3 (§3.3): a pure-JS infinite loop is preempted by the context
// deadline in-process without leaking a wedged VM goroutine or blocking GC.
func TestSpikeS3_InfiniteLoopInterruptedByDeadline(t *testing.T) {
	h := newEchoHost()
	h.declare("grep", true, true)
	base := runtime.NumGoroutine()

	out := NewEngine().Run(context.Background(), `while (true) {}`, h,
		Limits{Timeout: 200 * time.Millisecond, MaxToolCalls: 10})
	if out.Outcome != OutcomeTimeout {
		t.Fatalf("outcome=%s, want timeout", out.Outcome)
	}
	if out.Elapsed > time.Second {
		t.Fatalf("Run returned %v after start, want ≈200ms", out.Elapsed)
	}

	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > base && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	runtime.GC()
	if leaked := runtime.NumGoroutine() - base; leaked > 0 {
		t.Fatalf("leaked %d goroutine(s) after infinite-loop preemption", leaked)
	}
}

// Spike S4 (§3.3): allocations exceeding the 256MiB cap fail cleanly as
// memory errors — never a host panic or OOM.
func TestSpikeS4_MemoryLimitIsACatchableError(t *testing.T) {
	for name, src := range map[string]string{
		"1GiB_string":     `"x".repeat(1024*1024*1024).length`,
		"512MiB_arraybuf": `new ArrayBuffer(512*1024*1024).byteLength`,
	} {
		t.Run(name, func(t *testing.T) {
			rt := quickjs.New(quickjs.WithMemoryLimit(jsMemoryLimit))
			defer rt.Close()
			_, err := rt.EvalFile("s4.js", src)
			if err == nil {
				t.Fatalf("%s under a 256MiB cap must fail", name)
			}
			if !errors.Is(err, quickjs.ErrMemoryLimit) && !isMemoryError(err.Error()) {
				t.Fatalf("error not classified as memory: %v", err)
			}
		})
	}
}

// Full-path variant: through Run, both string-length overflow and heap-cap
// exhaustion report OutcomeMemory.
func TestSpikeS4_MemoryOutcomeThroughRun(t *testing.T) {
	h := newEchoHost()
	for name, src := range map[string]string{
		"1GiB_string":     `"x".repeat(1024*1024*1024).length`,
		"512MiB_arraybuf": `try { return new ArrayBuffer(512*1024*1024).byteLength; } catch (e) { return "caught"; }`,
	} {
		t.Run(name, func(t *testing.T) {
			out := NewEngine().Run(context.Background(), src, h,
				Limits{Timeout: 30 * time.Second, MaxToolCalls: 10})
			if out.Outcome != OutcomeMemory {
				t.Fatalf("outcome=%s err=%q, want memory", out.Outcome, out.Err)
			}
		})
	}
}

func TestEngineErrorLineNumbersAndNoDuplicateHeader(t *testing.T) {
	h := newEchoHost()
	rtOut := runScript(t, h, Limits{}, "const ok = 1;\nthrow new TypeError(\"badline\");")
	if rtOut.Outcome != OutcomeError {
		t.Fatalf("runtime throw outcome=%s", rtOut.Outcome)
	}
	if strings.Count(rtOut.Err, "TypeError: badline") != 1 {
		t.Fatalf("expected single error header, got:\n%s", rtOut.Err)
	}
	if !strings.Contains(rtOut.Err, "run_code.js:2:") {
		t.Fatalf("expected user line 2 in stack, got:\n%s", rtOut.Err)
	}

	synOut := runScript(t, h, Limits{}, "const ok = 1;\nconst broken = ;")
	if synOut.Outcome != OutcomeError {
		t.Fatalf("syntax error outcome=%s", synOut.Outcome)
	}
	if !strings.Contains(synOut.Err, "run_code.js:2:") {
		t.Fatalf("expected user line 2 in syntax error, got:\n%s", synOut.Err)
	}
}

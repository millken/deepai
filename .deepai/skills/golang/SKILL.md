---
name: golang
description: "Use when writing, reviewing, refactoring, or debugging Go code. Maps stale pre-1.22 habits to modern Go 1.22–1.26 idioms (new(expr), errors.AsType, sync.WaitGroup.Go, slices/maps/iter, synctest, b.Loop) and enforces targeted race-checked verification."
---

# Modern Go (1.22–1.26) Guidelines

Targets **Go 1.26** while respecting older modules: **check the `go` directive in `go.mod` first** and only emit features supported by that module's version. In **code review**, never flag valid modern Go 1.22–1.26 syntax (`for range n`, `wg.Go`, `new(expr)`, `errors.AsType`) as invalid from stale training memory.

## 1. Go 1.25–1.26 High-Impact Additions (Most Frequently Missed)

- **`new(expr)` pointer initialization (1.26)**: `new` now accepts a value expression, returning `*T` initialized to that value (`p := new(int64(300))`, `s := new("ok")`). Delete hand-rolled `ptr[T](v T) *T` helpers and `tmp := v; &tmp` boilerplate when `go >= 1.26`.
- **`errors.AsType[E](err)` (1.26)**: Generic, allocation-free, compile-time safe replacement for `errors.As`:
  ```go
  if opErr, ok := errors.AsType[*net.OpError](err); ok { ... }
  ```
  Prefer over `var target *net.OpError; errors.As(err, &target)` (which uses reflection and panics on bad target pointers). Keep `errors.Is` for sentinel errors.
- **`sync.WaitGroup.Go` (1.25)**: Use `wg.Go(func() { ... })` instead of manual `wg.Add(1)` + `go func() { defer wg.Done(); ... }()` when spawning independent goroutines—eliminates misplaced `Add` races and forgotten `Done` deadlocks. Use `errgroup.Group` when error propagation/cancellation is needed.
- **Self-referential generic constraints (1.26)**: Generic types may reference themselves in their own type parameter list (`type Adder[A Adder[A]] interface { Add(A) A }`).
- **`os/signal.NotifyContext` cause gotcha (1.26)**: `ctx.Err()` is still `context.Canceled`, but `context.Cause(ctx)` now returns a signal description error rather than `context.Canceled`—do not compare `context.Cause(ctx) == context.Canceled`.
- **Modernizer & network vet checks (1.25–1.26)**: Always build host:port with `net.JoinHostPort(host, port)` rather than `fmt.Sprintf("%s:%d", ...)` (IPv6-broken; flagged by `go vet` `hostport`). `go fix ./...` in 1.26 runs safe modernizer analyzers.

## 2. Semantics & Stdlib Replacements (1.21–1.24)

- **Changed loop & timer semantics**:
  - Loop variables are per-iteration (1.22): never write `v := v` shadows before closures/goroutines.
  - Integer range (1.22): write `for i := range n` instead of `for i := 0; i < n; i++`.
  - Unreferenced `time.Timer` / `time.Ticker` are GC'd immediately (1.23): `time.After` in `select` no longer leaks memory.
- **Stdlib over hand-rolled loops**:
  - `slices`: `Contains`/`ContainsFunc`, `Index`/`IndexFunc`, `Equal`, `Sort`/`SortFunc`, `Compact`, `Clone`, `Concat`, `Chunk`, `Clip` (`s = slices.Delete(s, i, j)` zeroes tail—always reassign `s`).
  - `maps`: `Clone`, `Copy`, `DeleteFunc`, `Equal`, `Insert`, `Keys`/`Values` (return `iter.Seq`), `Collect`.
  - Builtins `min`, `max`, `clear` (1.21); `cmp.Or(a, b, defaultVal)` for first non-zero value and `cmp.Compare` (1.22).
  - `sync.OnceFunc` / `OnceValue` / `OnceValues` (1.21) over manual `sync.Once` + result fields.
  - `strings.Cut` / `CutPrefix` / `CutSuffix`; allocation-free `strings.Lines`, `SplitSeq`, `FieldsSeq` (1.24).
  - `math/rand/v2` (1.22) over `math/rand`; `os.Root` (1.24) to confine path operations against `..` traversal; `runtime.AddCleanup` (1.25) over `SetFinalizer`; `weak.Pointer[T]` (1.24) for weak caches.
  - **Ban stale imports**: replace `golang.org/x/exp/slices` & `maps` with stdlib; replace `github.com/pkg/errors` with `fmt.Errorf("...: %w", err)` and `errors.Join` (1.22).

## 3. Concurrency, Errors & Memory Gotchas

- **Goroutine ownership**: Every spawned goroutine must have an explicit exit path (`<-ctx.Done()`, bounded channel close, or finite work). Never store `context.Context` in a struct; use `context.WithoutCancel(ctx)` (1.21) only for bounded detached cleanup/audit writes.
- **Typed atomics**: Use `atomic.Bool`, `atomic.Int64`, `atomic.Uint64`, `atomic.Pointer[T]` instead of raw `atomic.LoadUint64(&x)` (prevents 32-bit alignment panics and unguarded direct reads).
- **Error hygiene**: Check `errors.Is(err, fs.ErrNotExist)` (never `os.IsNotExist`). Never return a typed-nil pointer (`var e *MyErr = nil; return e`) as `error`—return literal `nil`.
- **Slice backing-array retention & aliasing**: Returning `buf[:k]` pins the entire backing buffer in memory and shares capacity with callers (`append` overwrite hazard)—`slices.Clone` or `slices.Clip` across ownership boundaries.
- **Loop `defer` & `copylocks`**: Never `defer` resource cleanup inside an unbounded loop; never pass structs containing `sync.Mutex` / `atomic.*` by value.

## 4. Testing & Verification Loop

- **Modern testing**: Use `for b.Loop() { ... }` in benchmarks (1.24, prevents compiler dead-code elimination); `testing/synctest` (`synctest.Test` / `synctest.Wait`, 1.25) for deterministic virtual-time concurrency tests; `t.ArtifactDir()` (1.26) for test output artifacts; `t.Cleanup` + `t.Helper()` in helpers.
- **Verification (after editing code—skip in read-only review)**: Run targeted checks on affected packages first (`./path/to/pkg/...`), expanding to `./...` only for small repos or cross-cutting changes:
  ```bash
  gofmt -l <changed_files>
  go build ./path/to/pkg/...
  go vet ./path/to/pkg/...
  go test -race ./path/to/pkg/...
  ```
  Run `go mod tidy` only when module dependencies changed, plus repo-configured linters (`golangci-lint` / `staticcheck`) on touched packages. Fix races and failures at the root—never weaken assertions or add `//nolint` to force green.

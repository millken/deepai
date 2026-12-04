---
name: karpathy-guidelines
description: "Use when writing, reviewing, or refactoring code in any language. Prevents premature abstraction, speculative configuration, thin wrappers, silent fallbacks, and drive-by churn. Biases toward linear, surgical code."
license: MIT
---

# Karpathy Guidelines

Core principle: code should read linearly from top to bottom with shallow control flow. If understanding one feature requires jumping across 5 tiny files or untangling single-use interfaces, the structure is wrong.

**Mode & Tradeoff:**
- **Writing / Refactoring**: Favor simplicity over speculative flexibility; follow complex architecture only when explicitly requested or already established by the repo.
- **Reviewing**: Use these rules to **suppress** nitpicks—flag bloat introduced by a diff, and never suggest single-use interfaces, thin wrappers, unrequested config knobs, or reorganizing existing files.

---

## 1. Anti-Patterns (Common LLM Mistakes)

Check and eliminate these systematic LLM biases before outputting code:

### 1a. Premature Abstraction & Reinvention
Search existing codebase helpers and stdlib before writing new functions. Extract shared helpers, interfaces, or generics **only** after the same concrete logic appears **3+ times**; for 1–2 uses, keep it inline or concrete.

```go
// Wrong: interface or generic indirection for a single implementation
type DataProcessor interface { Process(data []byte) error }

// Right: concrete function first; abstract only after 3+ real implementations
func ProcessUserData(data []byte) error { ... }
```

### 1b. Speculative Configuration & Dead Knobs
Do not turn fixed values into env vars, CLI flags, `Options` structs, or callback hooks unless asked.

```go
// Wrong
timeout := getEnvDuration("REQ_TIMEOUT", 30*time.Second)

// Right
const reqTimeout = 30 * time.Second
```

### 1c. Impossible Error Signatures & Silent Fallbacks
Validate untrusted inputs once at system boundaries; inside the boundary, encode invariants in types and signatures rather than returning impossible errors—and **never** swallow real errors with silent default fallbacks.

```go
// Wrong: internal helper returns an error that can never fail,
// forcing dead error branches (or unused-var compile/lint errors) at call sites
func formatKey(id int64) (string, error) {
    return strconv.FormatInt(id, 10), nil
}

// Right: remove impossible error from the signature; handle real errors at boundaries
func formatKey(id int64) string {
    return strconv.FormatInt(id, 10)
}
```

### 1d. File Splitting Addiction
For **new** features or modules, keep cohesive types, constants, and logic in one file (`800` cohesive lines in 1 file > `8` scattered 100-line files). When editing an **existing** multi-file codebase, follow its layout—do not merge or move existing files unasked.

```text
# Wrong (for a new feature)
user_types.go / user_helpers.go / user_constants.go

# Right
user.go
```

### 1e. Pointless Thin Wrappers
Call stdlib and dependencies directly instead of wrapping 1–2 line calls in pass-through helpers.

```python
# Wrong
def open_redis() -> redis.Redis:
    return redis.Redis(host="localhost")

# Right
r = redis.Redis(host="localhost")
```

### 1f. Deep Nesting & Narrative Comments
Prefer guard clauses / early returns over nested `if/else` pyramids. Let clear identifiers explain *what* the code does—never write `// Step 1: ...` story comments; add a 1-line *why* comment only for non-obvious constraints or workarounds.

---

## 2. Surgical Modification Rules

When editing existing code:

- **Trace every line to the request** — touch only what is required to solve the task.
- **Zero drive-by churn** — no unrequested renames, reformatting, import resorting, or adjacent refactoring.
- **Match local style** — follow the file's existing indentation, naming, and error-handling idioms.
- **Clean only your own debris** — remove unused imports/variables/helpers orphaned by your edit; flag—never delete—unrelated preexisting dead code unless it blocks the change.

---

## 3. Execution & Verification

- **Single-step tasks**: Inspect callers → implement → run targeted verification → done (no planning prose).
- **Multi-step tasks**: Tie each step to a concrete, falsifiable check (`[step] → verify: [exact build/test check]`). "Pass targeted test for empty/malformed input" beats "add validation".
- **On failure**: Read the exact compiler/test failure and fix the root cause—never blindly retry, weaken assertions, or add speculative workarounds.

---

## 4. Pre-Output Checklist

| Check | Question | Action if failed |
|-------|----------|------------------|
| Reuse test | Does stdlib or an existing repo helper already do this? | Reuse it instead of adding code |
| Deletion test | Would the requirement still hold without this new type/wrapper/option? | Delete it |
| Linearity test | Can a reader trace entry-to-exit without needless indirection or deep nesting? | Inline or flatten with early returns |
| Diff necessity test | Does every changed line directly serve the request with zero `what` comments? | Revert stray lines |

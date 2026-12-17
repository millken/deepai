package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/sandbox"
	"github.com/millken/deepai/pkg/tools"
)

// M2.3: Bash output size limit to prevent extreme results
const BashMaxOutputBytes = 50 * 1024 // 50KB hard limit

func BashHandler(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
	args := call.Arguments

	cmd, ok := args["command"].(string)
	if !ok || strings.TrimSpace(cmd) == "" {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("command is required")
	}

	// Default timeout is generous to cover common build/test commands without
	// forcing the AI to set timeout explicitly every call.
	timeout := 300 * time.Second
	if t, ok := args["timeout"].(float64); ok && t > 0 {
		timeout = time.Duration(t) * time.Second
	}

	result, err := sandbox.ExecDirectInDir(ctx, tools.WorkDirFromContext(ctx), cmd, timeout)
	if err != nil {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("bash failed: %w", err)
	}

	// Runs even on a non-zero exit: a conflicted rebase/merge has already
	// rewritten files. Purely informational for the edit_file read gate —
	// it never waives a mismatch, only earns the error a git-specific cause.
	if likelyGitRewrite(cmd) {
		tools.ReadTrackerFromContext(ctx).NoteGitRewrite()
	}

	// M2.3: Apply output size limit
	stdout := result.Stdout()
	stderr := result.Stderr()

	totalSize := len(stdout) + len(stderr)
	if totalSize > BashMaxOutputBytes {
		// Truncate output to fit within limit
		stdout = truncateOutput(stdout, BashMaxOutputBytes)
		stderr = truncateOutput(stderr, BashMaxOutputBytes-len(stdout))
	}

	output := &BashOutput{
		Stdout:   stdout,
		Stderr:   stderr,
		ExitCode: result.ExitCode(),
	}
	if result.TimedOut() {
		output.TimedOut = true
		output.DurationSeconds = result.Duration().Seconds()
	} else if ctx.Err() == nil {
		// A timeout kills the group ourselves and a parent cancel (Ctrl-C)
		// does too; only a signal with ctx still live came from outside.
		output.Signal = result.Signal()
	}
	data, _ := json.Marshal(output)
	res := models.ToolResult{CallID: call.ID, ToolName: call.Name, Content: string(data)}
	if result.TimedOut() {
		// Status makes the failure legible to the circuit-breaker, the provider
		// (is_error) and the UI; Error carries the explanation, since
		// toolMessageContent shows Error INSTEAD OF Content — so it has to hold
		// the partial output too, or the model would lose it.
		res.Status = models.CallStatusFailed
		res.Error = timeoutMessage(timeout, result.Duration(), stdout, stderr)
	} else if output.Signal != "" {
		// Same reason as above: Error replaces Content in the model's view and
		// is the breaker's failure signature, so the captured output has to be
		// in it — or every death by the same signal looks like one failure.
		res.Status = models.CallStatusFailed
		res.Error = signalMessage(output.Signal, stdout, stderr)
	}
	return res, nil
}

// gitRewriteSubcommands are the git subcommands that rewrite working-tree
// files (as opposed to only moving refs or printing). Best-effort list.
var gitRewriteSubcommands = map[string]bool{
	"checkout": true, "switch": true, "restore": true, "rebase": true,
	"merge": true, "reset": true, "stash": true, "clean": true,
	"cherry-pick": true, "revert": true, "apply": true, "am": true,
	"pull": true, "filter-branch": true, "sparse-checkout": true,
}

// likelyGitRewrite reports whether cmd runs a git subcommand that rewrites
// working-tree files. Splits on shell sequencing separators (&&, ||, ;, |,
// newline) so a rewrite anywhere in the command counts, then token-parses
// each segment — not a shell grammar: a quoted "git checkout" inside a
// commit message can trip it, which only ever over-triggers the
// informational NoteGitRewrite — never a false pass.
func likelyGitRewrite(cmd string) bool {
	for _, seg := range strings.FieldsFunc(cmd, func(r rune) bool {
		return r == '\n' || r == ';' || r == '|' || r == '&'
	}) {
		if gitRewriteSegment(seg) {
			return true
		}
	}
	return false
}

// gitGlobalFlagValues are git's global flags that take a separate value token;
// the value must not be mistaken for the subcommand (git -C elsewhere status).
var gitGlobalFlagValues = map[string]bool{
	"-C": true, "-c": true, "--git-dir": true, "--work-tree": true,
	"--namespace": true, "--exec-path": true,
}

func gitRewriteSegment(seg string) bool {
	fields := strings.Fields(seg)
	gitAt := -1
	for i, f := range fields {
		if f == "git" {
			gitAt = i
			break
		}
	}
	if gitAt < 0 {
		return false
	}
	skipValue := false
	for _, f := range fields[gitAt+1:] {
		if skipValue {
			skipValue = false
			continue
		}
		if strings.HasPrefix(f, "-") {
			if gitGlobalFlagValues[f] {
				skipValue = true
			}
			continue
		}
		return gitRewriteSubcommands[f]
	}
	return false
}

// timeoutMessage explains a killed command to the model.
//
// A silent hang is the worst case for an agent: exit code -1 is also what
// "failed to start" looks like, and with no output there is nothing to reason
// about, so the model's only obvious move is to run it again — 8 times, 120s
// apiece, in session 20260812_093415_fc6e. The message therefore states what
// happened, that re-running verbatim will most likely hang again, and what
// the actual alternatives are. Empty output is not proof of a silent hang,
// though: the kill takes the whole process group, a piped tail/head with it,
// and whatever it had buffered.
func timeoutMessage(limit, elapsed time.Duration, stdout, stderr string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "command TIMED OUT after %.0fs (limit %.0fs) and its process group was killed.",
		elapsed.Seconds(), limit.Seconds())

	partial := strings.TrimSpace(stdout + "\n" + stderr)
	if partial == "" {
		b.WriteString(" It produced NO output at all before the kill, so there is nothing to inspect." +
			" If it ran through a pipe (cmd | tail / head / more), the output was buffered there and died with the kill — that is not evidence of no progress;" +
				" for long tasks redirect to a log (cmd > log 2>&1; echo exit=$?) so the output survives the kill and exit=$? records the real status, then inspect the log — a plain `&` or `nohup ... &` background job does not outlive this call (use `setsid nohup cmd > log 2>&1 < /dev/null &` on Linux to detach)." +
			" Re-running it unchanged will most likely hang the same way, so do something different: raise the timeout, run a narrower subset," +
			" add a flag that makes it non-interactive or more verbose," +
			" or check whether it is waiting on something unavailable (network, a prompt, a lock).")
	} else {
		b.WriteString(" Output captured before the kill (incomplete):\n")
		b.WriteString(partial)
	}
	return b.String()
}

// signalMessage explains a command whose process was killed by a signal
// instead of exiting, with the output captured before the kill — the same
// reason as timeoutMessage. Only SIGKILL/SIGTERM point at an outside cause:
// the OOM killer, or a pkill -f whose pattern matched this very shell
// (`sh -c "pkill -f name"` carries "name" in its command line). Where sh
// execs a single command (bash as /bin/sh, macOS) an abort or segfault of
// the command itself lands here too, and sending that to dmesg misleads.
func signalMessage(signal, stdout, stderr string) string {
	var b strings.Builder
	switch signal {
	case "signal: killed", "signal: terminated":
		fmt.Fprintf(&b, "The command's process was killed by a signal instead of exiting (process state: %q), so exit code -1 is not its own result"+
			" — something outside the command killed it: usually the OOM killer (check `dmesg | tail`),"+
			" or a pkill/killall whose pattern matched this very command's shell: `sh -c \"pkill -f name\"` carries \"name\" in its command line, so pkill kills the shell running it."+
			" Use `pkill -f '[n]ame'` or kill by PID instead.", signal)
	default:
		fmt.Fprintf(&b, "The command's process died with %q instead of exiting, so exit code -1 is not its own result"+
			" — this is most likely the command itself crashing (a failed assertion, a segfault, an abort); its output below usually carries the stack trace.", signal)
	}
	if partial := strings.TrimSpace(stdout + "\n" + stderr); partial != "" {
		b.WriteString(" Output captured before the kill (incomplete):\n")
		b.WriteString(partial)
	}
	return b.String()
}

type BashOutput struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
	// TimedOut distinguishes "killed for running too long" from an exit code
	// of -1 for any other reason. DurationSeconds is only set alongside it.
	TimedOut        bool    `json:"timed_out,omitempty"`
	DurationSeconds float64 `json:"duration_seconds,omitempty"`
	// Signal is os.ProcessState's wording ("signal: killed") when a process
	// outside the command's own flow killed it; set only when it was neither
	// our timeout nor a parent cancel.
	Signal string `json:"signal,omitempty"`
}

// truncateOutput truncates output to fit within maxBytes, preserving head 70% and tail 30%
func truncateOutput(output string, maxBytes int) string {
	if len(output) <= maxBytes {
		return output
	}

	// Reserve space for truncation message
	truncationMsg := "\n... (output truncated)"
	msgSize := len(truncationMsg)
	if maxBytes <= msgSize {
		return output[:maxBytes]
	}

	availableBytes := maxBytes - msgSize
	headSize := int(float64(availableBytes) * 0.7) // 70% for head
	tailSize := availableBytes - headSize          // 30% for tail

	if len(output) > headSize+tailSize {
		return output[:headSize] + truncationMsg + output[len(output)-tailSize:]
	}

	// If output is smaller than expected, just truncate to maxBytes
	return output[:maxBytes-msgSize] + truncationMsg
}

func BashTool() models.Tool {
	return models.Tool{
		Name: "bash",
		Description: "Execute shell commands for building, running, testing, package managers, git, and any task without a dedicated tool. Do NOT use bash for file operations — the dedicated file tools are more reliable in the sandbox. Output is limited to 50KB to prevent context overflow; large outputs are truncated with head 70% + tail 30% preserved. Returns stdout, stderr, and exit code as JSON." +
			" Commands run under POSIX `sh -c` (dash on Debian/Ubuntu): no PIPESTATUS, pipefail, disown, arrays or floating-point arithmetic;" +
			" a pipeline's exit code is its last stage's, so `cmd | tail` reports success whatever cmd did — for long tasks use `cmd > log 2>&1; echo exit=$?` so the output survives a timeout and the real status is recorded, then inspect the log." +
			" Each command runs in its own process group and the whole group is SIGKILLed when the command exits or times out — plain `nohup cmd &` stays in that group and dies silently; to keep a background process alive past this call (on Linux), detach it into a new session with `setsid nohup cmd > log 2>&1 < /dev/null &`.",
		Groups: []string{"builtin"},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{"type": "string", "description": "Shell command to execute"},
				"timeout": map[string]any{"type": "number", "description": "Timeout in seconds (default 300)"},
			},
			"required": []any{"command"},
		},
		Handler: BashHandler,
	}
}

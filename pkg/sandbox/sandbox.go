// Package sandbox provides isolated command execution and workspace-bound file access.
package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	helperEnvEnabled    = "DEEPAI_SANDBOX_HELPER"
	helperEnvBackend    = "DEEPAI_SANDBOX_BACKEND"
	helperEnvDir        = "DEEPAI_SANDBOX_DIR"
	helperEnvCmd        = "DEEPAI_SANDBOX_CMD"
	defaultTimeout      = 5 * time.Minute
	defaultCleanupDelay = 250 * time.Millisecond
)

type backend string

const (
	backendDirect   backend = "direct"
	backendBwrap    backend = "bwrap"
	backendLandlock backend = "landlock"
)

type Config struct {
	Timeout      time.Duration
	MaxInstances int
	CleanupDelay time.Duration
}

type TimeoutError struct {
	Duration time.Duration
	Message  string
}

func (e *TimeoutError) Error() string {
	if e == nil {
		return ""
	}
	if strings.TrimSpace(e.Message) != "" {
		return fmt.Sprintf("%s after %s", e.Message, e.Duration)
	}
	return fmt.Sprintf("sandbox timed out after %s", e.Duration)
}

// Sandbox isolates commands and files inside a per-session directory.
type Sandbox struct {
	sessionDir string
	// owned is true only when this Sandbox created sessionDir. Close removes
	// the directory only when it owns it, so a pre-existing directory (e.g. a
	// project's own ./cli folder reused as a session dir) is never deleted.
	owned     bool
	processes []*os.Process

	mu      sync.Mutex
	backend backend
	cfg     Config
}

func init() {
	if os.Getenv(helperEnvEnabled) != "1" {
		return
	}
	os.Exit(runHelper())
}

// New creates a session directory below baseDir and selects the best available backend.
func New(sessionID string, baseDir string) (*Sandbox, error) {
	return NewWithConfig(sessionID, baseDir, Config{})
}

// NewWithConfig creates a session directory below baseDir and applies sandbox settings.
func NewWithConfig(sessionID string, baseDir string, cfg Config) (*Sandbox, error) {
	sessionID = strings.TrimSpace(sessionID)
	baseDir = strings.TrimSpace(baseDir)
	if sessionID == "" {
		return nil, errors.New("sessionID is required")
	}
	if baseDir == "" {
		return nil, errors.New("baseDir is required")
	}

	sessionDir := filepath.Join(baseDir, sessionID)

	// Only take ownership (and thus delete-on-close rights) when we create the
	// directory ourselves. Reusing a pre-existing directory and removing it on
	// Close would destroy whatever the user already had there.
	owned := true
	if _, statErr := os.Stat(sessionDir); statErr == nil {
		owned = false
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("stat session directory: %w", statErr)
	}

	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		return nil, fmt.Errorf("create session directory: %w", err)
	}

	sb := &Sandbox{
		sessionDir: sessionDir,
		owned:      owned,
		backend:    backendDirect,
		cfg:        normalizeConfig(cfg),
	}
	sb.detectBackend(sessionID)
	return sb, nil
}

// NewSession creates a fresh, uniquely-named session directory under baseDir
// and selects the best available backend. Unlike New, it never reuses an
// existing path, so Close can always remove it without risking user data.
// Prefer this for interactive sessions whose baseDir lives in the user's
// workspace or any location that may contain unrelated files.
func NewSession(baseDir string, cfg Config) (*Sandbox, error) {
	baseDir = strings.TrimSpace(baseDir)
	if baseDir == "" {
		return nil, errors.New("baseDir is required")
	}
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return nil, fmt.Errorf("create sandbox base directory: %w", err)
	}
	sessionDir, err := os.MkdirTemp(baseDir, "session-")
	if err != nil {
		return nil, fmt.Errorf("create session directory: %w", err)
	}

	sb := &Sandbox{
		sessionDir: sessionDir,
		owned:      true,
		backend:    backendDirect,
		cfg:        normalizeConfig(cfg),
	}
	sb.detectBackend(filepath.Base(sessionDir))
	return sb, nil
}

// detectBackend selects the strongest available isolation backend for the
// session directory, falling back to direct execution.
func (s *Sandbox) detectBackend(session string) {
	if CheckLandlockAvailable() {
		slog.Info("landlock is available, using landlock sandbox backend", "session", session)
		if err := probeLandlock(s.sessionDir); err == nil {
			s.backend = backendLandlock
			return
		}
	}
	if probeBubblewrap(s.sessionDir) == nil {
		s.backend = backendBwrap
	}
}

// Exec executes a shell command inside the sandbox backend.
func (s *Sandbox) Exec(ctx context.Context, cmd string, timeout time.Duration) (*Result, error) {
	if s == nil {
		return nil, errors.New("sandbox is nil")
	}
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return nil, errors.New("cmd is required")
	}
	if timeout <= 0 {
		timeout = s.cfg.Timeout
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	started := time.Now()
	exePath, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve helper executable: %w", err)
	}

	command := exec.CommandContext(runCtx, exePath)
	command.Dir = s.sessionDir
	setProcessGroup(command)
	command.Env = append(os.Environ(),
		helperEnvEnabled+"=1",
		helperEnvBackend+"="+string(s.backend),
		helperEnvDir+"="+s.sessionDir,
		helperEnvCmd+"="+cmd,
	)

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr

	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("start sandbox command: %w", err)
	}

	s.trackProcess(command.Process)
	defer s.untrackProcess(command.Process)

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- command.Wait()
	}()

	var waitErr error
	select {
	case waitErr = <-waitDone:
	case <-runCtx.Done():
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			slog.Warn("sandbox timeout", "session", filepath.Base(s.sessionDir), "timeout", timeout, "cmd", cmd)
		}
		s.forceKill(command.Process)
		waitErr = s.waitAfterKill(waitDone)
	}

	result := &Result{
		stdout:   stdout.String(),
		stderr:   stderr.String(),
		exitCode: exitCode(command.ProcessState, waitErr),
		duration: time.Since(started),
		signal:   processSignal(command.ProcessState),
	}

	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		timeoutErr := &TimeoutError{
			Duration: timeout,
			Message:  "sandbox execution timed out",
		}
		result.err = timeoutErr
		return result, timeoutErr
	}

	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) {
		result.err = waitErr
		return result, waitErr
	}

	if waitErr != nil {
		result.err = waitErr
	}

	return result, nil
}

// WriteFile writes data under the sandbox session directory.
func (s *Sandbox) WriteFile(path string, data []byte) error {
	resolved, err := s.resolvePath(path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(resolved), 0o755); err != nil {
		return fmt.Errorf("create parent directory: %w", err)
	}
	if err := os.WriteFile(resolved, data, 0o644); err != nil {
		return fmt.Errorf("write file: %w", err)
	}
	return nil
}

// ReadFile reads data from the sandbox session directory.
func (s *Sandbox) ReadFile(path string) ([]byte, error) {
	resolved, err := s.resolvePath(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}
	return data, nil
}

// Close terminates tracked processes and removes the session directory.
func (s *Sandbox) Close() error {
	if s == nil {
		return nil
	}

	s.mu.Lock()
	processes := append([]*os.Process(nil), s.processes...)
	s.processes = nil
	s.mu.Unlock()

	for _, proc := range processes {
		if proc == nil {
			continue
		}
		s.forceKill(proc)
	}

	if delay := s.cfg.CleanupDelay; delay > 0 {
		time.Sleep(delay)
	}

	// Never remove a directory we did not create: doing so would delete
	// pre-existing user data (the cause of the ctrl+c data-loss bug).
	if s.owned {
		if err := os.RemoveAll(s.sessionDir); err != nil {
			return fmt.Errorf("remove session directory: %w", err)
		}
	}
	return nil
}

// GetDir returns the sandbox session directory.
func (s *Sandbox) GetDir() string {
	if s == nil {
		return ""
	}
	return s.sessionDir
}

func (s *Sandbox) resolvePath(path string) (string, error) {
	if s == nil {
		return "", errors.New("sandbox is nil")
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("path is required")
	}

	if filepath.IsAbs(path) {
		path = strings.TrimPrefix(filepath.Clean(path), string(filepath.Separator))
	}
	resolved := filepath.Join(s.sessionDir, path)
	resolved = filepath.Clean(resolved)

	relative, err := filepath.Rel(s.sessionDir, resolved)
	if err != nil {
		return "", fmt.Errorf("resolve path: %w", err)
	}
	if relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes sandbox: %s", path)
	}
	return resolved, nil
}

func (s *Sandbox) trackProcess(proc *os.Process) {
	if proc == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.processes = append(s.processes, proc)
}

func (s *Sandbox) forceKill(proc *os.Process) {
	forceKillProcess(proc)
}

func (s *Sandbox) waitAfterKill(waitDone <-chan error) error {
	if s == nil || s.cfg.CleanupDelay <= 0 {
		return <-waitDone
	}

	select {
	case err := <-waitDone:
		return err
	case <-time.After(s.cfg.CleanupDelay):
		return context.DeadlineExceeded
	}
}

func (s *Sandbox) untrackProcess(proc *os.Process) {
	if proc == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, candidate := range s.processes {
		if candidate != nil && candidate.Pid == proc.Pid {
			s.processes = append(s.processes[:i], s.processes[i+1:]...)
			return
		}
	}
}

func exitCode(state *os.ProcessState, waitErr error) int {
	if state != nil {
		return state.ExitCode()
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

// processSignal is os.ProcessState.String() for a process that did not exit
// on its own; "" when it exited (or never started, which leaves no state).
func processSignal(state *os.ProcessState) string {
	if state == nil || state.ExitCode() >= 0 {
		return ""
	}
	return state.String()
}

func normalizeConfig(cfg Config) Config {
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.CleanupDelay <= 0 {
		cfg.CleanupDelay = defaultCleanupDelay
	}
	return cfg
}

func runHelper() int {
	dir := os.Getenv(helperEnvDir)
	cmd := os.Getenv(helperEnvCmd)
	selectedBackend := backend(os.Getenv(helperEnvBackend))

	if strings.TrimSpace(dir) == "" || strings.TrimSpace(cmd) == "" {
		_, _ = io.WriteString(os.Stderr, "sandbox helper missing configuration\n")
		return 2
	}

	if err := os.Chdir(dir); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "sandbox helper chdir: %v\n", err)
		return 2
	}

	env := helperEnv(os.Environ(), dir)

	switch selectedBackend {
	case backendLandlock:
		if err := applyLandlock(dir); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "landlock setup failed: %v\n", err)
			if hasBubblewrap() {
				return execBubblewrap(dir, cmd, env)
			}
			return execShell(cmd, env)
		}
		return execShell(cmd, env)
	case backendBwrap:
		return execBubblewrap(dir, cmd, env)
	default:
		return execShell(cmd, env)
	}
}

func execShell(command string, env []string) int {
	return execProgram("/bin/sh", []string{"/bin/sh", "-lc", command}, env)
}

func execBubblewrap(dir string, command string, env []string) int {
	args, err := bubblewrapArgs(dir, command)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "bubblewrap args: %v\n", err)
		return execShell(command, env)
	}
	return execProgram(bwrapPath, args, env)
}

func helperEnv(base []string, dir string) []string {
	filtered := make([]string, 0, len(base)+2)
	for _, entry := range base {
		if strings.HasPrefix(entry, helperEnvEnabled+"=") ||
			strings.HasPrefix(entry, helperEnvBackend+"=") ||
			strings.HasPrefix(entry, helperEnvDir+"=") ||
			strings.HasPrefix(entry, helperEnvCmd+"=") {
			continue
		}
		filtered = append(filtered, entry)
	}
	filtered = append(filtered, "HOME="+dir, "PWD="+dir)
	return filtered
}

// ExecDirect runs a command without sandbox restrictions (fallback).
func ExecDirect(ctx context.Context, cmd string, timeout time.Duration) (*Result, error) {
	return ExecDirectInDir(ctx, "", cmd, timeout)
}

// ExecDirectInDir runs a command without sandbox restrictions in dir (or the
// current process directory when dir is empty), updating PWD in the child env.
func ExecDirectInDir(ctx context.Context, dir, cmd string, timeout time.Duration) (*Result, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	execCmd := exec.CommandContext(ctx, "sh", "-c", cmd)
	if dir = strings.TrimSpace(dir); dir != "" {
		execCmd.Dir = dir
		env := os.Environ()
		updated := false
		for i, entry := range env {
			if strings.HasPrefix(entry, "PWD=") {
				env[i] = "PWD=" + dir
				updated = true
				break
			}
		}
		if !updated {
			env = append(env, "PWD="+dir)
		}
		execCmd.Env = env
	}
	setProcessGroup(execCmd)

	// When the context is cancelled (timeout), kill the whole process group
	// rather than just the direct child (sh). Because we set Setpgid=true,
	// children such as GUI apps would otherwise become orphans and keep running.
	execCmd.Cancel = func() error {
		forceKillProcess(execCmd.Process)
		return os.ErrProcessDone
	}

	// A backgrounded child (e.g. "./app & sleep 5; kill ...") inherits the
	// stdout/stderr pipe write-ends, so Wait() would block until that child
	// exits even after sh has already returned. WaitDelay bounds that wait:
	// once sh exits, Wait waits at most this long for the pipes to drain, then
	// closes them and returns. This is why the agent no longer has to wait for
	// the full command timeout when a generated script leaves a GUI app behind.
	execCmd.WaitDelay = defaultCleanupDelay

	var stdoutBuf bytes.Buffer
	var stderrBuf bytes.Buffer
	execCmd.Stdout = &stdoutBuf
	execCmd.Stderr = &stderrBuf

	if err := execCmd.Start(); err != nil {
		return NewResult("", err.Error(), -1, time.Since(start), err), nil
	}

	err := execCmd.Wait()

	// Give a background child launched via setsid time to finish execve and
	// call setsid(2) before SIGKILLing the parent's process group.
	if ctx.Err() == nil && hasShellWord(cmd, "setsid") {
		time.Sleep(detachGrace)
	}

	// Reap any lingering background children still in the process group so the
	// app window actually closes instead of hanging around until the OS reaps
	// it. Harmless when the group is already empty (kill returns ESRCH).
	forceKillProcess(execCmd.Process)

	if unisolatedBackgroundCommand(cmd) {
		if stderrBuf.Len() > 0 && !bytes.HasSuffix(stderrBuf.Bytes(), []byte("\n")) {
			stderrBuf.WriteByte('\n')
		}
		stderrBuf.WriteString(backgroundGroupKillWarning)
	}

	duration := time.Since(start)

	// Prefer the real exit status from ProcessState. ErrWaitDelay means the
	// process exited cleanly but a backgrounded child was still holding the
	// pipes open — that is expected here, not a command failure.
	exitCode := -1
	if execCmd.ProcessState != nil {
		exitCode = execCmd.ProcessState.ExitCode()
	} else if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		}
	}

	// Deadline exceeded means the kill above was ours (or an enclosing
	// deadline's), not the command exiting: report it so the caller can say so
	// instead of passing on a bare exit code of -1. A parent CANCEL (Ctrl-C)
	// yields context.Canceled and is deliberately not reported as a timeout.
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)

	return NewResult(stdoutBuf.String(), stderrBuf.String(), exitCode, duration, nil).WithTimedOut(timedOut).WithSignal(processSignal(execCmd.ProcessState)), nil
}

const detachGrace = 100 * time.Millisecond

const backgroundGroupKillWarning = "[sandbox warning] command uses background `&` / `nohup` without `setsid`: " +
	"the entire process group is SIGKILLed when this call returns, so backgrounded children are killed silently. " +
	"To keep a background process alive past this call (on Linux), detach it into a new session with `setsid nohup <cmd> > <log> 2>&1 < /dev/null &`.\n"

// unisolatedBackgroundCommand reports whether cmd appears to start a
// background job (via `nohup ... &` or a trailing `&`) without detaching via
// `setsid`. Such children stay in sh's process group and are killed by
// forceKillProcess as soon as ExecDirectInDir returns.
func unisolatedBackgroundCommand(cmd string) bool {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" || hasShellWord(trimmed, "setsid") {
		return false
	}
	if endsWithBackgroundAmpersand(trimmed) {
		return true
	}
	return hasShellWord(trimmed, "nohup") && hasBackgroundAmpersand(trimmed)
}

func hasShellWord(s, word string) bool {
	for i := 0; i <= len(s)-len(word); i++ {
		if s[i:i+len(word)] != word {
			continue
		}
		leftOK := i == 0 || isShellDelimiter(s[i-1])
		rightIdx := i + len(word)
		rightOK := rightIdx == len(s) || isShellDelimiter(s[rightIdx])
		if leftOK && rightOK {
			return true
		}
	}
	return false
}

func isShellDelimiter(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', ';', '&', '|', '(', ')':
		return true
	default:
		return false
	}
}

func endsWithBackgroundAmpersand(trimmed string) bool {
	if !strings.HasSuffix(trimmed, "&") {
		return false
	}
	if len(trimmed) >= 2 {
		prev := trimmed[len(trimmed)-2]
		if prev == '&' || prev == '>' || prev == '<' {
			return false
		}
	}
	return true
}

func hasBackgroundAmpersand(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '&' {
			continue
		}
		if i > 0 && (s[i-1] == '&' || s[i-1] == '>' || s[i-1] == '<') {
			continue
		}
		if i+1 < len(s) && (s[i+1] == '&' || s[i+1] == '>') {
			continue
		}
		return true
	}
	return false
}

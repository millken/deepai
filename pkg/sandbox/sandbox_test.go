package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSandboxCreate(t *testing.T) {
	baseDir := t.TempDir()
	sb, err := New("create", baseDir)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer sb.Close()

	info, err := os.Stat(sb.GetDir())
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("expected %s to be a directory", sb.GetDir())
	}
}

// TestSandboxClosePreservesExistingDir is the regression guard for the ctrl+c
// data-loss bug: when the session directory already exists (e.g. a project's
// own ./cli folder), Close must NOT delete it or its contents.
func TestSandboxClosePreservesExistingDir(t *testing.T) {
	baseDir := t.TempDir()
	sessionDir := filepath.Join(baseDir, "cli")
	if err := os.MkdirAll(filepath.Join(sessionDir, "internal"), 0o755); err != nil {
		t.Fatalf("setup MkdirAll() error = %v", err)
	}
	userFile := filepath.Join(sessionDir, "main.go")
	if err := os.WriteFile(userFile, []byte("user code"), 0o644); err != nil {
		t.Fatalf("setup WriteFile() error = %v", err)
	}

	sb, err := New("cli", baseDir)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if err := sb.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	if _, err := os.Stat(userFile); err != nil {
		t.Fatalf("pre-existing user file was deleted on Close: %v", err)
	}
}

// TestNewSessionClosesOwnDir verifies NewSession creates a unique, owned
// directory under the base and removes only that directory on Close, leaving
// the base (and any sibling content) intact.
func TestNewSessionClosesOwnDir(t *testing.T) {
	baseDir := t.TempDir()
	sibling := filepath.Join(baseDir, "keep.txt")
	if err := os.WriteFile(sibling, []byte("keep"), 0o644); err != nil {
		t.Fatalf("setup WriteFile() error = %v", err)
	}

	sb, err := NewSession(baseDir, Config{})
	if err != nil {
		t.Fatalf("NewSession() error = %v", err)
	}
	sessionDir := sb.GetDir()
	if filepath.Dir(sessionDir) != filepath.Clean(baseDir) {
		t.Fatalf("session dir %q is not under base %q", sessionDir, baseDir)
	}
	if _, err := os.Stat(sessionDir); err != nil {
		t.Fatalf("session dir not created: %v", err)
	}

	if err := sb.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if _, err := os.Stat(sessionDir); !os.IsNotExist(err) {
		t.Fatalf("owned session dir not removed on Close: err = %v", err)
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("sibling content under base was deleted: %v", err)
	}
}

func TestSandboxExec(t *testing.T) {
	baseDir := t.TempDir()
	sb, err := New("exec", baseDir)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer sb.Close()

	result, err := sb.Exec(context.Background(), "echo hello", 5*time.Second)
	if err != nil {
		t.Fatalf("Exec() error = %v", err)
	}
	if got := strings.TrimSpace(result.Stdout()); got != "hello" {
		t.Fatalf("stdout = %q, want hello", got)
	}
	if result.ExitCode() != 0 {
		t.Fatalf("exit code = %d, want 0", result.ExitCode())
	}
}

func TestSandboxWriteRead(t *testing.T) {
	baseDir := t.TempDir()
	sb, err := New("files", baseDir)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer sb.Close()

	path := filepath.Join("nested", "message.txt")
	want := []byte("sandbox data")
	if err := sb.WriteFile(path, want); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	got, err := sb.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("ReadFile() = %q, want %q", string(got), string(want))
	}
}

func TestSandboxTimeout(t *testing.T) {
	baseDir := t.TempDir()
	sb, err := New("timeout", baseDir)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer sb.Close()

	result, err := sb.Exec(context.Background(), "sleep 2", 200*time.Millisecond)
	if err == nil {
		t.Fatal("Exec() error = nil, want timeout")
	}
	if result == nil {
		t.Fatal("Exec() result = nil")
	}
	if result.Error() == nil {
		t.Fatal("result.Error() = nil, want timeout")
	}
	var timeoutErr *TimeoutError
	if !errors.As(err, &timeoutErr) {
		t.Fatalf("Exec() error = %T, want *TimeoutError", err)
	}
}

func TestExecDirectTimeout(t *testing.T) {
	result, err := ExecDirect(context.Background(), "sleep 1", 50*time.Millisecond)
	if err != nil {
		t.Fatalf("ExecDirect() error = %v", err)
	}
	if result == nil {
		t.Fatal("ExecDirect() result = nil")
	}
	if result.ExitCode() == 0 {
		t.Fatal("ExecDirect() exit code = 0, want non-zero timeout exit")
	}
}

// TestExecDirectSignalDeath: a killed process reports -1, the same value as
// "failed to start"; Signal() carries os.ProcessState's wording so callers
// can tell them apart and say what ended it.
func TestExecDirectSignalDeath(t *testing.T) {
	result, err := ExecDirect(context.Background(), "kill -9 $$", 10*time.Second)
	if err != nil {
		t.Fatalf("ExecDirect() error = %v", err)
	}
	if result.ExitCode() != -1 {
		t.Fatalf("ExecDirect() exit code = %d, want -1", result.ExitCode())
	}
	if result.TimedOut() {
		t.Fatal("ExecDirect() reported a self-kill as a timeout")
	}
	if got := result.Signal(); got != "signal: killed" {
		t.Fatalf("ExecDirect() signal = %q, want %q", got, "signal: killed")
	}

	normal, err := ExecDirect(context.Background(), "exit 3", 10*time.Second)
	if err != nil {
		t.Fatalf("ExecDirect(exit 3) error = %v", err)
	}
	if got := normal.Signal(); got != "" {
		t.Fatalf("ExecDirect() signal = %q for a normal exit, want empty", got)
	}
}

// TestExecDirectBackgroundChildDoesNotBlock verifies that a command which
// leaves a long-lived background child holding the stdout/stderr pipes (the
// classic "./app & sleep N; kill ..." pattern used to smoke-test GUI apps) does
// not keep ExecDirect blocked for the full timeout. The foreground shell exits
// quickly; ExecDirect must return shortly after rather than waiting on the
// orphaned child's inherited pipe fds.
func TestExecDirectBackgroundChildDoesNotBlock(t *testing.T) {
	start := time.Now()
	// Background child sleeps far longer than the foreground script and the
	// generous timeout, so any blocking on its inherited pipe would be obvious.
	result, err := ExecDirect(context.Background(), "sleep 30 & echo started", 10*time.Second)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ExecDirect() error = %v", err)
	}
	if result == nil {
		t.Fatal("ExecDirect() result = nil")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("ExecDirect() blocked %v on orphaned background child, want prompt return", elapsed)
	}
	if result.ExitCode() != 0 {
		t.Fatalf("ExecDirect() exit code = %d, want 0", result.ExitCode())
	}
	if !strings.Contains(result.Stdout(), "started") {
		t.Fatalf("ExecDirect() stdout = %q, want it to contain %q", result.Stdout(), "started")
	}
	if strings.Contains(result.Stderr(), "setsid") {
		t.Fatalf("ExecDirect() stderr unexpectedly warned for non-trailing background smoke test: %q", result.Stderr())
	}
}

func TestUnisolatedBackgroundCommand(t *testing.T) {
	cases := []struct {
		cmd  string
		want bool
	}{
		{cmd: "nohup sleep 600 > /tmp/run.log 2>&1 &", want: true},
		{cmd: "nohup sleep 600 & echo $!", want: true},
		{cmd: "sleep 10 &", want: true},
		{cmd: "cmd > /tmp/run.log 2>&1 &  ", want: true},
		{cmd: "setsid nohup sleep 600 > /tmp/run.log 2>&1 < /dev/null &", want: false},
		{cmd: "setsid sleep 10 &", want: false},
		{cmd: "sleep 30 & echo started", want: false},
		{cmd: "echo ok 2>&1", want: false},
		{cmd: "echo a && echo b", want: false},
		{cmd: "", want: false},
	}
	for _, tc := range cases {
		if got := unisolatedBackgroundCommand(tc.cmd); got != tc.want {
			t.Errorf("unisolatedBackgroundCommand(%q) = %v, want %v", tc.cmd, got, tc.want)
		}
	}
}

func TestExecDirectWarnsOnUnisolatedBackground(t *testing.T) {
	result, err := ExecDirect(context.Background(), "nohup sleep 1 >/dev/null 2>&1 &", 5*time.Second)
	if err != nil {
		t.Fatalf("ExecDirect() error = %v", err)
	}
	if !strings.Contains(result.Stderr(), "setsid") {
		t.Fatalf("ExecDirect() stderr = %q, want setsid warning", result.Stderr())
	}

	okResult, err := ExecDirect(context.Background(), "echo hello 2>&1", 5*time.Second)
	if err != nil {
		t.Fatalf("ExecDirect(echo) error = %v", err)
	}
	if strings.Contains(okResult.Stderr(), "setsid") {
		t.Fatalf("ExecDirect(echo) stderr = %q, did not expect setsid warning", okResult.Stderr())
	}
}

func TestExecDirectSetsidDetachGrace(t *testing.T) {
	start := time.Now()
	// Even though `true` exits immediately, mentioning `setsid` must hold off
	// forceKillProcess for at least detachGrace so a detached child has time to
	// finish execve + setsid(2).
	result, err := ExecDirect(context.Background(), "true setsid", 5*time.Second)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ExecDirect() error = %v", err)
	}
	if result.ExitCode() != 0 {
		t.Fatalf("ExecDirect() exit code = %d, want 0", result.ExitCode())
	}
	if elapsed < detachGrace {
		t.Fatalf("ExecDirect() returned in %v, want >= %v detach grace", elapsed, detachGrace)
	}
}

func TestExecDirectSetsidBackgroundSurvives(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid binary not available on this OS")
	}
	dir := t.TempDir()
	for i := 0; i < 5; i++ {
		marker := filepath.Join(dir, fmt.Sprintf("marker-%d", i))
		cmd := fmt.Sprintf("setsid nohup sh -c 'sleep 0.25; echo ok > %q' > /dev/null 2>&1 < /dev/null &", marker)
		result, err := ExecDirect(context.Background(), cmd, 5*time.Second)
		if err != nil {
			t.Fatalf("iteration %d: ExecDirect() error = %v", i, err)
		}
		if result.ExitCode() != 0 {
			t.Fatalf("iteration %d: exit code = %d, stderr = %q", i, result.ExitCode(), result.Stderr())
		}
		if strings.Contains(result.Stderr(), "setsid") {
			t.Fatalf("iteration %d: unexpected setsid warning in stderr: %q", i, result.Stderr())
		}
		deadline := time.Now().Add(2 * time.Second)
		var data []byte
		for time.Now().Before(deadline) {
			data, err = os.ReadFile(marker)
			if err == nil && strings.TrimSpace(string(data)) == "ok" {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if err != nil || strings.TrimSpace(string(data)) != "ok" {
			t.Fatalf("iteration %d: detached setsid child did not survive (err=%v, data=%q)", i, err, string(data))
		}
	}
}

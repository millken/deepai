//go:build !windows

package main

import (
	"context"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/millken/deepai/pkg/bot"
)

type noopDaemonRuntime struct{}

func (noopDaemonRuntime) Info() bot.Info                                   { return bot.Info{DefaultModel: "m"} }
func (noopDaemonRuntime) DefaultModel() string                             { return "m" }
func (noopDaemonRuntime) HasModel(string) bool                             { return true }
func (noopDaemonRuntime) NewConversation(string) (bot.Conversation, error) { return nil, nil }

// TestDaemonPIDReuseDoesNotBlockStartOrKillUnrelatedProcess verifies Issue #3:
// a stale state file whose PID was recycled by an unrelated OS process is
// pruned instead of blocking `start` or receiving SIGTERM from `stop`, while a
// live instance with matching /healthz (pid + instance_id) is recognized.
func TestDaemonPIDReuseDoesNotBlockStartOrKillUnrelatedProcess(t *testing.T) {
	testBotHome := filepath.Join(t.TempDir(), "bot")
	origBotHomeFn := botHomeFn
	botHomeFn = func() string { return testBotHome }
	t.Cleanup(func() { botHomeFn = origBotHomeFn })

	workDir, err := resolveCanonicalWorkDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Spawn a harmless non-deepai process (`sleep 30`) to simulate OS PID reuse
	// after a crash or host reboot.
	innocent := exec.Command("sleep", "30")
	if err := innocent.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	reusedPID := innocent.Process.Pid
	t.Cleanup(func() {
		_ = innocent.Process.Kill()
		_ = innocent.Wait()
	})

	if !processAlive(reusedPID) {
		t.Fatalf("expected sleep pid %d to be alive", reusedPID)
	}

	stale := daemonState{
		PID:        reusedPID,
		InstanceID: "inst_crashed_before_reboot",
		Addr:       "127.0.0.1:1", // unreachable port
		StartedAt:  time.Now().UTC().Add(-1 * time.Hour),
		WorkDir:    workDir,
	}
	if err := writeJSONAtomic(workdirStateFile(workDir), stale); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(stateFile(), stale); err != nil {
		t.Fatal(err)
	}

	if daemonAlive(stale) {
		t.Fatalf("daemonAlive reported true for unrelated sleep process pid %d", reusedPID)
	}

	// runningStateInExactWorkDir must prune the stale file rather than blocking `start`.
	if _, err := runningStateInExactWorkDir(workDir); err == nil {
		t.Fatalf("expected runningStateInExactWorkDir to treat reused PID %d as not running", reusedPID)
	}
	if _, err := os.Stat(workdirStateFile(workDir)); !os.IsNotExist(err) {
		t.Fatalf("expected stale workdir state file to be removed, stat err=%v", err)
	}

	// Re-seed stale state and invoke `deepai-bot stop -w <workDir>`: it MUST NOT
	// send SIGTERM to the innocent `sleep` process.
	if err := writeJSONAtomic(workdirStateFile(workDir), stale); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(stateFile(), stale); err != nil {
		t.Fatal(err)
	}
	stopCmd := newStopCmd()
	stopCmd.SilenceUsage = true
	stopCmd.SilenceErrors = true
	stopCmd.SetArgs([]string{"-w", workDir})
	if err := stopCmd.ExecuteContext(context.Background()); err == nil {
		t.Fatalf("expected stop command to report daemon not running for reused PID")
	}
	// Give the OS a moment in case an erroneous signal was delivered.
	time.Sleep(50 * time.Millisecond)
	if !processAlive(reusedPID) {
		t.Fatalf("stop command killed unrelated process pid %d!", reusedPID)
	}

	// Now start an in-process bot.Server exposing /healthz with InstanceID and
	// verify matching vs mismatched instance_id detection.
	mgr, err := bot.NewManager(bot.Options{Runtime: noopDaemonRuntime{}, IdleTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close(context.Background())

	ts := httptest.NewServer(bot.NewServer(bot.ServerOptions{
		Manager:    mgr,
		InstanceID: "inst_live_abc",
	}))
	defer ts.Close()
	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}

	liveState := daemonState{
		PID:        os.Getpid(),
		InstanceID: "inst_live_abc",
		Addr:       u.Host,
		StartedAt:  time.Now().UTC(),
		WorkDir:    workDir,
	}
	if !daemonAlive(liveState) {
		t.Fatalf("expected daemonAlive=true for live /healthz instance")
	}

	mismatchedInstance := liveState
	mismatchedInstance.InstanceID = "inst_previous_incarnation"
	if daemonAlive(mismatchedInstance) {
		t.Fatalf("expected daemonAlive=false when /healthz instance_id mismatches state file")
	}
}

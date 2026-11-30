//go:build !darwin && !linux && !windows

package main

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// processMatchesDaemon is the fallback on platforms without native sysctl,
// procfs, or Win32 process inspection: verify the process name via `ps` when
// available, and otherwise degrade gracefully to OS liveness rather than
// falsely declaring long-running daemons dead when /healthz is unavailable.
func processMatchesDaemon(pid int, _ time.Time) bool {
	if pid <= 0 || !processAlive(pid) {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	if err == nil {
		comm := strings.ToLower(strings.TrimSpace(string(out)))
		if comm != "" {
			return strings.Contains(comm, "deepai")
		}
	}
	return true
}

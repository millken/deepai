//go:build linux

package main

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// processMatchesDaemon verifies via procfs that pid belongs to a deepai process
// started around or before startedAt, guarding against PID reuse across crashes
// or host reboots.
func processMatchesDaemon(pid int, startedAt time.Time) bool {
	if pid <= 0 {
		return false
	}
	procDir := fmt.Sprintf("/proc/%d", pid)
	if fi, err := os.Stat(procDir); err != nil {
		return false
	} else if !startedAt.IsZero() && fi.ModTime().After(startedAt.Add(10*time.Second)) {
		return false
	}
	if raw, err := os.ReadFile(procDir + "/comm"); err == nil {
		comm := strings.ToLower(strings.TrimSpace(string(raw)))
		if comm != "" {
			return strings.Contains(comm, "deepai")
		}
	}
	if raw, err := os.ReadFile(procDir + "/cmdline"); err == nil {
		cmdline := strings.ToLower(string(raw))
		return strings.Contains(cmdline, "deepai")
	}
	return false
}

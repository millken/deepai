//go:build !darwin && !linux

package main

import "time"

// processMatchesDaemon is the fallback when /healthz did not respond on
// platforms without sysctl/procfs inspection: allow only a brief startup/shutdown
// grace window around startedAt.
func processMatchesDaemon(pid int, startedAt time.Time) bool {
	if pid <= 0 {
		return false
	}
	if !startedAt.IsZero() && time.Since(startedAt) < 10*time.Second {
		return true
	}
	return false
}

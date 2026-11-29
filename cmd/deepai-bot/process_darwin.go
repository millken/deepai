//go:build darwin

package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// processMatchesDaemon verifies via XNU sysctl(kern.proc.pid + kern.procargs2)
// that pid belongs to a deepai process started no later than startedAt (+5s
// skew tolerance), guarding start/stop/status against PID reuse after crashes
// or host reboots.
func processMatchesDaemon(pid int, startedAt time.Time) bool {
	if pid <= 0 {
		return false
	}
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(k.Proc.P_pid) != pid {
		return false
	}
	procStart := time.Unix(int64(k.Proc.P_starttime.Sec), int64(k.Proc.P_starttime.Usec)*1000)
	if !startedAt.IsZero() && procStart.After(startedAt.Add(5*time.Second)) {
		return false
	}
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(raw) <= 4 {
		return false
	}
	rest := raw[4:]
	if nul := bytes.IndexByte(rest, 0); nul >= 0 {
		rest = rest[:nul]
	}
	exeBase := strings.ToLower(strings.TrimSpace(filepath.Base(string(rest))))
	if exeBase == "" {
		return false
	}
	return strings.Contains(exeBase, "deepai")
}

//go:build windows

package main

import (
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

// processMatchesDaemon verifies via Windows process handles that pid belongs
// to a deepai executable created no later than startedAt (+5s skew tolerance),
// guarding start/stop/status against PID reuse after crashes or reboots.
func processMatchesDaemon(pid int, startedAt time.Time) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)

	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return false
	}
	procStart := time.Unix(0, creation.Nanoseconds())
	if !startedAt.IsZero() && procStart.After(startedAt.Add(5*time.Second)) {
		return false
	}

	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return false
	}
	exeBase := strings.ToLower(strings.TrimSpace(filepath.Base(windows.UTF16ToString(buf[:size]))))
	if exeBase == "" {
		return false
	}
	return strings.Contains(exeBase, "deepai")
}

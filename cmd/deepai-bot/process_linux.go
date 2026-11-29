//go:build linux

package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"
)

func linuxClkTck() int64 {
	raw, err := os.ReadFile("/proc/self/auxv")
	if err != nil {
		return linuxDefaultHz
	}
	return parseLinuxAuxvClkTck(raw, int(unsafe.Sizeof(uintptr(0))), binary.NativeEndian)
}

// processMatchesDaemon verifies via procfs (/proc/<pid>/stat starttime + /proc/stat
// btime and /proc/<pid>/comm|/cmdline) that pid belongs to a deepai process started
// no later than startedAt (+5s skew tolerance), guarding against PID reuse across
// crashes or host reboots without relying on mutable /proc/<pid> directory mtime.
func processMatchesDaemon(pid int, startedAt time.Time) bool {
	if pid <= 0 {
		return false
	}
	procDir := fmt.Sprintf("/proc/%d", pid)
	procStat, err := os.ReadFile(procDir + "/stat")
	if err != nil {
		return false
	}
	sysStat, err := os.ReadFile("/proc/stat")
	if err != nil {
		return false
	}
	procStart, statComm, err := parseLinuxProcStartTime(string(procStat), string(sysStat), linuxClkTck())
	if err != nil {
		return false
	}
	if !startedAt.IsZero() && procStart.After(startedAt.Add(5*time.Second)) {
		return false
	}
	if raw, err := os.ReadFile(procDir + "/comm"); err == nil {
		comm := strings.ToLower(strings.TrimSpace(string(raw)))
		if comm != "" {
			return strings.Contains(comm, "deepai")
		}
	}
	if raw, err := os.ReadFile(procDir + "/cmdline"); err == nil && len(raw) > 0 {
		if nul := bytes.IndexByte(raw, 0); nul >= 0 {
			raw = raw[:nul]
		}
		exeBase := strings.ToLower(strings.TrimSpace(filepath.Base(string(raw))))
		if exeBase != "" {
			return strings.Contains(exeBase, "deepai")
		}
	}
	if statComm != "" {
		return strings.Contains(strings.ToLower(statComm), "deepai")
	}
	return false
}

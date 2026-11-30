package main

import (
	"encoding/binary"
	"errors"
	"strconv"
	"strings"
	"time"
)

const (
	linuxAuxvATNull   = 0
	linuxAuxvATClkTck = 17
	linuxDefaultHz    = 100
)

// parseLinuxAuxvClkTck extracts AT_CLKTCK (USER_HZ) from raw /proc/self/auxv
// bytes for a process with pointer size ptrSize (4 or 8 bytes). Falls back to
// 100 Hz when absent or malformed.
func parseLinuxAuxvClkTck(auxv []byte, ptrSize int, byteOrder binary.ByteOrder) int64 {
	if byteOrder == nil || (ptrSize != 4 && ptrSize != 8) {
		return linuxDefaultHz
	}
	step := ptrSize * 2
	for off := 0; off+step <= len(auxv); off += step {
		var tag, val uint64
		if ptrSize == 8 {
			tag = byteOrder.Uint64(auxv[off : off+8])
			val = byteOrder.Uint64(auxv[off+8 : off+16])
		} else {
			tag = uint64(byteOrder.Uint32(auxv[off : off+4]))
			val = uint64(byteOrder.Uint32(auxv[off+4 : off+8]))
		}
		if tag == linuxAuxvATNull {
			break
		}
		if tag == linuxAuxvATClkTck && val > 0 {
			return int64(val)
		}
	}
	return linuxDefaultHz
}

// parseLinuxProcStartTime computes a Linux process's immutable start timestamp
// from /proc/<pid>/stat field 22 (starttime in clock ticks since system boot)
// and /proc/stat's btime line, avoiding reliance on /proc/<pid> directory mtime.
func parseLinuxProcStartTime(procStat, systemStat string, clkTck int64) (time.Time, string, error) {
	openParen := strings.IndexByte(procStat, '(')
	closeParen := strings.LastIndexByte(procStat, ')')
	if openParen < 0 || closeParen <= openParen {
		return time.Time{}, "", errors.New("malformed /proc/<pid>/stat: missing comm")
	}
	comm := strings.TrimSpace(procStat[openParen+1 : closeParen])
	fields := strings.Fields(procStat[closeParen+1:])
	// After field 2 "(comm)", fields[0] is field 3 (state), so field 22
	// (starttime) is at index 19.
	if len(fields) <= 19 {
		return time.Time{}, comm, errors.New("malformed /proc/<pid>/stat: too few fields")
	}
	startTicks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return time.Time{}, comm, err
	}

	var btimeSec int64
	foundBtime := false
	for _, line := range strings.Split(systemStat, "\n") {
		if strings.HasPrefix(line, "btime ") {
			parts := strings.Fields(line)
			if len(parts) >= 2 {
				if v, err := strconv.ParseInt(parts[1], 10, 64); err == nil {
					btimeSec = v
					foundBtime = true
					break
				}
			}
		}
	}
	if !foundBtime {
		return time.Time{}, comm, errors.New("missing btime in /proc/stat")
	}
	if clkTck <= 0 {
		clkTck = linuxDefaultHz
	}
	hz := uint64(clkTck)
	sec := int64(startTicks / hz)
	rem := int64(startTicks % hz)
	nsec := (rem * int64(time.Second)) / clkTck
	return time.Unix(btimeSec+sec, nsec).UTC(), comm, nil
}

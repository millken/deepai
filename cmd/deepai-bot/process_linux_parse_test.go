package main

import (
	"encoding/binary"
	"testing"
	"time"
)

func TestParseLinuxProcStartTimeAndAuxvClkTck(t *testing.T) {
	// Include spaces and parentheses inside comm to verify LastIndexByte(')') parsing.
	// Field 22 (starttime) is index 19 after ')': 123450 ticks at 100 Hz = 1234.50s after btime.
	procStat := "4242 (deepai (bot) v2) S 1 4242 4242 0 -1 4194304 100 0 0 0 12 3 0 0 20 0 8 0 123450 98765432 1000\n"
	sysStat := "cpu  10 20 30 40\nbtime 1700000000\nprocesses 5000\n"

	gotStart, gotComm, err := parseLinuxProcStartTime(procStat, sysStat, 100)
	if err != nil {
		t.Fatalf("parseLinuxProcStartTime failed: %v", err)
	}
	if gotComm != "deepai (bot) v2" {
		t.Fatalf("comm = %q, want %q", gotComm, "deepai (bot) v2")
	}
	wantStart := time.Unix(1700001234, 500_000_000).UTC()
	if !gotStart.Equal(wantStart) {
		t.Fatalf("start = %v, want %v", gotStart, wantStart)
	}

	// Verify 64-bit auxv AT_CLKTCK parsing.
	auxv64 := make([]byte, 48)
	binary.LittleEndian.PutUint64(auxv64[0:8], 6) // AT_PAGESZ
	binary.LittleEndian.PutUint64(auxv64[8:16], 4096)
	binary.LittleEndian.PutUint64(auxv64[16:24], linuxAuxvATClkTck)
	binary.LittleEndian.PutUint64(auxv64[24:32], 250)
	binary.LittleEndian.PutUint64(auxv64[32:40], linuxAuxvATNull)
	binary.LittleEndian.PutUint64(auxv64[40:48], 0)
	if hz := parseLinuxAuxvClkTck(auxv64, 8, binary.LittleEndian); hz != 250 {
		t.Fatalf("parseLinuxAuxvClkTck(64-bit) = %d, want 250", hz)
	}

	// Verify 32-bit auxv AT_CLKTCK parsing.
	auxv32 := make([]byte, 16)
	binary.LittleEndian.PutUint32(auxv32[0:4], linuxAuxvATClkTck)
	binary.LittleEndian.PutUint32(auxv32[4:8], 128)
	binary.LittleEndian.PutUint32(auxv32[8:12], linuxAuxvATNull)
	if hz := parseLinuxAuxvClkTck(auxv32, 4, binary.LittleEndian); hz != 128 {
		t.Fatalf("parseLinuxAuxvClkTck(32-bit) = %d, want 128", hz)
	}

	// Missing AT_CLKTCK falls back to 100 Hz.
	if hz := parseLinuxAuxvClkTck(nil, 8, binary.LittleEndian); hz != linuxDefaultHz {
		t.Fatalf("parseLinuxAuxvClkTck(nil) = %d, want %d", hz, linuxDefaultHz)
	}
}

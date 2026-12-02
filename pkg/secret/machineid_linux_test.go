//go:build linux

package secret

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func TestNativeListDisks_LinuxSysBlock(t *testing.T) {
	root := t.TempDir()
	prev := sysBlockDir
	sysBlockDir = root
	t.Cleanup(func() { sysBlockDir = prev })

	mustWrite := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("nvme0n1/device/serial", "S7U4NU0Y444140F\n")
	mustWrite("nvme0n1/removable", "0\n")
	mustWrite("sda/device/serial", "USBSTICK12345\n")
	mustWrite("sda/removable", "1\n")
	// Virtual loop device has no /device link even if a serial attribute exists.
	mustWrite("loop0/serial", "LOOPSERIAL999\n")
	mustWrite("loop0/removable", "0\n")

	got := nativeListDisks()
	sort.Slice(got, func(i, j int) bool { return got[i].Serial < got[j].Serial })
	want := []diskInfo{
		{Serial: "S7U4NU0Y444140F", Removable: false},
		{Serial: "USBSTICK12345", Removable: true},
	}
	if len(got) != len(want) {
		t.Fatalf("got = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	withDisks(t, got)
	srcs := diskSources()
	if len(srcs) != 1 || srcs[0].value != "S7U4NU0Y444140F" {
		t.Fatalf("diskSources() = %+v, want only fixed NVMe serial", srcs)
	}
}

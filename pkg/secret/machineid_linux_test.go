//go:build linux

package secret

import (
	"os"
	"path/filepath"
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
	mustWrite("loop0/removable", "0\n")

	got := nativeListDisks()
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2: %+v", len(got), got)
	}
}

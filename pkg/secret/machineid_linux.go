//go:build linux

package secret

import (
	"os"
	"path/filepath"
	"strings"
)

// machineIDFiles are the standard locations of the systemd machine ID, in
// preference order. A package variable so tests need no root.
var machineIDFiles = []string{"/etc/machine-id", "/var/lib/dbus/machine-id"}

var sysBlockDir = "/sys/block"

func machineID() string {
	for _, p := range machineIDFiles {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if id := strings.TrimSpace(string(b)); id != "" {
			return id
		}
	}
	return ""
}

func nativeListDisks() []diskInfo {
	entries, err := os.ReadDir(sysBlockDir)
	if err != nil {
		return nil
	}
	var disks []diskInfo
	for _, e := range entries {
		devDir := filepath.Join(sysBlockDir, e.Name())
		// Virtual block devices (loop, ram, dm-*, zram, md) have no backing hardware device link.
		if _, err := os.Stat(filepath.Join(devDir, "device")); err != nil {
			continue
		}
		serial := readTrimmedFile(filepath.Join(devDir, "device", "serial"))
		if serial == "" {
			serial = readTrimmedFile(filepath.Join(devDir, "serial"))
		}
		if serial == "" {
			continue
		}
		removable := readTrimmedFile(filepath.Join(devDir, "removable")) == "1"
		disks = append(disks, diskInfo{Serial: serial, Removable: removable})
	}
	return disks
}

func readTrimmedFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

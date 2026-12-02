//go:build darwin

package secret

import (
	"os/exec"
	"strings"
)

// machineID returns the IOPlatformUUID on macOS, which is the hardware UUID
// shown in "About This Mac". It is stable across reboots, unique per
// machine, and readable without root via ioreg.
func machineID() string {
	out, err := exec.Command("ioreg", "-d2", "-c", "IOPlatformExpertDevice").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, "IOPlatformUUID") {
			continue
		}
		parts := strings.Split(line, "\"")
		if len(parts) < 4 {
			continue
		}
		return strings.TrimSpace(parts[3])
	}
	return ""
}

func nativeListDisks() []diskInfo {
	out, err := exec.Command("ioreg", "-rd1", "-c", "IOBlockStorageDevice").Output()
	if err != nil {
		return nil
	}
	return parseDarwinDisks(string(out))
}

func parseDarwinDisks(raw string) []diskInfo {
	var blocks []string
	var cur strings.Builder
	for _, line := range strings.Split(raw, "\n") {
		if strings.HasPrefix(line, "+-o ") {
			if cur.Len() > 0 {
				blocks = append(blocks, cur.String())
				cur.Reset()
			}
		}
		if cur.Len() > 0 || strings.HasPrefix(line, "+-o ") {
			cur.WriteString(line)
			cur.WriteByte('\n')
		}
	}
	if cur.Len() > 0 {
		blocks = append(blocks, cur.String())
	}

	var disks []diskInfo
	for _, b := range blocks {
		// Mounted .dmg / disk images register under IOBlockStorageDevice as
		// AppleDiskImageDevice backed by a file or virtual interface.
		if strings.Contains(b, "AppleDiskImageDevice") ||
			ioregPropString(b, "Physical Interconnect") == "Virtual Interface" ||
			ioregPropString(b, "Physical Interconnect Location") == "File" {
			continue
		}
		serial := ioregPropString(b, "Serial Number")
		if serial == "" {
			continue
		}
		removable := ioregPropBool(b, "Removable") ||
			ioregPropBool(b, "Ejectable") ||
			ioregPropString(b, "Physical Interconnect Location") == "External"
		disks = append(disks, diskInfo{Serial: serial, Removable: removable})
	}
	return disks
}

func ioregPropString(block, key string) string {
	needle := `"` + key + `"`
	rest := block
	for {
		idx := strings.Index(rest, needle)
		if idx < 0 {
			return ""
		}
		rest = strings.TrimLeft(rest[idx+len(needle):], " \t")
		if !strings.HasPrefix(rest, "=") {
			continue
		}
		rest = strings.TrimLeft(rest[1:], " \t")
		if !strings.HasPrefix(rest, `"`) {
			continue
		}
		rest = rest[1:]
		end := strings.IndexByte(rest, '"')
		if end < 0 {
			return ""
		}
		return rest[:end]
	}
}

func ioregPropBool(block, key string) bool {
	needle := `"` + key + `"`
	rest := block
	for {
		idx := strings.Index(rest, needle)
		if idx < 0 {
			return false
		}
		rest = strings.TrimLeft(rest[idx+len(needle):], " \t")
		if !strings.HasPrefix(rest, "=") {
			continue
		}
		rest = strings.TrimLeft(rest[1:], " \t")
		if strings.HasPrefix(rest, "Yes") {
			if len(rest) == 3 {
				return true
			}
			switch rest[3] {
			case ' ', '\t', '\r', '\n', ',', '}':
				return true
			}
		}
	}
}

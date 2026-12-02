//go:build darwin

package secret

import "testing"

func TestParseDarwinDisks_FiltersVirtualAndFlagsExternal(t *testing.T) {
	const sample = `+-o NS_01@1  <class IOEmbeddedNVMeBlockDevice, id 0x10000032d, registered, matched, active, busy 0 (0 ms), retain 10>
| {
|   "Device Characteristics" = {"Medium Type"="Solid State","Product Name"="APPLE SSD AP0512Q","Serial Number"="0ba012418434d401"}
|   "Protocol Characteristics" = {"Physical Interconnect"="Apple Fabric","Physical Interconnect Location"="Internal"}
| }
+-o AppleDiskImageDevice@0  <class AppleDiskImageDevice, id 0x10002d00f, registered, matched, active, busy 0 (0 ms), retain 9>
| {
|   "Device Characteristics" = {"Product Name"="Disk Image","Serial Number"="DMGFAKE123456"}
|   "Protocol Characteristics" = {"Physical Interconnect"="Virtual Interface","Physical Interconnect Location"="File"}
| }
+-o IOBlockStorageDriver  <class IOBlockStorageDevice, id 0x10003f011, registered, matched, active, busy 0 (0 ms), retain 8>
  {
    "Device Characteristics" = {"Product Name"="Portable SSD","Serial Number"="EXTUSB98765432"}
    "Protocol Characteristics" = {"Physical Interconnect"="USB","Physical Interconnect Location"="External"}
    "Removable" = Yes
  }
`
	got := parseDarwinDisks(sample)
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2 (internal NVMe + external USB, no .dmg): %+v", len(got), got)
	}
	if got[0].Serial != "0ba012418434d401" || got[0].Removable {
		t.Errorf("got[0] = %+v, want fixed 0ba012418434d401", got[0])
	}
	if got[1].Serial != "EXTUSB98765432" || !got[1].Removable {
		t.Errorf("got[1] = %+v, want removable EXTUSB98765432", got[1])
	}
}

//go:build windows

package gpu

import (
	"strconv"
	"strings"

	"golang.org/x/sys/windows"
)

// displayVendors returns the PCI vendors of the display adapters present in the system, from SetupAPI
// (the Display class, only devices present now — a card removed long ago leaves its driver entry in
// the registry, but not here). It loads no vendor runtime.
func displayVendors() map[uint16]bool {
	out := map[uint16]bool{}
	class, err := windows.GUIDFromString("{4d36e968-e325-11ce-bfc1-08002be10318}")
	if err != nil {
		return out
	}
	set, err := windows.SetupDiGetClassDevsEx(&class, "", 0, windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return out
	}
	defer set.Close()
	for i := 0; ; i++ {
		dev, err := set.EnumDeviceInfo(i)
		if err != nil {
			break // ERROR_NO_MORE_ITEMS, or anything else: what was found so far stands
		}
		v, err := set.DeviceRegistryProperty(dev, windows.SPDRP_HARDWAREID)
		if err != nil {
			continue
		}
		ids, _ := v.([]string)
		for _, id := range ids {
			if ven, ok := pciVendor(id); ok {
				out[ven] = true
				break
			}
		}
	}
	return out
}

// pciVendor reads the vendor from a hardware ID such as PCI\VEN_1002&DEV_73BF&SUBSYS_….
func pciVendor(id string) (uint16, bool) {
	up := strings.ToUpper(id)
	if !strings.HasPrefix(up, `PCI\`) {
		return 0, false
	}
	i := strings.Index(up, "VEN_")
	if i < 0 || len(up) < i+8 {
		return 0, false
	}
	v, err := strconv.ParseUint(up[i+4:i+8], 16, 16)
	if err != nil {
		return 0, false
	}
	return uint16(v), true
}

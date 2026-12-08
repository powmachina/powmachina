package gpu

import "strings"

// PCI vendor IDs of the cards there is a plugin for.
const (
	vendorNVIDIA = 0x10de
	vendorAMD    = 0x1002
)

// pluginVendor is the card vendor a plugin serves, from its file name.
func pluginVendor(name string) uint16 {
	if strings.Contains(strings.ToLower(name), "hip") {
		return vendorAMD
	}
	return vendorNVIDIA
}

// skipPlugin says whether automatic loading should leave a plugin alone because the system has no card
// of its vendor. A plugin is not even loaded then: the vendor runtime it pulls in is not meant to run
// on a machine without that vendor's driver, and on an AMD machine the CUDA plugin took the miner down
// with an access violation before it got to the AMD one (an exception in foreign code that Go cannot
// recover from).
//
// When the system lists no card of a vendor there is a plugin for — the detection failed, or a card
// hides from it (a VM, an unusual driver) — nothing is skipped and the plugins are tried in order as
// before.
func skipPlugin(name string, present map[uint16]bool) bool {
	if !present[vendorNVIDIA] && !present[vendorAMD] {
		return false
	}
	return !present[pluginVendor(name)]
}

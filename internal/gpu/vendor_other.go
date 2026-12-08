//go:build !windows

package gpu

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// displayVendors returns the PCI vendors of the display controllers in the system (PCI class 0x03…),
// from sysfs. It loads no vendor runtime. Without sysfs the set is empty and nothing is skipped.
func displayVendors() map[uint16]bool {
	out := map[uint16]bool{}
	devs, _ := filepath.Glob("/sys/bus/pci/devices/*")
	for _, d := range devs {
		class, err := os.ReadFile(filepath.Join(d, "class"))
		if err != nil || !strings.HasPrefix(strings.TrimSpace(string(class)), "0x03") {
			continue
		}
		ven, err := os.ReadFile(filepath.Join(d, "vendor"))
		if err != nil {
			continue
		}
		if v, err := strconv.ParseUint(strings.TrimPrefix(strings.TrimSpace(string(ven)), "0x"), 16, 16); err == nil {
			out[uint16(v)] = true
		}
	}
	return out
}

//go:build windows

package gpu

import "testing"

func TestPCIVendor(t *testing.T) {
	for id, want := range map[string]uint16{
		`PCI\VEN_1002&DEV_73BF&SUBSYS_0E3A1002&REV_C3`: vendorAMD,
		`pci\ven_10de&dev_2684`:                        vendorNVIDIA,
	} {
		if got, ok := pciVendor(id); !ok || got != want {
			t.Errorf("%s: %#x %v", id, got, ok)
		}
	}
	for _, id := range []string{`ROOT\BasicDisplay`, `PCI\VEN_`, `PCI\VEN_ZZZZ&DEV_0000`} {
		if _, ok := pciVendor(id); ok {
			t.Errorf("%s: took a vendor", id)
		}
	}
}

package gpu

import "testing"

func TestSkipPlugin(t *testing.T) {
	nv := map[uint16]bool{vendorNVIDIA: true, 0x8086: true}
	amd := map[uint16]bool{vendorAMD: true}
	both := map[uint16]bool{vendorNVIDIA: true, vendorAMD: true}
	intel := map[uint16]bool{0x8086: true}
	for _, c := range []struct {
		name    string
		present map[uint16]bool
		skip    bool
	}{
		{"powm-cuda.dll", amd, true}, // the RX 6800 machine: the CUDA plugin is not even loaded
		{"powm-hip.dll", amd, false},
		{"powm-cuda.dll", nv, false},
		{"libpowm-hip.so", nv, true},
		{"powm-cuda.dll", both, false},
		{"powm-hip.dll", both, false},
		{"powm-cuda.dll", intel, false}, // no known vendor seen: try everything as before
		{"powm-hip.dll", nil, false},
	} {
		if got := skipPlugin(c.name, c.present); got != c.skip {
			t.Errorf("%s with %v: skip=%v, want %v", c.name, c.present, got, c.skip)
		}
	}
}

// displayVendors must not fail or load anything; on a machine with a known card it finds it.
func TestDisplayVendors(t *testing.T) {
	t.Logf("display vendors: %v", displayVendors())
}

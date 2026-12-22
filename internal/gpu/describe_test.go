package gpu

import "testing"

// The numbers an RX 6600 (8176 MiB, 28 CU) and an RTX 3090 (24576 MiB) report.
func TestDescribe(t *testing.T) {
	amd := (&Plugin{Path: "libpowm-hip.so"}).Describe(DeviceInfo{Name: "AMD Radeon RX 6600", Memory: 8176 << 20, SM: "10.3", SMCount: 14, PeakGBps: 28})
	if want := "AMD Radeon RX 6600, 8 GB, gfx10.3, 14 WGP"; amd != want {
		t.Errorf("AMD: %q, want %q", amd, want)
	}
	nv := (&Plugin{Path: "libpowm-cuda.so"}).Describe(DeviceInfo{Name: "RTX 3090", Memory: 24576 << 20, SM: "8.6", SMCount: 82, PeakGBps: 936})
	if want := "RTX 3090, 24 GB, sm_86, 82 SM, memory 936 GB/s"; nv != want {
		t.Errorf("NVIDIA: %q, want %q", nv, want)
	}
}

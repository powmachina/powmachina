package gpu

import (
	"fmt"
	"path/filepath"
	"strings"
)

// Load loads a GPU plugin. A path loads exactly that file. An empty path tries the plugins in LibNames
// order (NVIDIA, then AMD), skipping a plugin whose vendor has no card in the system (skipPlugin), and
// takes the first one that sees a card; when none sees one, it returns
// the first plugin that loaded at all (with no devices), so the caller can say "no card" rather than
// "no plugin".
//
// One plugin per process: a machine with both NVIDIA and AMD cards mines on the NVIDIA ones unless
// --cuda-lib points at the AMD plugin.
func Load(path string) (*Plugin, error) {
	if path != "" {
		return loadOne(path)
	}
	var first *Plugin
	var errs []string
	present := displayVendors()
	for _, name := range LibNames {
		if skipPlugin(name, present) {
			errs = append(errs, name+": no card of its vendor in the system")
			continue
		}
		for _, c := range candidates(name) {
			pl, err := loadOne(c)
			if err != nil {
				errs = append(errs, err.Error())
				continue
			}
			if len(pl.Devices()) > 0 {
				return pl, nil
			}
			if first == nil {
				first = pl
			}
			break // this plugin loaded and sees no card; the same file elsewhere would not either
		}
	}
	if first != nil {
		return first, nil
	}
	return nil, fmt.Errorf("no GPU plugin (%s): %s", strings.Join(LibNames, ", "), strings.Join(errs, "; "))
}

// AMD reports whether this is the AMD (HIP) plugin. The interface is the same; only the naming in the
// miner's messages differs (compute units and gfx versions instead of SMs and sm_XY).
func (p *Plugin) AMD() bool {
	return strings.Contains(strings.ToLower(filepath.Base(p.Path)), "hip")
}

// Describe is one line about a card for the miner's log, in the vendor's own terms.
func (p *Plugin) Describe(d DeviceInfo) string {
	var s string
	if p.AMD() {
		s = fmt.Sprintf("%s, %.0f GB, gfx%s, %d CU", d.Name, float64(d.Memory)/1e9, d.SM, d.SMCount)
	} else {
		s = fmt.Sprintf("%s, %.0f GB, sm_%s, %d SM", d.Name, float64(d.Memory)/1e9, strings.ReplaceAll(d.SM, ".", ""), d.SMCount)
	}
	if d.PeakGBps > 0 { // the AMD runtime on Windows reports no memory clock
		s += fmt.Sprintf(", memory %.0f GB/s", d.PeakGBps)
	}
	return s
}

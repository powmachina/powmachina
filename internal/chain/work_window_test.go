package chain

import (
	"math/big"
	"powmachina/internal/mh"
	"testing"
)

func windowHeader(parent *node, nonce uint64) *Header {
	h := parent.height + 1
	lane := mh.Lane(h % 2)
	if h < 1600 {
		lane = mh.LaneC
	} // Missing lane / fallback, including eviction of genesis.
	bits := []uint32{0x207fffff, 0x1e00ffff, 0x1d7fffff, 0x1d00ffff}[nonce%4]
	return &Header{Version: 1, PrevBlock: parent.id, Height: uint32(h), Time: parent.header.Time + 30, Bits: bits, Lane: lane, Nonce: nonce}
}

func TestRollingWorkMatchesOriginalAcrossWindowsAndForks(t *testing.T) {
	hc := NewHeaderChain(RegTest, RegtestGenesis(), nil)
	parent := hc.tip
	nodes := []*node{parent}
	check := func(parent *node, nonce uint64) *node {
		t.Helper()
		h := windowHeader(parent, nonce)
		want, err := hc.referenceNormalizedWork(parent, h)
		if err != nil {
			t.Fatal(err)
		}
		got, err := hc.normalizedWorkLocked(parent, h)
		if err != nil || got.Cmp(want) != 0 {
			t.Fatalf("height %d work mismatch: got %v want %v err %v", h.Height, got, want, err)
		}
		// Returning work must not expose mutable cache state.
		got.SetInt64(0)
		if err := hc.LoadHeader(h); err != nil {
			t.Fatal(err)
		}
		n := hc.byID[h.ID()]
		if n.work.Cmp(new(big.Int).Add(parent.work, want)) != 0 {
			t.Fatal("cumulative chainwork changed")
		}
		return n
	}
	for i := uint64(1); i <= 3300; i++ {
		parent = check(parent, i)
		nodes = append(nodes, parent)
	}
	// Siblings, deep forks and a return to the original branch must use each
	// requested parent's ancestors rather than the active tip's cached window.
	main := parent
	fork := nodes[1700]
	for i := uint64(0); i < 24; i++ {
		fork = check(fork, 10000+i)
		main = check(main, 20000+i)
	}
	check(nodes[10], 30000)
	check(main, 40000)
	if hc.workWindow.size > 1440 {
		t.Fatal("unbounded cache")
	}
}

func TestRollingWorkMatchesSkippedInvalidBits(t *testing.T) {
	hc := NewHeaderChain(RegTest, RegtestGenesis(), nil)
	parent := hc.tip
	for i := uint64(1); i <= 1450; i++ {
		h := windowHeader(parent, i)
		if i%17 == 0 {
			h.Bits = 0
		} // Synthetic legacy/corrupt ancestor: occupies a slot but contributes no work.
		n := &node{header: h, id: h.ID(), height: uint64(h.Height)}
		hc.byID[n.id] = n
		parent = n
		candidate := windowHeader(parent, i+1)
		got, e1 := hc.normalizedWorkLocked(parent, candidate)
		want, e2 := hc.referenceNormalizedWork(parent, candidate)
		if e1 != e2 || (e1 == nil && got.Cmp(want) != 0) {
			t.Fatalf("skip semantics changed at %d", i)
		}
	}
}

// CPU-only microbenchmark of 10,000 sequential normalization calculations.
// Does not include database I/O and is not a physical-phone startup measurement.
func BenchmarkWorkWindow10000(b *testing.B) {
	hc := NewHeaderChain(RegTest, RegtestGenesis(), nil)
	parent := hc.tip
	parents := make([]*node, 10000)
	headers := make([]*Header, 10000)
	for i := range parents {
		parents[i] = parent
		h := windowHeader(parent, uint64(i))
		headers[i] = h
		n := &node{header: h, id: h.ID(), height: uint64(h.Height)}
		hc.byID[n.id] = n
		parent = n
	}
	for _, mode := range []string{"original", "rolling"} {
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			for k := 0; k < b.N; k++ {
				hc.workWindow = rollingWorkWindow{}
				for i, p := range parents {
					var err error
					if mode == "original" {
						_, err = hc.referenceNormalizedWork(p, headers[i])
					} else {
						_, err = hc.normalizedWorkLocked(p, headers[i])
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

// Frozen pre-optimization algorithm for exact-result comparisons.
func (hc *HeaderChain) referenceNormalizedWork(parent *node, h *Header) (*big.Int, error) {
	avg := make(map[mh.Lane]*big.Int)
	cnt := make(map[mh.Lane]int64)
	// 12 h at a 30 s block (it was 2 days at 120 s). Kept in blocks when the block got shorter: an
	// average of the lanes' difficulty needs hours, not days, and every header walks the window, so
	// four times the window would be four times the work of a sync.
	const window = 1440
	seen := 0
	for n := parent; n != nil && seen < window; n = hc.byID[n.header.PrevBlock] {
		w, err := Work(n.header.Bits)
		if err == nil {
			l := n.header.Lane
			if avg[l] == nil {
				avg[l] = big.NewInt(0)
			}
			avg[l].Add(avg[l], w)
			cnt[l]++
		}
		seen++
		if n.id == hc.genesis {
			break
		}
	}
	// A lane with no history gets its work from the genesis difficulty, so an average can be computed.
	fallback, err := Work(hc.byID[hc.genesis].header.Bits)
	if err != nil {
		return nil, err
	}
	get := func(l mh.Lane) *big.Int {
		if cnt[l] == 0 {
			return fallback
		}
		return new(big.Int).Div(avg[l], big.NewInt(cnt[l]))
	}
	geo := GeoMean2(get(mh.LaneC), get(mh.LaneG))
	return NormalizedWork(h.Bits, get(h.Lane), geo)
}

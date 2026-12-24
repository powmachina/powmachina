package explorer

import (
	"testing"

	"powmachina/internal/chain"
)

// The explorer writes the reward schedule out for itself; it has to be the chain's.
func TestScheduleMatchesTheChain(t *testing.T) {
	check := func(h uint64) {
		if g, w := subsidyAt(h), chain.Subsidy(h); g != w {
			t.Fatalf("subsidy at %d: %d, the chain has %d", h, g, w)
		}
		if g, w := devFeeAt(h), chain.DevFee(h); g != w {
			t.Fatalf("dev fee at %d: %d, the chain has %d", h, g, w)
		}
	}
	var sum int64
	for h := uint64(0); h <= 20_100; h++ {
		check(h)
		sum += chain.Subsidy(h)
		if h%997 == 0 || h > 19_990 {
			if g := minedAt(h); g != sum {
				t.Fatalf("mined at %d: %d, the sum is %d", h, g, sum)
			}
		}
	}
	for n := uint64(1); n < 70; n++ {
		for _, d := range []uint64{0, 1, 2} {
			check(n*chain.HalvingInterval + d - 1)
		}
	}
	check(chain.DevFeeEndHeight - 1)
	check(chain.DevFeeEndHeight)
	// Across a halving: the difference is exactly the blocks in between.
	h := chain.HalvingInterval
	if g, w := minedAt(h+1)-minedAt(h-2), chain.Subsidy(h-1)+chain.Subsidy(h)+chain.Subsidy(h+1); g != w {
		t.Fatalf("across the halving: %d, want %d", g, w)
	}
	if w := int(chain.BlockTime.Seconds()); targetSpacing != w {
		t.Fatalf("the spacing is %d, the chain has %d", targetSpacing, w)
	}
}

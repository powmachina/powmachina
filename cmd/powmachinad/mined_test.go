package main

import (
	"testing"

	"powmachina/internal/chain"
)

// The cached sum of the rewards is the plain sum, going up, after a reorg below it and from zero.
func TestMinedCache(t *testing.T) {
	sum := func(h uint64) int64 {
		var s int64
		for i := uint64(1); i <= h; i++ {
			s += chain.Subsidy(i)
		}
		return s
	}
	var c minedCache
	for _, h := range []uint64{0, 1, 2163, 2200, 2190, 25000, 3} {
		if got, want := c.through(h), sum(h); got != want {
			t.Fatalf("height %d: %d, want %d", h, got, want)
		}
	}
}

// The rich list names the dev fee by the address everyone can check in SPEC §2.1.
func TestDevFeeAddressMainnet(t *testing.T) {
	n := &Node{params: chain.MainNet}
	if got := n.DevFeeAddress(); got != "powm1q58h0h063px0k0eslmvujwhumupfuvqmcq0gpmeclcw66ufldt88quz7ywy" {
		t.Fatalf("dev fee address %q", got)
	}
}

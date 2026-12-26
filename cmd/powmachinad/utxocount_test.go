package main

import (
	"sync"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
)

// getinfo and /metrics report the number of coins without walking the UTXO set on every call: the
// walk happens once per applied tip. A coin put into the set behind the node's back (no block, the
// tip stands still) is the way to see it — a count that walked the set again would include it.
func TestUTXOCountWalksTheSetOncePerTip(t *testing.T) {
	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()
	if err := node.MineBlocks(3); err != nil {
		t.Fatal(err)
	}
	real := func() int {
		t.Helper()
		c, err := node.store.CoinCount()
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	first := node.UTXOCount()
	if first != real() || first <= 0 {
		t.Fatalf("the count is %d, the set holds %d", first, real())
	}

	if err := node.store.AddCoin(chain.Outpoint{TxID: [32]byte{0xEE}, Index: 7},
		chain.Coin{Value: 1, Script: make([]byte, 32)}); err != nil {
		t.Fatal(err)
	}
	if real() != first+1 {
		t.Fatalf("the set holds %d coins after one was added to %d", real(), first)
	}
	// Callers at once get the same kept answer.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := node.UTXOCount(); got != first {
				t.Errorf("the set was walked again at the same tip: %d, kept %d", got, first)
			}
		}()
	}
	wg.Wait()
	if got := parseMetrics(t, node.metrics(time.Now()))["powm_utxo_count"]; got != float64(first) {
		t.Fatalf("/metrics walked the set again at the same tip: %v, kept %d", got, first)
	}

	// A new applied tip is a new count.
	if err := node.MineBlocks(1); err != nil {
		t.Fatal(err)
	}
	if got := node.UTXOCount(); got != real() || got <= first+1 {
		t.Fatalf("the count after a new block is %d, the set holds %d", got, real())
	}
	if got := parseMetrics(t, node.metrics(time.Now()))["powm_utxo_count"]; got != float64(real()) {
		t.Fatalf("/metrics reports %v coins, the set holds %d", got, real())
	}
}

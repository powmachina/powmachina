package main

import (
	"testing"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
)

// An unknown fork bit that reached the loud warning stays a warning after the node's chain stops
// carrying it: that is what a node left behind by the fork sees.
func TestUnknownForkWarningIsHeld(t *testing.T) {
	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()

	const bit = chain.Fork(9)
	for _, f := range chain.KnownForks() {
		if f == bit {
			t.Fatalf("fork bit %d is a known one; the test needs an unknown bit", bit)
		}
	}
	warned := func(st chain.ForkStatus) int {
		st.Network = node.heldForkWarnings(st)
		n := 0
		for _, w := range st.Warnings() {
			if w.Code == "unknown-fork" && w.Severity == "warning" {
				n++
			}
		}
		return n
	}
	signalled := func(blocks int) chain.ForkStatus {
		st := chain.ForkStatus{TipHeight: 5000, Window: 1000}
		if blocks > 0 {
			f := chain.ForkState{Fork: bit}
			f.Signalling[0] = blocks
			st.Forks = []chain.ForkState{f}
		}
		return st
	}

	if n := warned(signalled(0)); n != 0 {
		t.Fatalf("%d warnings on a chain that signals nothing", n)
	}
	// A notice-sized signal is not remembered.
	if n := warned(signalled(200)); n != 0 {
		t.Fatalf("%d warnings for a bit in a fifth of the blocks", n)
	}
	if n := warned(signalled(0)); n != 0 {
		t.Fatalf("%d warnings held after a signal that never reached the warning", n)
	}
	// Most of the network carries it: one warning, the chain's own.
	if n := warned(signalled(800)); n != 1 {
		t.Fatalf("%d warnings while the bit is in most blocks, want 1", n)
	}
	// The node's chain no longer carries it — the warning stays, and stays one.
	for _, blocks := range []int{200, 0, 0} {
		if n := warned(signalled(blocks)); n != 1 {
			t.Fatalf("%d warnings after the signal left the chain (%d blocks carry it), want 1", n, blocks)
		}
	}
	// And getinfo's source reports it.
	found := false
	for _, w := range node.ForkStatus().Warnings() {
		found = found || (w.Code == "unknown-fork" && w.Severity == "warning")
	}
	if !found {
		t.Fatal("the held warning is not in the node's fork status")
	}
}

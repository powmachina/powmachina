package chain

import "testing"

// Only the checkpoint and its ancestors count, and only once the checkpoint's header is here: not a
// block at a lower height on another branch, and not one above.
func TestBelowCheckpoint(t *testing.T) {
	g := RegtestGenesis()
	next := func(parent *Header, nonce uint64) *Header {
		return &Header{Version: 1, PrevBlock: parent.ID(), Height: parent.Height + 1, Bits: RegtestTargetBits,
			Lane: g.Lane, Time: parent.Time + 1, Nonce: nonce}
	}
	h1 := next(g, 1)
	h2 := next(h1, 1)
	h3 := next(h2, 1)
	side := next(g, 2)

	p := RegTest
	p.Checkpoints = []Checkpoint{{Height: 2, ID: h2.ID()}}
	hc := NewHeaderChain(p, g, nil)
	load := func(h *Header) {
		t.Helper()
		if err := hc.LoadHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	load(h1)
	load(side)
	if hc.BelowCheckpoint(h1.ID()) {
		t.Fatal("below a checkpoint whose header we do not have")
	}
	load(h2)
	load(h3)
	for _, c := range []struct {
		name string
		h    *Header
		want bool
	}{{"an ancestor", h1, true}, {"the checkpoint", h2, true}, {"a block above", h3, false},
		{"another branch", side, false}, {"an unknown block", next(h3, 9), false}} {
		if got := hc.BelowCheckpoint(c.h.ID()); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if NewHeaderChain(RegTest, g, nil).BelowCheckpoint(g.ID()) {
		t.Error("a network without checkpoints has nothing below one")
	}
}

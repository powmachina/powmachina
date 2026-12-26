package chain

import (
	"errors"
	"testing"
	"time"

	"powmachina/internal/mh"
)

// branchHeaders are `n` headers on top of `parent`, lanes taking turns; salt keeps two branches
// from the same parent apart.
func branchHeaders(parent *Header, n int, salt uint64) []*Header {
	out := make([]*Header, 0, n)
	prev := parent
	for range n {
		h := &Header{Version: 1, PrevBlock: prev.ID(), Bits: prev.Bits, Height: prev.Height + 1,
			Time: prev.Time + netSecs, Lane: mh.Lane((prev.Height + 1) % 2), Nonce: salt}
		out = append(out, h)
		prev = h
	}
	return out
}

// finalityChain is a header chain that respects `f`, with `n` blocks loaded.
func finalityChain(t *testing.T, f *FinalityState, n int) (*HeaderChain, []*Header) {
	t.Helper()
	g := RegtestGenesis()
	hc := NewHeaderChain(RegTest, g, f)
	hs := append([]*Header{g}, branchHeaders(g, n, 0)...)
	for _, h := range hs[1:] {
		if err := hc.LoadHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	return hc, hs
}

// A reorg can land between the moment finality reads the chain and the moment it decides. The
// block it then finalizes must still be the one on the active branch — otherwise the node reports
// as final a block it no longer has, and refuses for good the branch that does have it.
func TestFinalityDoesNotLandOffTheActiveBranch(t *testing.T) {
	a := finalityKey(1)
	w := window{}.mined(1, 400, a)
	f := NewFinalityState([32]byte{})
	hc, hs := finalityChain(t, f, 150)
	other := branchHeaders(hs[40], 120, 7) // heavier: 160 blocks against 150
	const target = 60
	signAll(t, f, quorumsOf(w)(target), target, hs[target].ID(), a)

	reorged := false
	lookup := func(h uint64) ([32]byte, bool) {
		id, ok := hc.BlockIDAt(h)
		if !reorged {
			reorged = true
			for _, h := range other {
				if err := hc.LoadHeader(h); err != nil {
					t.Fatal(err)
				}
			}
		}
		return id, ok
	}
	f.UpdateOn(150, lookup, quorumsOf(w), hc.HoldActive)
	if got, id, ok := f.Finalized(); ok {
		if have, _ := hc.BlockIDAt(got); have != id {
			t.Fatalf("height %d is final with %x, the active branch has %x there", got, id[:4], have[:4])
		}
	}
}

// A finalized block whose body stalls is parked, and the tip falls below it. When the body comes,
// the way back to the finalized block is not a rewrite of it — it must be taken.
func TestAParkedFinalizedBlockComesBack(t *testing.T) {
	a := finalityKey(1)
	w := window{}.mined(1, 400, a)
	f := NewFinalityState([32]byte{})
	hc, hs := finalityChain(t, f, 200)
	const target = 100
	signAll(t, f, quorumsOf(w)(target), target, hs[target].ID(), a)
	f.Update(200, hc.BlockIDAt, quorumsOf(w))
	if got, _, ok := f.Finalized(); !ok || got != target {
		t.Fatalf("finality at %d (%v)", got, ok)
	}
	if _, changed, err := hc.Park(hs[95].ID()); err != nil || !changed {
		t.Fatalf("park: %v %v", changed, err)
	}
	if _, h, _ := hc.Tip(); h != 94 {
		t.Fatalf("the tip is at %d after the park", h)
	}
	// Headers keep coming on the finalized branch while it is parked.
	next := branchHeaders(hs[200], 1, 0)[0]
	if _, err := hc.AddHeader(next, acceptPoW{}); err != nil {
		t.Fatalf("a header on the finalized branch while it is parked: %v", err)
	}
	if moved, err := hc.Unpark(hs[95].ID()); err != nil || !moved {
		t.Fatalf("the body came, the branch with the finalized block was not taken back: %v %v", moved, err)
	}
	if _, _, tip := hc.Tip(); tip != next.ID() {
		t.Fatal("the tip is not back on the finalized branch")
	}
	// A branch that does not hold the finalized block is still refused.
	if _, err := hc.AddHeader(branchHeaders(hs[90], 1, 9)[0], acceptPoW{}); err == nil {
		t.Fatal("a branch below the finalized block was taken")
	}
}

// The finalized block's body stalls, it is parked and the tip steps below it. A rival of the
// finalized block built on that tip extends the tip — and must be refused all the same: it is not a
// fork by its shape, but it would leave the finalized block behind.
func TestAnExtensionBelowFinalityDoesNotLeaveIt(t *testing.T) {
	a := finalityKey(1)
	w := window{}.mined(1, 400, a)
	f := NewFinalityState([32]byte{})
	hc, hs := finalityChain(t, f, 200)
	const target = 100
	signAll(t, f, quorumsOf(w)(target), target, hs[target].ID(), a)
	f.Update(200, hc.BlockIDAt, quorumsOf(w))
	if got, _, ok := f.Finalized(); !ok || got != target {
		t.Fatalf("setup: finality at %d (%v)", got, ok)
	}
	if _, _, err := hc.Park(hs[target].ID()); err != nil {
		t.Fatal(err)
	}
	if _, h, _ := hc.Tip(); h != target-1 {
		t.Fatalf("setup: the tip is at %d", h)
	}
	rival := branchHeaders(hs[target-1], 3, 9) // a rival of the finalized block and two on top
	if err := hc.CheckHeader(rival[0]); !errors.Is(err, ErrForkTooDeep) {
		t.Fatalf("the cheap checks let the rival through: %v", err)
	}
	for _, r := range rival {
		if moved, err := hc.AddHeader(r, acceptPoW{}); err == nil || moved {
			t.Fatalf("the rival at height %d: moved %v, %v", r.Height, moved, err)
		}
	}
	if _, h, id := hc.Tip(); id != hs[target-1].ID() {
		t.Fatalf("the tip left for height %d", h)
	}
	// The body comes: the node is back on the finalized block and on everything above it.
	if moved, err := hc.Unpark(hs[target].ID()); err != nil || !moved {
		t.Fatalf("the finalized block did not come back: %v %v", moved, err)
	}
	if have, _ := hc.BlockIDAt(target); have != hs[target].ID() {
		t.Fatal("the active block at the finalized height is not the finalized one")
	}
	if _, _, id := hc.Tip(); id != hs[200].ID() {
		t.Fatal("the tip is not back at the top")
	}
	// Above the finalized block a child of the tip is an ordinary block.
	if moved, err := hc.AddHeader(branchHeaders(hs[200], 1, 0)[0], acceptPoW{}); err != nil || !moved {
		t.Fatalf("a block on the tip: %v %v", moved, err)
	}
}

// A node whose chain ends below a finalized block it does not hold — a restore that was cut short —
// climbs back header by header. Below the finalized height it cannot tell the branches apart and
// takes what extends its tip; at that height it takes the finalized block only.
func TestANodeBelowALostFinalizedBlockClimbsBack(t *testing.T) {
	a := finalityKey(1)
	w := window{}.mined(1, 400, a)
	f := NewFinalityState([32]byte{})
	full, hs := finalityChain(t, f, 200)
	const target = 100
	signAll(t, f, quorumsOf(w)(target), target, hs[target].ID(), a)
	f.Update(200, full.BlockIDAt, quorumsOf(w))
	if got, _, ok := f.Finalized(); !ok || got != target {
		t.Fatalf("setup: finality at %d (%v)", got, ok)
	}

	hc := NewHeaderChain(RegTest, RegtestGenesis(), f)
	for _, h := range hs[1:91] {
		if err := hc.LoadHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	for _, h := range hs[91:target] {
		if moved, err := hc.AddHeader(h, acceptPoW{}); err != nil || !moved {
			t.Fatalf("height %d on the way back: %v %v", h.Height, moved, err)
		}
	}
	if _, err := hc.AddHeader(branchHeaders(hs[target-1], 1, 9)[0], acceptPoW{}); !errors.Is(err, ErrForkTooDeep) {
		t.Fatalf("a rival of the finalized block: %v", err)
	}
	for _, h := range hs[target:103] {
		if moved, err := hc.AddHeader(h, acceptPoW{}); err != nil || !moved {
			t.Fatalf("height %d: %v %v", h.Height, moved, err)
		}
	}
}

// A block the node got a moment ago does not become final on it, whatever was signed: the quorum is
// read off the node's own branch, and a branch that came in one piece brings its own. Once the node
// has held the block for the wait, it is final as before.
func TestFinalityWaitsForABlockTheNodeHasHeld(t *testing.T) {
	a := finalityKey(1)
	w := window{}.mined(1, 400, a)
	f := NewFinalityState([32]byte{})
	g := RegtestGenesis()
	hc := NewHeaderChain(RegTest, g, f)
	clock := int64(g.Time) + 1_000_000
	hc.now = func() time.Time { return time.Unix(clock, 0) }
	hs := append([]*Header{g}, branchHeaders(g, 200, 0)...)
	for _, h := range hs[1:] {
		if err := hc.LoadHeaderSeen(h, clock); err != nil { // the whole chain came at once
			t.Fatal(err)
		}
	}
	const target = 100
	const wait = 10 * time.Minute
	held := func(h uint64) ([32]byte, bool) { return hc.BlockIDAtHeld(h, wait) }
	signAll(t, f, quorumsOf(w)(target), target, hs[target].ID(), a)

	for _, after := range []int64{0, 5, 599} {
		clock = int64(g.Time) + 1_000_000 + after
		f.UpdateOn(200, held, quorumsOf(w), hc.HoldActive)
		if got, _, ok := f.Finalized(); ok {
			t.Fatalf("%d s after the chain came, height %d is final", after, got)
		}
	}
	// A branch with more work that turns up in the meantime is still free to replace it.
	other := branchHeaders(hs[40], 170, 7)
	for _, h := range other {
		if _, err := hc.AddHeader(h, acceptPoW{}); err != nil {
			t.Fatalf("the heavier branch at height %d: %v", h.Height, err)
		}
	}
	if _, _, id := hc.Tip(); id != other[169].ID() {
		t.Fatal("the heavier branch did not take over")
	}

	// A chain held long enough: final at once. A clock that went back: not final.
	hc2 := NewHeaderChain(RegTest, g, f)
	hc2.now = func() time.Time { return time.Unix(clock, 0) }
	for _, h := range hs[1:] {
		if err := hc2.LoadHeaderSeen(h, clock); err != nil {
			t.Fatal(err)
		}
	}
	held2 := func(h uint64) ([32]byte, bool) { return hc2.BlockIDAtHeld(h, wait) }
	clock -= 3600
	f.UpdateOn(200, held2, quorumsOf(w), hc2.HoldActive)
	if got, _, ok := f.Finalized(); ok {
		t.Fatalf("with the clock behind the arrivals, height %d is final", got)
	}
	clock += 3600 + 600
	f.UpdateOn(200, held2, quorumsOf(w), hc2.HoldActive)
	if got, _, ok := f.Finalized(); !ok || got != target {
		t.Fatalf("after the wait: final %d (%v)", got, ok)
	}
	// No wait asked for: the plain lookup.
	if id, ok := hc2.BlockIDAtHeld(150, 0); !ok || id != hs[150].ID() {
		t.Fatal("without a wait the block is not found")
	}
}

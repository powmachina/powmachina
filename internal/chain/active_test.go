package chain

import (
	"errors"
	"math/rand/v2"
	"testing"
	"time"

	"powmachina/internal/mh"
)

// checkActive compares the height index with a walk from the tip.
func checkActive(t *testing.T, hc *HeaderChain) {
	t.Helper()
	hc.mu.RLock()
	defer hc.mu.RUnlock()
	if len(hc.active) != int(hc.tip.height-hc.baseLocked())+1 {
		t.Fatalf("the index has %d blocks, the tip is at %d", len(hc.active), hc.tip.height)
	}
	n := hc.tip
	for {
		if hc.activeAtLocked(n.height) != n {
			t.Fatalf("height %d: the index is not on the tip's branch", n.height)
		}
		if n.id == hc.genesis {
			return
		}
		n = hc.byID[n.header.PrevBlock]
	}
}

// The index follows the tip through extensions, reorgs, parked and invalid blocks in any order.
func TestTheHeightIndexFollowsTheTip(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 11))
	for range 30 {
		f := newFakeChain(t)
		ids := [][32]byte{f.hc.genesis}
		var parked [][32]byte
		for i := range 200 {
			switch k := r.IntN(20); {
			case k < 16:
				parent := ids[max(0, len(ids)-1-r.IntN(6))]
				if f.hc.IsInvalid(parent) {
					continue
				}
				h := f.hc.byID[parent].height
				var id [32]byte
				id[0], id[1], id[2], id[3] = byte(r.IntN(256)), byte(i), byte(h), 1
				n := &node{id: id, height: h + 1, work: f.hc.workOf(parent),
					header: &Header{Version: 1, PrevBlock: parent, Height: uint32(h + 1)}}
				n.work.Add(n.work, f.hc.workOf(f.hc.genesis).SetInt64(int64(90+r.IntN(20))))
				f.hc.mu.Lock()
				f.hc.byID[id] = n
				if parent == f.hc.tip.id {
					f.hc.setTipLocked(n)
				} else if f.hc.usableLocked(n) {
					f.hc.maybeReorgLocked(n)
				}
				f.hc.mu.Unlock()
				ids = append(ids, id)
			case k < 18:
				id := ids[r.IntN(len(ids))]
				if _, _, err := f.hc.Park(id); err == nil {
					parked = append(parked, id)
				}
			case k < 19 && len(parked) > 0:
				f.hc.Unpark(parked[r.IntN(len(parked))])
			default:
				f.hc.Invalidate(ids[len(ids)-1])
			}
			checkActive(t, f.hc)
			f.hc.mu.RLock()
			if !f.hc.usableLocked(f.hc.tip) {
				t.Fatal("the tip is on an unusable block")
			}
			f.hc.mu.RUnlock()
		}
	}
}

func TestHeadersFromALocator(t *testing.T) {
	hc, hs := mainChain(t, RegTest, 300)
	if got := hc.HeadersFrom(nil, 5); len(got) != 5 || got[0].Height != hs[0].Height+1 {
		t.Fatalf("an empty locator: %d headers", len(got))
	}
	if got := hc.HeadersFrom([][32]byte{{0xEE}, hs[290].ID(), hs[10].ID()}, 2000); len(got) != 10 || got[9].ID() != hs[300].ID() {
		t.Fatalf("a locator at 290 of 300: %d headers", len(got))
	}
	if got := hc.HeadersFrom([][32]byte{hs[300].ID()}, 2000); len(got) != 0 {
		t.Fatalf("a locator at the tip: %d headers", len(got))
	}
	// A block off the active branch is not a place to start from.
	side := branchHeaders(hs[298], 1, 5)[0]
	if err := hc.LoadHeader(side); err != nil {
		t.Fatal(err)
	}
	if got := hc.HeadersFrom([][32]byte{side.ID(), hs[200].ID()}, 3); len(got) != 3 || got[0].Height != hs[201].Height {
		t.Fatal("a side block was taken as the start")
	}
	loc := hc.Locator()
	if loc[0] != hs[300].ID() || loc[len(loc)-1] != hc.GenesisID() || loc[10] != hs[290].ID() || loc[11] != hs[288].ID() {
		t.Fatal("the locator's steps changed")
	}
}

// extendReal adds n headers with consensus bits, the lanes alternating, spaced secs apart.
func extendReal(t *testing.T, hc *HeaderChain, parent *Header, n int, secs uint32, salt uint64) ([]*Header, bool, error) {
	t.Helper()
	var out []*Header
	moved := false
	for range n {
		lane := mh.LaneC
		if parent.Lane == mh.LaneC {
			lane = mh.LaneG
		}
		bits, err := hc.NextBitsOn(parent.ID(), lane)
		if err != nil {
			t.Fatal(err)
		}
		h := &Header{Version: 1, PrevBlock: parent.ID(), Bits: bits, Height: parent.Height + 1,
			Time: parent.Time + secs, Lane: lane, Nonce: salt}
		m, err := hc.AddHeader(h, acceptPoW{})
		if err != nil {
			return out, moved, err
		}
		moved = moved || m
		out = append(out, h)
		parent = h
	}
	return out, moved, nil
}

// liveClock makes the chain's clock follow the time of its tip: every block arrives when it was
// mined, as on a node that never left the network. The chain calls the clock under its own lock.
func liveClock(hc *HeaderChain) {
	hc.now = func() time.Time { return time.Unix(int64(hc.tip.header.Time), 0) }
}

// A tip that turns out to be unusable goes one block back, not to a branch the reorg rules refused.
func TestAnUnusableTipKeepsTheReorgRules(t *testing.T) {
	for _, tc := range []struct {
		name           string
		finalize, park bool
	}{{"parked, finality", true, true}, {"invalid, finality", true, false},
		{"parked, MESS", false, true}, {"invalid, MESS", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			a := finalityKey(1)
			w := window{}.mined(1, 400, a)
			f := NewFinalityState([32]byte{})
			hc := NewHeaderChain(RegTest, RegtestGenesis(), f)
			liveClock(hc)
			common, _, err := extendReal(t, hc, RegtestGenesis(), 100, 30, 0)
			if err != nil {
				t.Fatal(err)
			}
			ours, _, err := extendReal(t, hc, common[99], 78, 30, 1)
			if err != nil {
				t.Fatal(err)
			}
			other, moved, err := extendReal(t, hc, common[99], 106, 22, 2)
			if err != nil || moved {
				t.Fatalf("setup: the heavier branch moved the tip %v, %v", moved, err)
			}
			more, _, err := extendReal(t, hc, ours[77], 4, 30, 1)
			if err != nil {
				t.Fatal(err)
			}
			tip := more[3]
			if hc.workOf(other[105].ID()).Cmp(hc.workOf(tip.ID())) <= 0 {
				t.Fatal("setup: the other branch is not the heavier one")
			}
			if tc.finalize {
				signAll(t, f, quorumsOf(w)(102), 102, ours[1].ID(), a)
				f.UpdateOn(182, hc.BlockIDAt, quorumsOf(w), hc.HoldActive)
				if got, _, ok := f.Finalized(); !ok || got != 102 {
					t.Fatalf("setup: finalized %d", got)
				}
			}
			next, _, err := extendReal(t, hc, tip, 1, 30, 3)
			if err != nil {
				t.Fatal(err)
			}
			if tc.park {
				_, _, err = hc.Park(next[0].ID())
			} else {
				_, _, err = hc.Invalidate(next[0].ID())
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, h, id := hc.Tip(); id != tip.ID() {
				t.Fatalf("the tip went to %d, not one block back", h)
			}
			checkActive(t, hc)
			if tc.finalize {
				if _, _, err := extendReal(t, hc, other[105], 1, 22, 2); !errors.Is(err, ErrForkTooDeep) {
					t.Fatalf("the refused branch grows: %v", err)
				}
			}
			if tc.park { // the body comes after all; the refused heavier branch does not stand in the way
				if moved, err := hc.Unpark(next[0].ID()); err != nil || !moved {
					t.Fatalf("the unparked block did not come back: %v %v", moved, err)
				}
			}
		})
	}
}

// A branch that forks at the unusable block's parent takes over at once: there is nothing on our
// side of the fork for it to beat.
func TestTheHonestBranchReplacesAnInvalidOne(t *testing.T) {
	hc := NewHeaderChain(RegTest, RegtestGenesis(), nil)
	common, _, err := extendReal(t, hc, RegtestGenesis(), 50, 30, 0)
	if err != nil {
		t.Fatal(err)
	}
	bad, _, err := extendReal(t, hc, common[49], 60, 30, 1)
	if err != nil {
		t.Fatal(err)
	}
	good, _, err := extendReal(t, hc, common[49], 40, 30, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := hc.Invalidate(bad[0].ID()); err != nil {
		t.Fatal(err)
	}
	if _, _, id := hc.Tip(); id != good[39].ID() {
		t.Fatal("the tip is not on the good branch")
	}
}

// Parked blocks that can no longer win are forgotten; the finalized branch never is.
func TestLostParkedBlocksAreForgotten(t *testing.T) {
	a := finalityKey(1)
	w := window{}.mined(1, 400, a)
	f := NewFinalityState([32]byte{})
	hc, hs := finalityChain(t, f, 200)
	low := branchHeaders(hs[90], 1, 7)[0]
	high := branchHeaders(hs[150], 1, 8)[0]
	for _, h := range []*Header{low, high} {
		if err := hc.LoadHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, _, err := hc.Park(h.ID()); err != nil {
			t.Fatal(err)
		}
	}
	if got := hc.ForgetLostParked(); got != 0 {
		t.Fatalf("forgot %d parked blocks with nothing final", got)
	}
	signAll(t, f, quorumsOf(w)(100), 100, hs[100].ID(), a)
	f.Update(200, hc.BlockIDAt, quorumsOf(w))
	if _, _, err := hc.Park(hs[95].ID()); err != nil {
		t.Fatal(err)
	}
	if got := hc.ForgetLostParked(); got != 1 || hc.IsParked(low.ID()) || !hc.IsParked(hs[95].ID()) {
		t.Fatalf("forgot %d; below finality still parked %v, the way to the finalized block %v",
			got, hc.IsParked(low.ID()), hc.IsParked(hs[95].ID()))
	}
	if moved, _ := hc.Unpark(hs[95].ID()); !moved {
		t.Fatal("the finalized branch did not come back")
	}
	if !hc.IsParked(high.ID()) {
		t.Fatal("a parked block above finality was forgotten")
	}
}

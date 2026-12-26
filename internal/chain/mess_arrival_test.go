package chain

import (
	"errors"
	"math"
	"math/big"
	"math/rand/v2"
	"testing"
	"time"

	"powmachina/internal/mh"
)

// MESS and the time a node has really held its branch.
//
// The first half works on a chain put together by hand, with the arrival of every block written in.
// The second half mines: two lanes with the real retarget, rotation and normalized work, PoW replaced
// by an exponential draw, so a miner's share of the network decides how fast its branch grows.

// heldChain loads `n` blocks on the regtest genesis, 30 s apart, each with the arrival seen(h) gives
// it (zero: none recorded). The clock is the returned pointer; it starts one block time after the tip.
func heldChain(t *testing.T, n int, seen func(h *Header) int64) (*HeaderChain, []*Header, *int64) {
	t.Helper()
	g := RegtestGenesis()
	hc := NewHeaderChain(RegTest, g, nil)
	now := new(int64)
	hc.now = func() time.Time { return time.Unix(*now, 0) }
	hs := append([]*Header{g}, branchHeaders(g, n, 0)...)
	for _, h := range hs[1:] {
		if err := hc.LoadHeaderSeen(h, seen(h)); err != nil {
			t.Fatal(err)
		}
	}
	*now = int64(hs[n].Time) + int64(netSecs)
	return hc, hs, now
}

func messAge(hc *HeaderChain, fork *Header) int64 {
	hc.mu.RLock()
	defer hc.mu.RUnlock()
	return hc.messAgeLocked(hc.byID[fork.ID()])
}

func onTime(h *Header) int64 { return int64(h.Time) }

// A node that heard every block when it was mined defends its chain by the header times, as it
// always did — and hearing the blocks again changes nothing.
func TestMessAgeOfAChainHeldAllAlong(t *testing.T) {
	hc, hs, now := heldChain(t, 900, onTime)
	for _, depth := range []int{1, 2, 3, 10, 120, 840, 899} {
		fork := hs[900-depth]
		if got, want := messAge(hc, fork), int64(depth)*int64(netSecs); got != want {
			t.Fatalf("a fork %d blocks deep is %d s old, by the headers %d", depth, got, want)
		}
	}
	// Hours later every header is announced again, by the network and by a restore.
	*now += 3 * 3600
	for _, h := range hs[1:] {
		if _, err := hc.AddHeader(h, acceptPoW{}); !errors.Is(err, ErrDuplicate) {
			t.Fatalf("a header we hold was taken again: %v", err)
		}
		if err := hc.LoadHeaderSeen(h, *now); !errors.Is(err, ErrDuplicate) {
			t.Fatalf("a header we hold was loaded again: %v", err)
		}
		if seen, ok := hc.SeenAt(h.ID()); !ok || seen != int64(h.Time) {
			t.Fatalf("height %d: the arrival moved to %d", h.Height, seen)
		}
	}
	if got, want := messAge(hc, hs[60]), int64(840)*int64(netSecs); got != want {
		t.Fatalf("after the headers came again the fork is %d s old, not %d", got, want)
	}
}

// A datadir from before arrivals were kept: the header times stand in for them.
func TestMessAgeWithoutRecordedArrivals(t *testing.T) {
	hc, hs, _ := heldChain(t, 900, func(*Header) int64 { return 0 })
	if _, ok := hc.SeenAt(hs[900].ID()); ok {
		t.Fatal("an arrival nobody recorded is reported")
	}
	for _, depth := range []int{1, 3, 120, 840} {
		if got, want := messAge(hc, hs[900-depth]), int64(depth)*int64(netSecs); got != want {
			t.Fatalf("a fork %d blocks deep is %d s old, by the headers %d", depth, got, want)
		}
	}
}

// A branch that came in one piece is as old as the node has held it, and grows old from there — up
// to what its headers say and no further.
func TestMessAgeOfABranchThatCameInOnePiece(t *testing.T) {
	hc, hs, now := heldChain(t, 900, onTime)
	arrived := int64(hs[900].Time) // everything above 60 came at once, when the last block was mined
	hc.mu.Lock()
	for _, h := range hs[61:] {
		hc.byID[h.ID()].seen = arrived
	}
	hc.mu.Unlock()

	byHeaders := int64(840) * int64(netSecs)
	for _, held := range []int64{0, 10, 600, 3600, byHeaders - 1, byHeaders, byHeaders + 5000} {
		*now = arrived + held
		if got, want := messAge(hc, hs[60]), min(held, byHeaders); got != want {
			t.Fatalf("held for %d s: the fork is %d s old, expected %d", held, got, want)
		}
	}
	// The part the node did hold is not touched: a fork above the batch's first block is as young.
	*now = arrived + 10
	if got := messAge(hc, hs[500]); got != 10 {
		t.Fatalf("a fork inside the batch is %d s old", got)
	}
}

// One block the node saw hours ago does not make a branch old when the rest of it came just now.
func TestMessAgeIsNotSetByOnePlantedBlock(t *testing.T) {
	hc, hs, now := heldChain(t, 900, onTime)
	arrived := int64(hs[900].Time)
	hc.mu.Lock()
	for _, h := range hs[62:] { // 61 was seen when it was mined, seven hours before the rest
		hc.byID[h.ID()].seen = arrived
	}
	hc.mu.Unlock()
	*now = arrived + 10
	if got := messAge(hc, hs[60]); got != 20 {
		t.Fatalf("the fork is %d s old; half of the branch has been here for 10 s", got)
	}
	// The other way round — only the newest blocks are fresh — is a node that was there all along.
	hc.mu.Lock()
	for _, h := range hs[62:] {
		hc.byID[h.ID()].seen = int64(h.Time)
	}
	hc.mu.Unlock()
	*now = arrived + int64(netSecs)
	if got, want := messAge(hc, hs[60]), int64(840)*int64(netSecs); got != want {
		t.Fatalf("the fork is %d s old, by the headers %d", got, want)
	}
}

// A clock that went backwards makes the node's blocks arrive in the future. The age is then zero —
// the most work wins — and never negative or large.
func TestMessAgeWhenTheClockWentBack(t *testing.T) {
	hc, hs, now := heldChain(t, 900, onTime)
	hc.mu.Lock()
	for _, h := range hs[1:] {
		hc.byID[h.ID()].seen = int64(h.Time) + 86400 // recorded by a clock a day ahead
	}
	hc.mu.Unlock()
	for _, back := range []int64{0, 1, 3600} {
		*now = int64(hs[900].Time) + back
		for _, depth := range []int{1, 120, 840} {
			if got := messAge(hc, hs[900-depth]); got != 0 {
				t.Fatalf("the clock is behind the arrivals and a fork %d deep is %d s old", depth, got)
			}
		}
	}
	work := big.NewInt(1000)
	if !AcceptsReorg(work, big.NewInt(1001), messAge(hc, hs[60])) || AcceptsReorg(work, work, messAge(hc, hs[60])) {
		t.Fatal("at age zero the branch with more work wins, and only that one")
	}
	// Once the clock has passed the arrivals the age counts from them again.
	*now = int64(hs[900].Time) + 86400 + 50
	if got := messAge(hc, hs[899]); got != int64(netSecs) {
		t.Fatalf("a fork one block deep is %d s old", got)
	}
}

// --- mining ---

var mineParams = NetParams{
	Name: "minesim", Magic: [4]byte{'M', 'S', 'I', 'M'}, PowLimitBits: MaxTargetBits,
	GenesisLaneBits: [2]uint32{0x1c0fffff, 0x1b0fffff},
	Forks: []ForkAt{{Fork: ForkWitnessCommitment}, {Fork: ForkSignedNetwork}, {Fork: ForkLockTime},
		{Fork: ForkStrictOutputs}, {Fork: ForkLaneDifficulty}},
}

// minedHeader is a header and the moment it was found.
type minedHeader struct {
	h  *Header
	at float64
}

func workFloat(x *big.Int) float64 { f, _ := new(big.Float).SetInt(x).Float64(); return f }

func bitsWork(bits uint32) float64 { w, _ := Work(bits); return workFloat(w) }

// mineChain is a chain to mine on: nothing is ever too far in the future for it.
func mineChain() (*HeaderChain, *Header) {
	g := &Header{Version: 1, Time: 1_700_000_000, Bits: MaxTargetBits, Lane: mh.LaneC}
	hc := NewHeaderChain(mineParams, g, nil)
	hc.now = func() time.Time { return time.Unix(1<<40, 0) }
	return hc, g
}

// mineOn finds the next block on `tip` and files it in `hc`. Every lane with hashrate races; rate 1
// is the hashrate that finds a block of the lane's first difficulty in a minute. A lane the rotation
// blocks can only start once the header time may pass the parent's by 300 s. The header carries the
// time it was found at, never below its parent's.
func mineOn(t *testing.T, hc *HeaderChain, tip *Header, now float64, rate [2]float64, rng *rand.Rand, salt uint64) minedHeader {
	t.Helper()
	hc.mu.RLock()
	parent := hc.byID[tip.ID()]
	recent := hc.recentLanesLocked(parent, MaxSameLaneRun)
	var bits [2]uint32
	for _, l := range mh.Lanes {
		b, err := hc.nextBitsLocked(parent, l)
		if err != nil {
			hc.mu.RUnlock()
			t.Fatal(err)
		}
		bits[l] = b
	}
	hc.mu.RUnlock()
	found, lane, relief := math.Inf(1), mh.LaneC, false
	for _, l := range mh.Lanes {
		if rate[l] <= 0 {
			continue
		}
		start, late := now, false
		if !LaneAllowed(recent, l) {
			late = true
			start = math.Max(now, float64(tip.Time)+301)
		}
		base := bitsWork(mineParams.GenesisLaneBits[l]) / 60
		if at := start + rng.ExpFloat64()*bitsWork(bits[l])/(rate[l]*base); at < found {
			found, lane, relief = at, l, late
		}
	}
	ts := max(uint32(found), tip.Time)
	if relief && ts <= tip.Time+300 {
		ts = tip.Time + 301
	}
	h := &Header{Version: 1, PrevBlock: tip.ID(), Bits: bits[lane], Height: tip.Height + 1, Time: ts, Lane: lane, Nonce: salt}
	if _, err := hc.AddHeader(h, acceptPoW{}); err != nil {
		t.Fatalf("height %d lane %v: %v", h.Height, lane, err)
	}
	return minedHeader{h: h, at: found}
}

// A node that was away — or is new — hears a small miner's private branch first, with hours on its
// headers. It must not defend that branch against the real chain: it never saw it grow.
func TestMessDoesNotCaptureAReturningNode(t *testing.T) {
	for _, tc := range []struct {
		share, hours float64
		planted      bool // the miner's first block reached the node, alone, just before it left
	}{
		{0.02, 2, false}, {0.04, 2, false}, {0.06, 2, false}, {0.10, 2, false},
		{0.02, 8, false}, {0.04, 8, false}, {0.06, 8, false}, {0.10, 8, false},
		{0.04, 8, true}, {0.10, 2, true}, {0.10, 8, true},
	} {
		rng := rand.New(rand.NewPCG(7, 7))
		network, g := mineChain() // the honest network, only to mine on
		node, _ := mineChain()    // the node under test
		var clock float64
		node.now = func() time.Time { return time.Unix(int64(clock)+1, 0) }
		hear := func(h *Header) (bool, error) { return node.AddHeader(h, acceptPoW{}) }

		tip, now := g, float64(g.Time)
		for range 1500 {
			b := mineOn(t, network, tip, now, [2]float64{1, 1}, rng, 0)
			tip, now = b.h, b.at
			clock = b.at
			if _, err := hear(b.h); err != nil {
				t.Fatal(err)
			}
		}
		fork, left := tip, now // the node leaves here

		private, _ := mineChain()
		for h := uint64(1); h <= uint64(fork.Height); h++ {
			id, _ := network.BlockIDAt(h)
			hdr, _ := network.HeaderByID(id)
			if err := private.LoadHeader(hdr); err != nil {
				t.Fatal(err)
			}
		}
		back := left + tc.hours*3600
		var honest, theirs []*Header
		for tip, now := fork, left; ; {
			b := mineOn(t, network, tip, now, [2]float64{1, 1}, rng, 0)
			if b.at > back {
				break
			}
			honest = append(honest, b.h)
			tip, now = b.h, b.at
		}
		for tip, now := fork, left; ; {
			b := mineOn(t, private, tip, now, [2]float64{tc.share, tc.share}, rng, 1)
			if b.at > back {
				break
			}
			if tc.planted && len(theirs) == 0 {
				clock = b.at // the node hears this one block, then leaves
				if moved, err := hear(b.h); err != nil || !moved {
					t.Fatalf("the planted block: moved %v, %v", moved, err)
				}
			}
			theirs = append(theirs, b.h)
			tip, now = b.h, b.at
		}
		// By the old rule these are the cases that end on the private branch, so the test has teeth.
		forkWork := network.workOf(fork.ID())
		honestWork := new(big.Int).Sub(network.workOf(honest[len(honest)-1].ID()), forkWork)
		theirWork := new(big.Int).Sub(private.workOf(theirs[len(theirs)-1].ID()), forkWork)
		byHeaders := int64(theirs[len(theirs)-1].Time) - int64(fork.Time)
		wouldCapture := !AcceptsReorg(theirWork, honestWork, byHeaders)

		// The node comes back and the private branch is the first answer it gets.
		clock = back + 5
		for _, h := range theirs {
			if _, err := hear(h); err != nil && !errors.Is(err, ErrDuplicate) {
				t.Fatalf("the private branch: %v", err)
			}
		}
		if _, _, id := node.Tip(); id != theirs[len(theirs)-1].ID() {
			t.Fatal("setup: the node did not take the first branch it heard")
		}
		clock = back + 15
		for _, h := range honest {
			if _, err := hear(h); err != nil {
				t.Fatalf("an honest header at height %d was refused: %v", h.Height, err)
			}
		}
		_, _, id := node.Tip()
		t.Logf("miner with %2.0f%% of both lanes, %2.0f h away, planted %v: honest %d blocks, private %d, work %.1fx, by header times MESS asked %.1fx (captured: %v)",
			tc.share*100, tc.hours, tc.planted, len(honest), len(theirs),
			workFloat(honestWork)/workFloat(theirWork), MessMultiplier(byHeaders), wouldCapture)
		if id != honest[len(honest)-1].ID() {
			t.Fatalf("miner with %.0f%% of both lanes, node away %.0f h (planted %v): the node stays on the private branch",
				tc.share*100, tc.hours, tc.planted)
		}
	}
}

// The other side of the same rule. A node that was there while its chain grew keeps the whole of
// MESS: a branch with three times the work is refused. A node that got the same chain in one piece a
// moment ago has nothing of its own to defend yet, and the most work wins — as on a first sync.
func TestMessDefendsOnlyWhatTheNodeSawArrive(t *testing.T) {
	for _, live := range []bool{true, false} {
		rng := rand.New(rand.NewPCG(11, 3))
		network, g := mineChain()
		node, _ := mineChain()
		var clock float64
		node.now = func() time.Time { return time.Unix(int64(clock)+1, 0) }

		var ours []minedHeader
		tip, now := g, float64(g.Time)
		for range 1500 {
			b := mineOn(t, network, tip, now, [2]float64{1, 1}, rng, 0)
			tip, now = b.h, b.at
			clock = b.at
			if _, err := node.AddHeader(b.h, acceptPoW{}); err != nil {
				t.Fatal(err)
			}
		}
		fork, start := tip, now
		rival, _ := mineChain()
		for h := uint64(1); h <= uint64(fork.Height); h++ {
			id, _ := network.BlockIDAt(h)
			hdr, _ := network.HeaderByID(id)
			if err := rival.LoadHeader(hdr); err != nil {
				t.Fatal(err)
			}
		}
		end := start + 2*3600
		for tip, now := fork, start; ; {
			b := mineOn(t, network, tip, now, [2]float64{1, 1}, rng, 0)
			if b.at > end {
				break
			}
			ours = append(ours, b)
			tip, now = b.h, b.at
		}
		var theirs []*Header
		for tip, now := fork, start; ; {
			b := mineOn(t, rival, tip, now, [2]float64{3, 3}, rng, 1)
			if b.at > end {
				break
			}
			theirs = append(theirs, b.h)
			tip, now = b.h, b.at
		}
		for _, b := range ours {
			if live {
				clock = b.at
			} else {
				clock = end
			}
			if _, err := node.AddHeader(b.h, acceptPoW{}); err != nil {
				t.Fatal(err)
			}
		}
		clock = end + 10
		for _, h := range theirs {
			if _, err := node.AddHeader(h, acceptPoW{}); err != nil {
				t.Fatalf("the rival branch: %v", err)
			}
		}
		forkWork := network.workOf(fork.ID())
		ourWork := new(big.Int).Sub(network.workOf(ours[len(ours)-1].h.ID()), forkWork)
		theirWork := new(big.Int).Sub(rival.workOf(theirs[len(theirs)-1].ID()), forkWork)
		if theirWork.Cmp(ourWork) <= 0 {
			t.Fatal("setup: the rival branch is not the heavier one")
		}
		_, _, id := node.Tip()
		if onOurs := id == ours[len(ours)-1].h.ID(); onOurs != live {
			t.Fatalf("held live %v, rival work %.1fx: the node is on its own branch %v",
				live, workFloat(theirWork)/workFloat(ourWork), onOurs)
		}
	}
}

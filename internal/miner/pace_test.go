package miner

import (
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"math/big"
	"sync"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/work"
)

func targetOf(n *big.Int) (out [32]byte) {
	n.FillBytes(out[:])
	return out
}

// A tightened target is the job's target halved, and it stops at the block's: past that the miner would
// be throwing blocks away.
func TestTaskTargetStopsAtTheBlock(t *testing.T) {
	block, err := chain.CompactToTarget(chain.RegtestTargetBits)
	if err != nil {
		t.Fatal(err)
	}
	blockN := new(big.Int).SetBytes(block[:])
	j := &work.Job{Lane: mh.LaneC, Target: targetOf(new(big.Int).Lsh(blockN, 4))} // a share 16× easier than a block
	binary.LittleEndian.PutUint32(j.PoW[72:76], chain.RegtestTargetBits)
	tk := newTask(j)
	if tk.block != block {
		t.Fatalf("the block target read from the header is %x, want %x", tk.block, block)
	}
	if got := tk.target(0); got != j.Target {
		t.Fatal("an untightened target is not the job's")
	}
	if got, want := tk.target(3), targetOf(new(big.Int).Lsh(blockN, 1)); got != want {
		t.Fatalf("three halvings give %x, want %x", got, want)
	}
	for _, n := range []uint32{4, 5, 64} {
		if got := tk.target(n); got != block {
			t.Fatalf("%d halvings went past the block target: %x", n, got)
		}
	}
	// The node's own stratum at the easiest difficulty: the job's target is the block's already.
	j.Target = block
	if got := newTask(j).target(7); got != block {
		t.Fatalf("a job at the block target was tightened: %x", got)
	}
}

func TestRetune(t *testing.T) {
	l := &lane{id: mh.LaneC}
	t0 := time.Unix(1_000, 0)
	l.retune(t0) // the first call only starts the clock

	l.seen = 94 // 47 a second: what a 740 H/s CPU finds at a share target of 16 hashes
	n, changed := l.retune(t0.Add(2 * time.Second))
	if !changed || n != 6 {
		t.Fatalf("47/s gave %d halvings (changed %v), want 6", n, changed)
	}

	l.seen = 2 // the aim: under a solution a second, nothing to do
	if n, changed = l.retune(t0.Add(4 * time.Second)); changed {
		t.Fatalf("1/s changed the target to %d", n)
	}
	l.seen = 6
	if n, changed = l.retune(t0.Add(12 * time.Second)); changed {
		t.Fatalf("0.8/s over ten seconds changed the target to %d", n)
	}

	// The pool raised its difficulty: the lane is quiet, so it gives the halvings back one at a time.
	l.seen = 1
	if n, changed = l.retune(t0.Add(22 * time.Second)); !changed || n != 5 {
		t.Fatalf("a quiet lane went to %d (changed %v), want 5", n, changed)
	}
	l.tighten.Store(0)
	l.seen = 0
	if n, changed = l.retune(t0.Add(40 * time.Second)); changed || n != 0 {
		t.Fatalf("a quiet lane with nothing to give back changed to %d", n)
	}
}

// shareFeed hands out one lane C job whose share target every hash meets, and records what comes back.
type shareFeed struct {
	job *work.Job
	mu  sync.Mutex
	got []uint64
}

func (f *shareFeed) Run(lanes []mh.Lane, set func(mh.Lane, *work.Job), quit <-chan struct{}) error {
	set(mh.LaneC, f.job)
	<-quit
	return nil
}

func (f *shareFeed) Submit(j *work.Job, nonce uint64) (bool, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, nonce)
	return true, false, nil
}

// On the CPU every hash of a job at a pool's easy starting target is a share, and until the lane has
// tightened the target the pace lets a couple of them a second through. The block among them — here
// one hash in 64 — lies behind more shares than that, and is submitted all the same: the thread has
// the hash in hand and says it is a block.
//
// The flood lasts only the second or two until retune answers it, so every attempt takes a miner of
// its own, and one whose block came after the target was tightened says nothing and is not counted.
func TestCPUBlockSurvivesAFloodOfShares(t *testing.T) {
	if raceEnabled {
		t.Skip("with -race light RandomX is far too slow")
	}
	const bits = 0x2003ffff // one hash in 64 is a block
	block, err := chain.CompactToTarget(bits)
	if err != nil {
		t.Fatal(err)
	}
	rx, err := mh.NewRandomXForMiner(0, false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer rx.Close()
	h, err := mh.NewHasherWithRandomX(rx)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	// attempt mines one job on a new miner. said: the job had a block behind the pace and the lane
	// was still at the job's own target when the thread reached it.
	attempt := func(try int) (said bool) {
		feed := newHandFeed()
		m := New(Options{Params: chain.RegTest, Threads: 1, Light: true, NoAffinity: true, Log: log.New(io.Discard, "", 0)})
		quit := make(chan struct{})
		done := make(chan error, 1)
		go func() { done <- m.Run(feed, quit) }()
		defer func() { close(quit); <-done }()
		<-feed.ready
		l := m.lanes[mh.LaneC]

		j := testJob(mh.LaneC, fmt.Sprintf("flood%d", try), true)
		binary.LittleEndian.PutUint32(j.PoW[72:76], bits)
		feed.set(mh.LaneC, j)
		// The one thread walks the nonces from the task's base. The first block among them, by the
		// reference:
		first := l.job.Load().base
		at := -1
		for i := 0; i < 64 && at < 0; i++ {
			hdr := j.PoW
			out, err := h.HashLaneC(&hdr, first+uint64(i))
			if err != nil {
				t.Fatal(err)
			}
			if mh.MeetsTarget(&out, &block) {
				at = i
			}
		}
		if at < 8 {
			return false // none, or one the pace lets through anyway
		}
		for deadline := time.Now().Add(time.Minute); m.DeviceHashes[0].Load() < uint64(at)+1; {
			if time.Now().After(deadline) {
				t.Fatal("the thread never got as far as the block")
			}
			time.Sleep(time.Millisecond)
		}
		if l.tighten.Load() != 0 {
			return false // the flood was over before the block
		}
		ok := false
		for deadline := time.Now().Add(10 * time.Second); !ok && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			for _, s := range feed.sent(j) {
				ok = ok || s.nonce == first+uint64(at)
			}
		}
		if !ok {
			t.Fatalf("job %d: the block at nonce +%d, behind %d shares, was never submitted (%d submits)", try, at, at, len(feed.sent(j)))
		}
		return true
	}
	said := 0
	for try := 0; try < 60 && said < 3; try++ {
		if attempt(try) {
			said++
		}
	}
	if said < 3 {
		t.Fatalf("only %d jobs had a block behind the pace", said)
	}
}

// A lane that had work for 10 of 40 seconds and did 5,000 hashes in them hashes at 500 a second, not
// at 125.
func TestMeasureLeavesOutSecondsWithoutWork(t *testing.T) {
	l := &lane{id: mh.LaneG}
	job := &task{job: &work.Job{Lane: mh.LaneG}}
	t0 := time.Unix(2_000, 0)
	var hashes uint64
	var got float64
	var reported bool
	for s := 0; s <= 40; s++ {
		busy := s >= 5 && s <= 15 // work from second 5 to second 15
		if busy {
			l.job.Store(job)
		} else {
			l.job.Store(nil)
		}
		if s > 5 && s <= 15 {
			hashes += 500
		}
		if rate, ok := l.measure(t0.Add(time.Duration(s)*time.Second), hashes); ok {
			got, reported = rate, true
		}
	}
	if !reported {
		t.Fatal("nothing was reported in 40 seconds")
	}
	if got != 500 {
		t.Fatalf("the rate is %.1f H/s, want 500", got)
	}

	// Under five seconds of work in a stretch says nothing — it is carried over, not reported.
	l = &lane{id: mh.LaneG}
	l.job.Store(job)
	l.measure(t0, 0)
	l.measure(t0.Add(2*time.Second), 1000)
	l.job.Store(nil)
	if _, ok := l.measure(t0.Add(40*time.Second), 1000); ok {
		t.Fatal("two seconds of work were reported as a rate")
	}
}

// A pool sends the same header again with every new share target. Two tasks made from one job must not
// start at the same nonce, or the miner searches the same stretch each time and a block outside it is
// never found.
func TestTheSameJobIsSearchedFromAnotherPlace(t *testing.T) {
	j := &work.Job{}
	seen := map[uint64]bool{}
	for range 8 {
		seen[newTask(j).base] = true
	}
	if len(seen) < 8 {
		t.Fatalf("8 tasks of one job start at %d places", len(seen))
	}
	// the top byte of a nonce tells the cards apart, the base must leave it alone
	if b := newTask(j).base; b>>56 != 0 {
		t.Fatalf("the base %x reaches into the card's bits", b)
	}
}

package miner

import (
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"sync"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/work"
)

// poolFeed is a node's stratum door on regtest, as far as the miner sees it: the connection may send
// 4 submits a second (40 at once, internal/stratum shareRate/shareBurst), a submit for a job that is
// not the current one is stale, and a block for the current job moves the chain on and brings a new
// job. A refused submit over the limit costs nothing but still gets no block in.
type poolFeed struct {
	set   func(mh.Lane, *work.Job)
	ready chan struct{}

	mu       sync.Mutex
	cur      *work.Job
	height   int
	tokens   float64
	tokensAt time.Time
	submits  int
	limited  int
	stale    int
	// solo: no limit on the submits, each takes a millisecond (an RPC round trip to a local node).
	solo bool
}

const cdBits = 0x2100ffff // the easiest target the bits can say: all but one hash in 65 536 is a block

// floodGPU is a card as fast as a real one against a regtest target: a launch takes 50 ms and every
// nonce of it is a hit (4 096 of them — a kernel's hit buffer). Hash is the reference, so the
// miner's own checks of the card (verifyGPU, checkCard) are the real ones.
type floodGPU struct{ fakeGPU }

func (g *floodGPU) Search(start uint64) ([]uint64, uint64, error) {
	time.Sleep(50 * time.Millisecond)
	hits := make([]uint64, 4096)
	for i := range hits {
		hits[i] = start + uint64(i)
	}
	return hits, 4096, nil
}

func (f *poolFeed) newJob() *work.Job {
	j := &work.Job{ID: fmt.Sprintf("h%d", f.height), Lane: mh.LaneG, Height: uint64(f.height + 1)}
	copy(j.PoW[:], j.ID)
	binary.LittleEndian.PutUint32(j.PoW[72:76], cdBits)
	var err error
	if j.Target, err = chain.CompactToTarget(cdBits); err != nil { // the share target of a regtest job is the block's
		panic(err)
	}
	return j
}

func (f *poolFeed) Run(lanes []mh.Lane, set func(mh.Lane, *work.Job), quit <-chan struct{}) error {
	f.mu.Lock()
	f.set, f.tokens, f.tokensAt = set, 40, time.Now()
	f.cur = f.newJob()
	j := f.cur
	f.mu.Unlock()
	set(mh.LaneG, j)
	close(f.ready)
	<-quit
	return nil
}

func (f *poolFeed) Submit(j *work.Job, nonce uint64) (bool, bool, error) {
	f.mu.Lock()
	f.submits++
	if f.solo {
		f.mu.Unlock()
		time.Sleep(time.Millisecond)
		f.mu.Lock()
		f.tokens = 40
	}
	now := time.Now()
	f.tokens = min(40, f.tokens+now.Sub(f.tokensAt).Seconds()*4)
	f.tokensAt = now
	if f.tokens < 1 {
		f.limited++
		f.mu.Unlock()
		return false, false, nil // "too many shares"
	}
	f.tokens--
	if j != f.cur {
		f.stale++
		f.mu.Unlock()
		return false, false, nil // "stale job"
	}
	f.height++
	f.cur = f.newJob()
	next := f.cur
	f.mu.Unlock()
	f.set(mh.LaneG, next)
	return true, true, nil
}

// On regtest every (other) hash of a card is a block. The chain must keep growing.
func TestRegtestCardKeepsFindingBlocks(t *testing.T) { regtestCard(t, false) }

// The same against a local node's RPC: nothing limits the submits but the round trip.
func TestRegtestCardKeepsFindingBlocksSolo(t *testing.T) { regtestCard(t, true) }

func regtestCard(t *testing.T, solo bool) {
	if raceEnabled {
		t.Skip("the fake card hashes with the reference code")
	}
	feed := &poolFeed{ready: make(chan struct{}), solo: solo}
	m := New(Options{Params: chain.RegTest, Threads: -1, GPUs: []GPU{&floodGPU{}}, Log: log.New(io.Discard, "", 0)})
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- m.Run(feed, quit) }()
	defer func() { close(quit); <-done }()
	<-feed.ready

	var heights []int
	for i := 0; i < 6; i++ {
		time.Sleep(5 * time.Second)
		feed.mu.Lock()
		heights = append(heights, feed.height)
		t.Logf("after %2d s: height %d, submits %d (rate-limited %d, stale %d), outbox %d, launches %d, tighten %d",
			(i+1)*5, feed.height, feed.submits, feed.limited, feed.stale, len(m.lanes[mh.LaneG].out.items),
			m.DeviceHashes[1].Load()/4096, m.lanes[mh.LaneG].tighten.Load())
		feed.mu.Unlock()
	}
	if last, before := heights[5], heights[2]; last-before < 15 {
		t.Fatalf("the chain grew by %d blocks in the last 15 s (heights %v) — one block a second was there for the taking", last-before, heights)
	}
}

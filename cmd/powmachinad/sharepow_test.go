package main

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
)

// slowHasher counts its calls and takes a while, so concurrent copies of a share overlap.
type slowHasher struct {
	calls atomic.Int64
	delay time.Duration
	err   error
}

func (s *slowHasher) PoWHash(h *chain.Header) ([32]byte, error) {
	s.calls.Add(1)
	time.Sleep(s.delay)
	if s.err != nil {
		return [32]byte{}, s.err
	}
	return [32]byte{byte(h.Nonce), 0xAB}, nil
}

// A hundred copies of one share arriving at once cost one hash, and every copy gets its result.
func TestSharePoWHashesConcurrentCopiesOnce(t *testing.T) {
	var d sharePoW
	fake := &slowHasher{delay: 50 * time.Millisecond}
	h := &chain.Header{Height: 5, Nonce: 7, Lane: mh.LaneG}

	const copies = 100
	var wg sync.WaitGroup
	start := make(chan struct{})
	got := make([][32]byte, copies)
	for i := range copies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			hash, err := d.via(fake).PoWHash(h)
			if err != nil {
				t.Error(err)
			}
			got[i] = hash
		}()
	}
	close(start)
	wg.Wait()

	if n := fake.calls.Load(); n != 1 {
		t.Fatalf("%d hashes for %d copies of one share, want 1", n, copies)
	}
	if n := d.computed.Load(); n != 1 {
		t.Fatalf("computed = %d, want 1", n)
	}
	if avoided := d.avoidedFlight.Load() + d.avoidedRecent.Load(); avoided != copies-1 {
		t.Fatalf("avoided = %d, want %d", avoided, copies-1)
	}
	for i, g := range got {
		if g != got[0] || g[1] != 0xAB {
			t.Fatalf("copy %d got %x, the first %x", i, g, got[0])
		}
	}
	// A different share is a different hash.
	other := *h
	other.Nonce = 8
	if _, err := d.via(fake).PoWHash(&other); err != nil || fake.calls.Load() != 2 {
		t.Fatalf("another share: err %v, %d calls, want 2", err, fake.calls.Load())
	}
}

// A failure is handed to the copies waiting on it, but not remembered: an epoch that could not be
// built or a node closing is no property of the share.
func TestSharePoWDoesNotRememberErrors(t *testing.T) {
	var d sharePoW
	boom := errors.New("boom")
	fake := &slowHasher{err: boom}
	h := &chain.Header{Height: 5, Nonce: 7}
	if _, err := d.via(fake).PoWHash(h); !errors.Is(err, boom) {
		t.Fatalf("err %v, want boom", err)
	}
	fake.err = nil
	if _, err := d.via(fake).PoWHash(h); err != nil || fake.calls.Load() != 2 {
		t.Fatalf("after the failure: err %v, %d calls, want a second computation", err, fake.calls.Load())
	}
}

// A block's settlement check takes a recent result but computes its own rather than wait for a
// copy in flight.
func TestSharePoWRecentOrDoesNotWait(t *testing.T) {
	var d sharePoW
	slow := &slowHasher{delay: time.Second}
	fast := &slowHasher{}
	h := &chain.Header{Height: 5, Nonce: 7}
	go func() { _, _ = d.via(slow).PoWHash(h) }()
	for {
		d.mu.Lock()
		inFlight := len(d.inflight)
		d.mu.Unlock()
		if inFlight == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	began := time.Now()
	if _, err := d.recentOr(fast).PoWHash(h); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 500*time.Millisecond || fast.calls.Load() != 1 {
		t.Fatalf("the settlement check waited %v (%d own hashes) for a copy in flight", took, fast.calls.Load())
	}
	// Its own result is recent now; the next one takes it without computing.
	if _, err := d.recentOr(fast).PoWHash(h); err != nil || fast.calls.Load() != 1 {
		t.Fatalf("a recent result was computed again: err %v, %d calls", err, fast.calls.Load())
	}
}

// The recent results are bounded: the oldest goes when a new one comes to a full ring.
func TestSharePoWRecentIsBounded(t *testing.T) {
	var d sharePoW
	fake := &slowHasher{}
	for i := range sharePoWRecent + 10 {
		h := &chain.Header{Height: 5, Nonce: uint64(i)}
		if _, err := d.via(fake).PoWHash(h); err != nil {
			t.Fatal(err)
		}
	}
	if len(d.recent) != sharePoWRecent || len(d.ring) != sharePoWRecent {
		t.Fatalf("%d recent, %d in the ring, want %d", len(d.recent), len(d.ring), sharePoWRecent)
	}
	if _, err := d.via(fake).PoWHash(&chain.Header{Height: 5, Nonce: 0}); err != nil ||
		fake.calls.Load() != sharePoWRecent+11 {
		t.Fatalf("the oldest result should have been dropped: %d calls", fake.calls.Load())
	}
}

// End to end: the same share from a hundred peers at once is hashed once by the node, filed once,
// and the other copies are "known" — the outcomes stay what they were, the work does not.
func TestNodeHashesAShareFromManyPeersOnce(t *testing.T) {
	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()
	if err := node.MineBlocks(4); err != nil {
		t.Fatal(err)
	}
	s := shareOn(t, node, 9, 31)
	before := node.sharePoW.computed.Load()

	const copies = 100
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range copies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := node.acceptShare(s, "", ""); err != nil {
				t.Error(err)
			}
		}()
	}
	close(start)
	wg.Wait()

	if n := node.sharePoW.computed.Load() - before; n != 1 {
		t.Fatalf("%d hashes for %d copies of one share, want 1", n, copies)
	}
	node.stats.mu.Lock()
	accepted, known := node.stats.shares["accepted"], node.stats.shares["known"]
	node.stats.mu.Unlock()
	if accepted != 1 || known != copies-1 {
		t.Fatalf("accepted %d, known %d; want 1 and %d", accepted, known, copies-1)
	}
	if !node.shares.Has(s.ID()) {
		t.Fatal("the share is not in the pool")
	}
}

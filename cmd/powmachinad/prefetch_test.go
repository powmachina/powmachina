package main

import (
	"testing"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
)

// A block whose shares the node never saw is applied the same with the pool as with one hasher:
// over the pool its shares are hashed ahead on every hasher, with one they are hashed in a row as
// before (-pow-threads 1), and either way the block is accepted and settles them.
func TestSettlementPrefetchMatchesSingleHasher(t *testing.T) {
	for _, threads := range []int{1, 8} {
		node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
		node.epochs.threads = threads
		if err := node.MineBlocks(4); err != nil {
			t.Fatal(err)
		}
		var shares []*chain.Share
		for i := range 40 {
			shares = append(shares, shareOn(t, node, byte(1+i%5), uint64(100+i)))
		}
		before := node.sharePoW.computed.Load()
		if err := node.SubmitBlock(mineBlockWith(t, node, nil, shares...)); err != nil {
			t.Fatalf("threads %d: a block settling 40 unknown shares: %v", threads, err)
		}
		node.stats.mu.Lock()
		prefetched := node.stats.prefetchedShares
		node.stats.mu.Unlock()
		computed := node.sharePoW.computed.Load() - before
		switch threads {
		case 1:
			if prefetched != 0 || computed != 40 {
				t.Fatalf("one hasher: %d prefetched, %d computed; want 0 and 40", prefetched, computed)
			}
		default:
			// Each share once: ahead, and CheckSettlement reads the result.
			if prefetched != 40 || computed != 40 {
				t.Fatalf("a pool: %d prefetched, %d computed; want 40 and 40", prefetched, computed)
			}
		}
		// Settled: the next block cannot pay them again.
		if err := node.SubmitBlock(mineBlockWith(t, node, nil, shares[0])); err == nil {
			t.Fatalf("threads %d: a settled share was paid again", threads)
		}
		node.Close()
	}
}

// prefetchedPoW answers what was found and asks the rest for anything else.
func TestPrefetchedPoWFallsBack(t *testing.T) {
	a := &chain.Header{Height: 3, Nonce: 1}
	b := &chain.Header{Height: 3, Nonce: 2}
	rest := &slowHasher{}
	p := prefetchedPoW{found: map[[32]byte][32]byte{a.ID(): {0x11}}, rest: rest}
	if h, err := p.PoWHash(a); err != nil || h[0] != 0x11 || rest.calls.Load() != 0 {
		t.Fatalf("a found hash: %x %v, %d calls", h, err, rest.calls.Load())
	}
	if h, err := p.PoWHash(b); err != nil || h[1] != 0xAB || rest.calls.Load() != 1 {
		t.Fatalf("a hash not found: %x %v, %d calls", h, err, rest.calls.Load())
	}
}

// The hashes computed ahead are the ones CheckSettlement computes itself, and the check reads the
// same result from them: the same settled shares, in the same order, with the same units.
func TestSettlementPrefetchGivesIdenticalCheck(t *testing.T) {
	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()
	node.epochs.threads = 8
	if err := node.MineBlocks(4); err != nil {
		t.Fatal(err)
	}
	var shares []*chain.Share
	for i := range 64 {
		shares = append(shares, shareOn(t, node, byte(1+i%7), uint64(500+i)))
	}
	b := mineBlockWith(t, node, nil, shares...)
	v, err := node.chain.SettlementViewOn(b.Header.PrevBlock, nil)
	if err != nil {
		t.Fatal(err)
	}
	sequential := epochHasher{c: node.epochs}
	want, err := b.CheckSettlement(v, sequential, node.params)
	if err != nil {
		t.Fatal(err)
	}
	pre := node.prefetchSettlement(b, v, sequential)
	p, ok := pre.(prefetchedPoW)
	if !ok || len(p.found) != len(shares) {
		t.Fatalf("prefetched %T with %d hashes, want all %d", pre, len(p.found), len(shares))
	}
	headers, err := b.Settlement.Headers(v)
	if err != nil {
		t.Fatal(err)
	}
	for i, h := range headers {
		one, err := sequential.PoWHash(h)
		if err != nil || p.found[h.ID()] != one {
			t.Fatalf("share %d: ahead %x, in a row %x (%v)", i, p.found[h.ID()], one, err)
		}
	}
	got, err := b.CheckSettlement(v, pre, node.params)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("%d settled with the prefetch, %d without", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("settled share %d: %+v with the prefetch, %+v without", i, got[i], want[i])
		}
	}
}

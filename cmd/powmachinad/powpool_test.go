package main

import (
	"errors"
	"sync"
	"testing"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
)

// epochCacheWith is an epoch cache whose pools hold up to `threads` hashers.
func epochCacheWith(threads int) *epochCache {
	c := newEpochCache(mh.TestProfile)
	c.threads = threads
	return c
}

func powHeader(nonce uint64, lane mh.Lane) *chain.Header {
	return &chain.Header{Version: 1, Height: 7, Bits: chain.RegtestTargetBits, Nonce: nonce, Lane: lane}
}

// The node's PoW with a pool of hashers is the PoW of a single hasher, bit for bit, in both lanes,
// computed by many goroutines at once — and stays so across a switch of the DAG from full to light
// and back in the middle of it.
func TestEpochPoolMatchesSingleHasher(t *testing.T) {
	single := epochCacheWith(1)
	defer single.close()
	ref, err := single.forHeight(0)
	if err != nil {
		t.Skipf("the epoch cannot be built: %v", err)
	}
	if ref.pool.Size() != 1 || !ref.single {
		t.Fatalf("-pow-threads 1 built a pool of %d", ref.pool.Size())
	}
	const nonces = 24
	want := map[mh.Lane][][32]byte{}
	for _, lane := range mh.Lanes {
		for n := range uint64(nonces) {
			h, err := ref.Hash(powHeader(n, lane), false)
			if err != nil {
				t.Fatal(err)
			}
			want[lane] = append(want[lane], h)
		}
	}

	pooled := epochCacheWith(8)
	defer pooled.close()
	syncing := true
	var syncMu sync.Mutex
	pooled.setMode(dagSync, func() bool { syncMu.Lock(); defer syncMu.Unlock(); return syncing })
	if _, err := pooled.forHeight(0); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for g := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := range 2 * nonces {
				lane := mh.Lanes[(g+k)%2]
				n := uint64((g*7 + k) % nonces)
				// forHeight on every hash, as the node does: it may switch the DAG under the others.
				set, err := pooled.forHeight(7)
				if err != nil {
					t.Error(err)
					return
				}
				hdr := powHeader(n, lane)
				got, err := set.Hash(hdr, g%3 == 0)
				if err != nil {
					t.Errorf("lane %s nonce %d: %v", lane, n, err)
					return
				}
				if got != want[lane][n] {
					t.Errorf("lane %s nonce %d: the pool computed %x, a single hasher %x", lane, n, got, want[lane][n])
					return
				}
				// VerifyPoW over the pool says what the single hasher says.
				ok, err := set.VerifyPoW(hdr)
				refOK, refErr := ref.VerifyPoW(hdr)
				if ok != refOK || (err == nil) != (refErr == nil) {
					t.Errorf("lane %s nonce %d: VerifyPoW %v/%v, the single hasher %v/%v", lane, n, ok, err, refOK, refErr)
					return
				}
			}
		}()
		if g == 10 || g == 20 {
			// Flip the DAG while the first goroutines are hashing.
			syncMu.Lock()
			syncing = !syncing
			syncMu.Unlock()
		}
	}
	wg.Wait()
	set, _ := pooled.forHeight(0)
	if m := set.pool.Made(); m > 8 {
		t.Fatalf("the pool made %d hashers, its size is 8", m)
	}
}

// A set the cache evicted answers an error to a hash that still holds it — it does not hash over
// a freed DAG or a closed RandomX context.
func TestEvictedEpochRefusesToHash(t *testing.T) {
	c := epochCacheWith(4)
	defer c.close()
	s0, err := c.forHeight(0)
	if err != nil {
		t.Skipf("the epoch cannot be built: %v", err)
	}
	for e := uint64(1); e <= keepEpochs; e++ {
		if _, err := c.forHeight(e * chain.EpochBlocks); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s0.Hash(powHeader(1, mh.LaneC), false); !errors.Is(err, mh.ErrPoolClosed) {
		t.Fatalf("an evicted epoch hashed: %v", err)
	}
}

package main

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
)

// The PoW pool measured: a block's settlement check and the share throughput with -pow-threads 1
// and one per core, and what an extra hasher costs in memory. It takes minutes, so it runs only
// with POWM_BENCH=1 (go test -run PoWPoolBench -v ./cmd/powmachinad).

func benchOnly(t *testing.T) {
	if os.Getenv("POWM_BENCH") == "" {
		t.Skip("POWM_BENCH=1 to run")
	}
}

// shareIn is shareOn in a given lane.
func shareIn(t *testing.T, n *Node, lane mh.Lane, payout byte, nonce uint64) *chain.Share {
	t.Helper()
	tip, _, tipID := n.chain.Tip()
	bits, err := n.chain.NextBitsFor(lane)
	if err != nil {
		t.Fatal(err)
	}
	s := &chain.Share{Header: chain.Header{Version: 1, PrevBlock: tipID, Bits: bits, Height: tip.Height + 1,
		Time: tip.Time + 1, Nonce: nonce, Lane: lane}, BodyRoot: [32]byte{payout}}
	s.Commit.Payout = [32]byte{payout}
	s.Header.MerkleRoot = chain.ShareRoot(s.BodyRoot, &s.Commit)
	return s
}

func TestPoWPoolBench(t *testing.T) {
	benchOnly(t)
	const settled = 200 // shares in the block, none of them in the pool; half lane C, half G
	const relayed = 400 // distinct shares accepted concurrently
	for _, threads := range []int{1, runtime.NumCPU()} {
		node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
		node.epochs.threads = threads
		if err := node.MineBlocks(4); err != nil {
			t.Fatal(err)
		}
		var shares []*chain.Share
		for i := range settled {
			shares = append(shares, shareIn(t, node, mh.Lanes[i%2], byte(1+i%9), uint64(10_000+i)))
		}
		b := mineBlockWith(t, node, nil, shares...)
		began := time.Now()
		if err := node.SubmitBlock(b); err != nil {
			t.Fatal(err)
		}
		apply := time.Since(began)

		var in []*chain.Share
		for i := range relayed {
			in = append(in, shareIn(t, node, mh.Lanes[i%2], byte(1+i%9), uint64(50_000+i)))
		}
		work := make(chan *chain.Share)
		var wg sync.WaitGroup
		began = time.Now()
		for range 64 { // as many peers as there are
			wg.Add(1)
			go func() {
				defer wg.Done()
				for s := range work {
					if err := node.acceptShare(s, "", ""); err != nil {
						t.Error(err)
					}
				}
			}()
		}
		for _, s := range in {
			work <- s
		}
		close(work)
		wg.Wait()
		took := time.Since(began)
		t.Logf("-pow-threads %d: block with %d unknown shares (C+G) applied in %v; %d shares accepted by 64 goroutines in %v = %.0f shares/s",
			threads, settled, apply.Round(time.Millisecond), relayed, took.Round(time.Millisecond), float64(relayed)/took.Seconds())
		node.Close()
	}
}

func rssKiB(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Skip("no /proc/self/status")
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			v, _ := strconv.Atoi(strings.Fields(line)[1])
			return v
		}
	}
	t.Skip("no VmRSS")
	return 0
}

// What an extra hasher costs: RSS before and after a pool of 32 hashers has all of them hashing,
// over the light RandomX cache and over the full dataset (the mainnet node's mode, 2.1 GiB).
func TestPoWPoolHasherMemory(t *testing.T) {
	benchOnly(t)
	for _, fast := range []bool{false, true} {
		rx, err := mh.NewRandomX(0, fast)
		if err != nil {
			t.Skipf("RandomX fast=%v: %v", fast, err)
		}
		v := mh.NewLightVerifier(0, mh.TestProfile)
		pool, err := mh.NewHasherPool(rx, 33)
		if err != nil {
			t.Fatal(err)
		}
		var hdr [mh.HeaderBytes]byte
		if _, err := pool.Hash(v, &hdr, 0, mh.LaneC, false); err != nil {
			t.Fatal(err)
		}
		runtime.GC()
		before := rssKiB(t)
		var wg sync.WaitGroup
		hold := make(chan struct{})
		for range 33 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = pool.Do(false, func(h *mh.Hasher) {
					_, _ = h.Hash(v, &hdr, 1, mh.LaneC)
					<-hold
				})
			}()
		}
		for pool.Made() < 33 {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(200 * time.Millisecond)
		after := rssKiB(t)
		close(hold)
		wg.Wait()
		t.Logf("RandomX fast=%v: 32 extra hashers took %d KiB of RSS = %.2f MiB each (large pages: %v)",
			fast, after-before, float64(after-before)/32/1024, rx.UsesLargePages())
		pool.Close()
		rx.Close()
	}
}

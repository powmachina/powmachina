package miner

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/nodeclient"
	"powmachina/internal/work"
)

type fakeNode struct {
	mu     sync.Mutex
	tip    [32]byte
	height uint64
	got    []*chain.Block
	// hash, when set, makes the node take shares: it hashes them as powmachinad does.
	hash   func(*chain.Header) ([32]byte, error)
	shares []*chain.Share
}

func (f *fakeNode) Template(lane string) (*nodeclient.Template, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if lane != "C" {
		return nil, errors.New("lane C only")
	}
	return &nodeclient.Template{Height: f.height + 1, Lane: "C",
		Bits: fmt.Sprintf("%08x", chain.RegtestTargetBits), PrevBlock: hex.EncodeToString(f.tip[:]),
		MinTime: 1_700_000_001, CreditRoot: strings.Repeat("00", 32), TakesShares: f.hash != nil}, nil
}

func (f *fakeNode) SubmitShare(s *chain.Share) (bool, error) {
	if f.hash == nil {
		return false, fmt.Errorf("%w: the node holds no full DAG", nodeclient.ErrRPC)
	}
	if s.Header.MerkleRoot != chain.ShareRoot(s.BodyRoot, &s.Commit) {
		return false, fmt.Errorf("%w: the root", nodeclient.ErrRPC)
	}
	hash, err := f.hash(&s.Header)
	if err != nil {
		return false, err
	}
	if ok, err := chain.MeetsShareTarget(hash, s.Header.Bits, s.Commit.Weight); err != nil || !ok {
		return false, fmt.Errorf("%w: below the share target", nodeclient.ErrRPC)
	}
	f.mu.Lock()
	f.shares = append(f.shares, s)
	f.mu.Unlock()
	target, _ := chain.CompactToTarget(s.Header.Bits)
	return mh.MeetsTarget(&hash, &target), nil
}

func (f *fakeNode) SubmitBlock(b *chain.Block) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b.Header.PrevBlock != f.tip {
		// The node's own answer, as over RPC: a refusal, not a request that got lost. A plain error
		// here would have the miner push the late block again for seconds.
		return fmt.Errorf("%w: stale", nodeclient.ErrRPC)
	}
	f.got = append(f.got, b)
	f.tip, f.height = b.Header.ID(), uint64(b.Header.Height)
	return nil
}

func (f *fakeNode) Tip() (uint64, [32]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.height, f.tip, nil
}

// The miner mines blocks and the node verifies them exactly as powmachinad does (Header.CheckPoW with
// the node's verifier) — no other PoW implementation is in play.
func TestMinerFindsValidBlocks(t *testing.T) {
	payout := make([]byte, 32)
	payout[0] = 7
	node := &fakeNode{tip: chain.RegtestGenesis().ID()}
	lg := log.New(io.Discard, "", 0)
	m := New(Options{Params: chain.RegTest, Threads: 4, Light: true, Log: lg})
	feed := &NodeFeed{Src: node, Payout: payout, Params: chain.RegTest, Poll: 20 * time.Millisecond, Log: lg}
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- m.Run(feed, quit) }()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		node.mu.Lock()
		n := len(node.got)
		node.mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d blocks found in 2 minutes", n)
		}
		time.Sleep(50 * time.Millisecond)
	}
	close(quit)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	v := mh.NewVerifier(0, mh.TestProfile)
	rx, err := mh.NewRandomX(0, false)
	if err != nil {
		t.Fatal(err)
	}
	defer rx.Close()
	h, err := mh.NewHasherWithRandomX(rx)
	if err != nil {
		t.Fatal(err)
	}
	for i, b := range node.got[:2] {
		ok, err := b.Header.CheckPoW(h, v)
		if err != nil || !ok {
			t.Fatalf("the block %d: PoW failed the node's verification (%v)", i, err)
		}
		if b.Header.Lane != mh.LaneC || uint64(b.Header.Height) != uint64(i+1) {
			t.Fatalf("the block %d: lane %v height %d", i, b.Header.Lane, b.Header.Height)
		}
		if b.CheckRoot() != nil {
			t.Fatalf("the block %d: the merkle root does not match", i)
		}
		// The miner is paid through the credits of the block's share, not by the coinbase.
		if string(b.Share.Payout[:]) != string(payout) || b.Share.Weight != chain.MaxShareWeight {
			t.Fatalf("the block %d: the share credits %x with weight %d", i, b.Share.Payout[:4], b.Share.Weight)
		}
	}
	if m.Blocks.Load() < 2 || m.Rejected.Load() != 0 {
		t.Fatalf("%d accepted, %d rejected", m.Accepted.Load(), m.Rejected.Load())
	}
}

// A miner whose node takes shares sends every share it finds, and the ones that are blocks as blocks
// too; the weight follows the hashrate it measured.
func TestMinerPublishesShares(t *testing.T) {
	rx, err := mh.NewRandomX(0, false)
	if err != nil {
		t.Fatal(err)
	}
	defer rx.Close()
	h, err := mh.NewHasherWithRandomX(rx)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	v := mh.NewVerifier(0, mh.TestProfile)
	var hashMu sync.Mutex
	node := &fakeNode{tip: chain.RegtestGenesis().ID(), hash: func(hdr *chain.Header) ([32]byte, error) {
		hashMu.Lock()
		defer hashMu.Unlock()
		in := hdr.PoWInput()
		return h.Hash(v, &in, hdr.Nonce, hdr.Lane)
	}}
	payout := make([]byte, 32)
	payout[0] = 9
	lg := log.New(io.Discard, "", 0)
	m := New(Options{Params: chain.RegTest, Threads: 2, Light: true, Log: lg})
	feed := &NodeFeed{Src: node, Payout: payout, Params: chain.RegTest, Poll: 20 * time.Millisecond, Log: lg}
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- m.Run(feed, quit) }()
	// On regtest most shares of weight 11 are blocks too (its share target is ~1.5× the block's),
	// so the test waits for one that is not. Under the race detector two minutes gave six shares,
	// all of them blocks, now and then; the wait ends as soon as one comes anyway.
	deadline := time.Now().Add(5 * time.Minute)
	for {
		node.mu.Lock()
		blocks, shares := len(node.got), len(node.shares)
		node.mu.Unlock()
		if blocks >= 2 && shares > blocks {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d blocks and %d shares in 5 minutes", blocks, shares)
		}
		time.Sleep(50 * time.Millisecond)
	}
	close(quit)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	node.mu.Lock()
	defer node.mu.Unlock()
	sent := map[[32]byte]bool{}
	for _, s := range node.shares {
		if string(s.Commit.Payout[:]) != string(payout) {
			t.Fatalf("a share pays %x", s.Commit.Payout[:4])
		}
		sent[s.ID()] = true
	}
	for i, b := range node.got {
		if !sent[b.Header.ID()] {
			t.Fatalf("block %d did not go out as a share first", i)
		}
	}
}

// The weight keeps a lane at shareRate at most, and an unknown hashrate gets the heaviest.
func TestShareWeightFollowsTheHashrate(t *testing.T) {
	bits := uint32(0x1d00ffff) // 2^32 hashes a block
	if w := shareWeight(0, bits); w != chain.MaxShareWeight {
		t.Fatalf("an unknown rate: weight %d", w)
	}
	// 2^32 / 3000 hashes a share of weight 0: at that many a second, one share a second.
	perShare := float64(uint64(1)<<32) / chain.SharesPerLaneBlock
	if w := shareWeight(perShare/4, bits); w != 0 {
		t.Fatalf("a quarter share a second: weight %d, want 0", w)
	}
	if w := shareWeight(perShare*8, bits); w != 4 {
		t.Fatalf("eight shares a second: weight %d, want 4 (half a share a second)", w)
	}
	if w := shareWeight(perShare*1e9, bits); w != chain.MaxShareWeight {
		t.Fatalf("a farm: weight %d, want the cap", w)
	}
}

// Two jobs from the same template have a different coinbase (the extranonce) — two miners with one
// address do not hash the same thing.
func TestJobsDiffer(t *testing.T) {
	node := &fakeNode{tip: chain.RegtestGenesis().ID()}
	tpl, _ := node.Template("C")
	a, err := work.Build(tpl, make([]byte, 32), chain.RegTest)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := work.Build(tpl, make([]byte, 32), chain.RegTest)
	if a.Header.MerkleRoot == b.Header.MerkleRoot {
		t.Fatal("two jobs have the same merkle root")
	}
	if a.Header.Time < tpl.MinTime {
		t.Fatal("the header's time is below min_time")
	}
}

// fakeGPU computes lane G through internal/mh (light) — a test of the GPU branch's logic without a card.
type fakeGPU struct {
	v      *mh.Verifier
	h      *mh.Hasher
	hdr    [80]byte
	target [32]byte
	broken bool
	index  int
	memory uint64
	// failSearch makes every Search return an error — a card hit by a sticky CUDA fault that no
	// retry in the same process will clear.
	failSearch bool
	// stale makes every Search return at once with the same two old nonces — a card that lost its
	// work and hands back the hits buffer of an earlier launch.
	stale bool
	// wrongHits makes Search return nonces that miss the target while Hash stays right — a card
	// that passes the check at the epoch and then gets the odd hash wrong while mining.
	wrongHits bool
}

func (g *fakeGPU) SetEpoch(cache []uint32, items uint32, ops [16][3]uint8) error {
	g.v = mh.NewLightVerifier(0, mh.TestProfile)
	g.h = mh.NewHasher()
	return nil
}
func (g *fakeGPU) SetJob(h *[80]byte, t *[32]byte) error { g.hdr, g.target = *h, *t; return nil }
func (g *fakeGPU) Search(start uint64) ([]uint64, uint64, error) {
	if g.failSearch {
		return nil, 0, errors.New("an illegal memory access was encountered")
	}
	if g.stale {
		return []uint64{1, 2}, 64, nil
	}
	var hits []uint64
	for n := start; n < start+64; n++ {
		out, _ := g.h.Hash(g.v, &g.hdr, n, mh.LaneG)
		if mh.MeetsTarget(&out, &g.target) != g.wrongHits {
			hits = append(hits, n)
		}
		if g.wrongHits && len(hits) == 2 {
			break
		}
	}
	return hits, 64, nil
}
func (g *fakeGPU) Hash(h *[80]byte, n uint64) ([32]byte, error) {
	out, err := g.h.Hash(g.v, h, n, mh.LaneG)
	if g.broken {
		out[31] ^= 1 // one bit — exactly what would split the network
	}
	return out, err
}
func (g *fakeGPU) Config() (int, int, uint32) { return 1, 1, 64 }
func (g *fakeGPU) Index() int                 { return g.index }
func (g *fakeGPU) Memory() uint64             { return g.memory }

type laneGNode struct{ fakeNode }

func (f *laneGNode) Template(lane string) (*nodeclient.Template, error) {
	t, _ := f.fakeNode.Template("C")
	t.Lane = lane
	return t, nil
}

func TestGPULaneMinesAndBrokenCardIsDisabled(t *testing.T) {
	if raceEnabled {
		// The fake card hashes with the reference code and under -race it is orders of magnitude slower:
		// without the instrumentation it finds two blocks in seconds, with it not even in four minutes. The
		// concurrency of this path is covered by the other tests, here only the instrumentation's speed would be measured.
		t.Skip("with -race the fake card is far too slow")
	}
	node := &laneGNode{fakeNode{tip: chain.RegtestGenesis().ID()}}
	good, bad := &fakeGPU{}, &fakeGPU{broken: true, index: 1}
	var buf syncBuf
	lg := log.New(&buf, "", 0)
	m := New(Options{Params: chain.RegTest, Threads: -1, GPUs: []GPU{good, bad}, Log: lg})
	feed := &NodeFeed{Src: node, Payout: make([]byte, 32), Params: chain.RegTest, Poll: 20 * time.Millisecond, Log: lg}
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- m.Run(feed, quit) }()
	deadline := time.Now().Add(time.Minute)
	for {
		node.mu.Lock()
		n := len(node.got)
		node.mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("lane G did not find the blocks before the deadline (%d)\n%s", n, buf.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(quit)
	<-done
	for _, b := range node.got {
		if b.Header.Lane != mh.LaneG {
			t.Fatal("the block is not from lane G")
		}
	}
	if !strings.Contains(buf.String(), "GPU 1: GPU hash differs from the reference") {
		t.Fatalf("the broken card was not turned off:\n%s", buf.String())
	}
	if m.DeviceHashes[2].Load() != 0 {
		t.Fatal("the broken card was hashing")
	}
}

// A card that passes the check at the epoch but gets hashes wrong while mining (an undervolt it does
// not hold) must not get a single wrong nonce out — solo that would be a block the network refuses —
// and after gpuMaxBadShares of them it is switched off, with the cause in the log.
func TestGPUWrongNoncesAreNotSentAndTheCardIsSwitchedOff(t *testing.T) {
	node := &laneGNode{fakeNode{tip: chain.RegtestGenesis().ID()}}
	g := &fakeGPU{wrongHits: true}
	var buf syncBuf
	lg := log.New(&buf, "", 0)
	m := New(Options{Params: chain.RegTest, Threads: -1, GPUs: []GPU{g}, Log: lg})
	feed := &NodeFeed{Src: node, Payout: make([]byte, 32), Params: chain.RegTest, Poll: 20 * time.Millisecond, Log: lg}
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- m.Run(feed, quit) }()
	waitFor(t, "the card that gets hashes wrong was not switched off", &buf, func() bool {
		return strings.Contains(buf.String(), "GPU 0: switched off")
	})
	// The card stops hashing once it is switched off (the launch in flight still finishes — under
	// -race that takes seconds).
	stopped := false
	for deadline := time.Now().Add(30 * time.Second); !stopped && time.Now().Before(deadline); {
		before := m.DeviceHashes[1].Load()
		time.Sleep(time.Second)
		stopped = m.DeviceHashes[1].Load() == before
	}
	close(quit)
	if err := <-done; err != nil {
		t.Fatalf("the miner stopped with %v — a switched-off card must not stop it:\n%s", err, buf.String())
	}
	node.mu.Lock()
	defer node.mu.Unlock()
	if len(node.got) != 0 {
		t.Fatalf("%d blocks with wrong nonces were submitted", len(node.got))
	}
	if n := strings.Count(buf.String(), "does not meet the target by the reference hash"); n != int(gpuMaxBadShares) {
		t.Fatalf("%d wrong nonces logged, want %d:\n%s", n, gpuMaxBadShares, buf.String())
	}
	if !stopped {
		t.Fatalf("the switched-off card kept hashing")
	}
}

// A card hit by a sticky CUDA fault fails every launch and cannot recover inside the process. The
// miner must not spin there at 0 H/s forever (lane C mining on, no supervisor the wiser): after
// gpuMaxConsecFail errors in a row it stops with an error so a supervisor can restart it clean.
func TestGPUStuckCardStopsTheMiner(t *testing.T) {
	old := gpuMaxConsecFail
	gpuMaxConsecFail = 2 // keep the test short — the retry sleeps one second between failures
	defer func() { gpuMaxConsecFail = old }()

	node := &laneGNode{fakeNode{tip: chain.RegtestGenesis().ID()}}
	g := &fakeGPU{failSearch: true}
	var buf syncBuf
	lg := log.New(&buf, "", 0)
	m := New(Options{Params: chain.RegTest, Threads: -1, GPUs: []GPU{g}, Log: lg})
	feed := &NodeFeed{Src: node, Payout: make([]byte, 32), Params: chain.RegTest, Poll: 20 * time.Millisecond, Log: lg}
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- m.Run(feed, quit) }()

	select {
	case err := <-done:
		close(quit)
		if err == nil {
			t.Fatalf("the miner did not stop on a stuck card:\n%s", buf.String())
		}
	case <-time.After(30 * time.Second):
		close(quit)
		<-done
		t.Fatalf("the miner did not stop on a stuck card in time:\n%s", buf.String())
	}
}

// A card that lost its work returns stale results instantly. The miner must not send them (the pool
// answered every one with "duplicate share") and must treat the card as stuck.
func TestGPUStaleResultsAreNotSent(t *testing.T) {
	old := gpuMaxConsecFail
	gpuMaxConsecFail = 2
	defer func() { gpuMaxConsecFail = old }()

	node := &laneGNode{fakeNode{tip: chain.RegtestGenesis().ID()}}
	g := &fakeGPU{stale: true}
	var buf syncBuf
	lg := log.New(&buf, "", 0)
	m := New(Options{Params: chain.RegTest, Threads: -1, GPUs: []GPU{g}, Log: lg})
	feed := &NodeFeed{Src: node, Payout: make([]byte, 32), Params: chain.RegTest, Poll: 20 * time.Millisecond, Log: lg}
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- m.Run(feed, quit) }()

	select {
	case err := <-done:
		close(quit)
		if err == nil {
			t.Fatalf("the miner did not stop on a card returning stale results:\n%s", buf.String())
		}
	case <-time.After(30 * time.Second):
		close(quit)
		<-done
		t.Fatalf("the miner did not stop in time:\n%s", buf.String())
	}
	node.mu.Lock()
	defer node.mu.Unlock()
	if len(node.got) != 0 {
		t.Fatalf("%d blocks from stale results were submitted", len(node.got))
	}
	if !strings.Contains(buf.String(), "outside the searched range") {
		t.Fatalf("no log of the discarded launch:\n%s", buf.String())
	}
}

func TestCheckLaunch(t *testing.T) {
	ms := time.Millisecond
	for _, c := range []struct {
		name   string
		start  uint64
		hashes uint64
		nonces []uint64
		took   time.Duration
		ok     bool
	}{
		{"normal", 1000, 100, []uint64{1000, 1050, 1099}, 50 * ms, true},
		{"none found", 1000, 100, nil, 50 * ms, true},
		{"below the range", 1000, 100, []uint64{999}, 50 * ms, false},
		{"past the range", 1000, 100, []uint64{1100}, 50 * ms, false},
		{"twice", 1000, 100, []uint64{1010, 1010}, 50 * ms, false},
		{"top of the nonce space", ^uint64(0) - 9, 10, []uint64{^uint64(0)}, 50 * ms, true},
		{"too fast", 0, 58_000_000, nil, 4 * ms, false},
		{"instant", 0, 1, nil, 0, false},
		{"a big card", 0, 100_000, nil, 50 * ms, true},
	} {
		if err := checkLaunch(c.start, c.hashes, c.nonces, c.took); (err == nil) != c.ok {
			t.Errorf("%s: ok=%v, got %v", c.name, c.ok, err)
		}
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

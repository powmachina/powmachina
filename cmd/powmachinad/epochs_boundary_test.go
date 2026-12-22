package main

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
)

// At an epoch boundary the node has to hold both epochs: a reorg across the boundary needs the
// old one too. And a third one evicts the old one, otherwise memory would grow with every epoch.
func TestEpochCacheKeepsTwoAcrossBoundary(t *testing.T) {
	c := newEpochCache(mh.TestProfile)
	defer c.close()

	last := mh.EpochBlocks - 1 // the last block of epoch 0
	if _, err := c.forHeight(last); err != nil {
		t.Fatal(err)
	}
	if _, err := c.forHeight(mh.EpochBlocks); err != nil { // the first block of epoch 1
		t.Fatal(err)
	}
	c.mu.Lock()
	have := len(c.sets)
	_, hasOld := c.sets[0]
	_, hasNew := c.sets[1]
	c.mu.Unlock()
	if have != 2 || !hasOld || !hasNew {
		t.Fatalf("at the boundary both epochs should be held, got %d (0:%v 1:%v)", have, hasOld, hasNew)
	}

	// A third epoch evicts the oldest one.
	if _, err := c.forHeight(2 * mh.EpochBlocks); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	have = len(c.sets)
	_, hasOld = c.sets[0]
	c.mu.Unlock()
	if have != keepEpochs {
		t.Fatalf("holding %d epochs, the cap is %d", have, keepEpochs)
	}
	if hasOld {
		t.Error("the oldest epoch was not freed")
	}
}

// The next epoch has to start being built **before** the boundary. Building the full DAG costs
// seconds and a gigabyte; if it started only with the block that already belongs to the new
// epoch, the node would freeze exactly when new blocks are arriving — and at the boundary
// everybody is in the same position.
//
// A `warm` function in the cache is not enough — something has to call it, and call it early.
func TestNodeWarmsNextEpochBeforeBoundary(t *testing.T) {
	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()

	// Still far from the boundary: nothing is built.
	node.warmNextEpoch(mh.EpochBlocks - warmAhead - 5)
	node.mu.Lock()
	warmed := node.warmedEpoch
	node.mu.Unlock()
	if warmed != 0 {
		t.Fatalf("epoch %d started being built outside the window", warmed)
	}

	// Inside the warmAhead window before the boundary the next epoch is built.
	node.warmNextEpoch(mh.EpochBlocks - warmAhead)
	deadline := time.Now().Add(30 * time.Second)
	for {
		node.epochs.mu.Lock()
		_, ok := node.epochs.sets[1]
		node.epochs.mu.Unlock()
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("epoch 1 was not built ahead of time")
		}
		time.Sleep(20 * time.Millisecond)
	}
	node.mu.Lock()
	warmed = node.warmedEpoch
	node.mu.Unlock()
	if warmed != 1 {
		t.Fatalf("warmedEpoch is %d, expected 1", warmed)
	}
}

// Once the old epoch's shares have expired, the node keeps it light: the datasets are what took the
// node over its memory limit with two epochs held. Its hashes stay the same.
func TestOldEpochIsRetiredAfterTheBoundary(t *testing.T) {
	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()
	node.SetDagMode(dagFull)
	c := node.epochs

	old, err := c.forHeight(0)
	if err != nil {
		t.Fatal(err)
	}
	cur, err := c.forHeight(mh.EpochBlocks)
	if err != nil {
		t.Fatal(err)
	}
	want := map[mh.Lane][32]byte{}
	for _, lane := range mh.Lanes {
		if want[lane], err = old.Hash(powHeader(5, lane), false); err != nil {
			t.Fatal(err)
		}
	}

	// A block here can still settle a share of the old epoch.
	if sets := c.retirable(mh.EpochBlocks + retireAfter - 1); len(sets) != 0 {
		t.Fatalf("%d epochs would be retired before the shares expired", len(sets))
	}
	node.retireEpochs(mh.EpochBlocks + retireAfter)
	for deadline := time.Now().Add(30 * time.Second); !old.light(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the old epoch still holds its datasets")
		}
	}
	if cur.light() || !c.isFull() {
		t.Fatal("the current epoch lost its datasets")
	}
	for _, lane := range mh.Lanes {
		got, err := old.Hash(powHeader(5, lane), false)
		if err != nil {
			t.Fatal(err)
		}
		if got != want[lane] {
			t.Fatalf("lane %s: the retired epoch hashes differently", lane)
		}
	}
	if sets := c.retirable(mh.EpochBlocks + retireAfter + 1); len(sets) != 0 {
		t.Fatal("a retired epoch would be retired again")
	}
	if again, err := c.forHeight(0); err != nil || again != old || !again.light() {
		t.Fatalf("asking for the retired epoch rebuilt it (%v)", err)
	}
}

// While an epoch is being built, the ones held go on: a build takes up to a minute, and under the
// cache's lock no block and no share would be verified for all of it. Who needs the epoch being
// built waits for it, and a node closing meanwhile does not get a set it would never free.
func TestHeldEpochsWorkDuringABuild(t *testing.T) {
	c := newEpochCache(mh.TestProfile)
	held, err := c.forHeight(0)
	if err != nil {
		t.Fatal(err)
	}
	busy := make(chan struct{}) // stands in for a build that takes long
	c.mu.Lock()
	c.building = busy
	c.mu.Unlock()

	got := make(chan error, 1)
	go func() {
		s, err := c.forHeight(7)
		if err == nil && s != held {
			t.Error("another set for the held epoch")
		}
		if err == nil {
			_, err = s.Hash(powHeader(1, mh.LaneC), true)
		}
		got <- err
	}()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the held epoch waits for the build of another one")
	}

	next := make(chan error, 1)
	go func() { _, err := c.forHeight(mh.EpochBlocks); next <- err }()
	select {
	case <-next:
		t.Fatal("a second build started during the first")
	case <-time.After(100 * time.Millisecond):
	}
	c.mu.Lock()
	c.building = nil
	c.mu.Unlock()
	close(busy)
	if err := <-next; err != nil {
		t.Fatal(err)
	}
	c.close()
	if _, err := c.forHeight(0); !errors.Is(err, errEpochsClosed) {
		t.Fatalf("a closed cache answered %v", err)
	}
}

// Many callers ask for a new epoch at once, at the boundary: all of them get the same set.
func TestOneBuildForManyCallers(t *testing.T) {
	c := newEpochCache(mh.TestProfile)
	defer c.close()
	sets := make([]*epochSet, 16)
	var wg sync.WaitGroup
	for i := range sets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			if sets[i], err = c.forHeight(mh.EpochBlocks); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	for _, s := range sets {
		if s != sets[0] {
			t.Fatal("the epoch was built more than once")
		}
	}
}

// A dry run of an epoch change with the **full DAG**. Skipped in CI — it
// needs gigabytes and minutes. Run it by hand on a machine that has the memory:
//
//	POWM_EPOCH_REHEARSAL=1 go test ./cmd/powmachinad -run TestEpochBoundaryFullDagRehearsal -v -timeout 60m
//
// It measures what a live network would otherwise show first: how long the build takes, how long
// the current epoch's hashes wait during it, and how much memory the process holds before the
// boundary, with both epochs full, and after the old one is retired.
func TestEpochBoundaryFullDagRehearsal(t *testing.T) {
	if os.Getenv("POWM_EPOCH_REHEARSAL") != "1" {
		t.Skip("full-DAG epoch rehearsal: POWM_EPOCH_REHEARSAL=1 (gigabytes, minutes)")
	}
	c := newEpochCache(mh.MainnetProfile)
	defer c.close()

	// The process's memory as the kernel counts it: RandomX's dataset is not in Go's heap.
	rss := func() int {
		b, err := os.ReadFile("/proc/self/statm")
		if err != nil {
			t.Fatal(err)
		}
		var size, resident int
		if _, err := fmt.Sscan(string(b), &size, &resident); err != nil {
			t.Fatal(err)
		}
		return resident * os.Getpagesize() >> 20
	}

	t0 := time.Now()
	old, err := c.forHeight(mh.EpochBlocks - 1)
	if err != nil {
		t.Fatal(err)
	}
	one := rss()
	t.Logf("epoch 0 (full): %s, %d MiB", time.Since(t0).Round(time.Millisecond), one)
	want := map[mh.Lane][32]byte{}
	for _, lane := range mh.Lanes {
		if want[lane], err = old.Hash(powHeader(5, lane), false); err != nil {
			t.Fatal(err)
		}
	}

	t1 := time.Now()
	built := make(chan error, 1)
	go func() { _, err := c.forHeight(mh.EpochBlocks); built <- err }()
	var worst time.Duration
	hashes := 0
	for building := true; building; {
		select {
		case err := <-built:
			if err != nil {
				t.Fatal(err)
			}
			building = false
		default:
			at := time.Now()
			s, err := c.forHeight(0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Hash(powHeader(uint64(hashes), mh.Lanes[hashes%2]), true); err != nil {
				t.Fatal(err)
			}
			worst = max(worst, time.Since(at))
			hashes++
		}
	}
	two := rss()
	t.Logf("epoch 1 (full) alongside it: %s, %d MiB; %d hashes of epoch 0 meanwhile, the slowest %s",
		time.Since(t1).Round(time.Millisecond), two, hashes, worst.Round(time.Millisecond))

	t2 := time.Now()
	for _, s := range c.retirable(mh.EpochBlocks + retireAfter) {
		c.retire(s)
	}
	after := rss()
	t.Logf("epoch 0 retired: %s, %d MiB", time.Since(t2).Round(time.Millisecond), after)
	if !old.light() {
		t.Fatal("epoch 0 was not retired")
	}
	if after > one+one/4 {
		t.Errorf("after the retirement the process holds %d MiB, with one epoch it held %d", after, one)
	}
	for _, lane := range mh.Lanes {
		got, err := old.Hash(powHeader(5, lane), false)
		if err != nil {
			t.Fatal(err)
		}
		if got != want[lane] {
			t.Fatalf("lane %s: the retired epoch hashes differently", lane)
		}
	}
}

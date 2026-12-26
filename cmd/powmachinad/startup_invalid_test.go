package main

import (
	"errors"
	"path/filepath"
	"testing"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/p2p"
	"powmachina/internal/store"
)

// storedUnapplied leaves a datadir the way a kill leaves it between a body being stored and
// the next round of applying: the header of `blk` is the tip, the height index names it
// (written by a round that ran while the body was still missing), the body is on disk and
// nothing has validated it.
func storedUnapplied(t *testing.T, node *Node, blk *chain.Block) {
	t.Helper()
	peer := p2p.NewPeer(p2p.Address{}, p2p.PeerInbound)
	if _, err := node.acceptHeaders(peer, []*chain.Header{blk.Header}); err != nil {
		t.Fatalf("the header: %v", err)
	}
	if err := node.ApplyReadyBodies(); err != nil {
		t.Fatalf("a round without the body: %v", err)
	}
	id := blk.Header.ID()
	if at, err := node.store.BlockIDAt(uint64(blk.Header.Height)); err != nil || at != id {
		t.Fatalf("setup: the height index does not name the block: %x (%v)", at[:6], err)
	}
	if err := node.store.PutBlock(blk); err != nil {
		t.Fatal(err)
	}
	node.Close()
}

// A stored body that fails validation must not keep the datadir from opening. The body is
// stored before anything validates it, so a kill at the right moment leaves an invalid block
// on disk under a height the index already names — and the start has to settle it the way a
// running node does: the block is marked invalid, its body is dropped and the node goes on
// from the last valid block.
func TestStartupMarksAStoredInvalidBody(t *testing.T) {
	src := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer src.Close()
	if err := src.MineBlocks(2); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	node, _, err := OpenNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile, dir)
	if err != nil {
		t.Fatal(err)
	}
	feedBranch(t, node, src, 1, 2)
	_, _, goodID := node.chain.Tip()

	bad := mineBlockWith(t, src, []*chain.Tx{spendNothing()})
	badID := bad.Header.ID()
	storedUnapplied(t, node, bad)

	// Twice: the first start marks the block, the second finds the mark and a height index
	// that still names the block above the tip.
	for start := 1; start <= 2; start++ {
		again, height, err := OpenNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile, dir)
		if err != nil {
			t.Fatalf("start %d: the datadir does not open: %v", start, err)
		}
		if height != 2 {
			t.Fatalf("start %d: height %d, expected 2", start, height)
		}
		if _, h, id := again.chain.Tip(); h != 2 || id != goodID {
			t.Fatalf("start %d: the tip is %d (%x), expected 2 (%x)", start, h, id[:6], goodID[:6])
		}
		if tip, err := again.store.Tip(); err != nil || tip.Height != 2 || tip.ID != goodID {
			t.Fatalf("start %d: the UTXO set is at %+v (%v)", start, tip, err)
		}
		if !again.chain.IsInvalid(badID) || !again.store.IsInvalid(badID) {
			t.Fatalf("start %d: the block is not marked invalid", start)
		}
		if again.store.HasBody(badID) {
			t.Fatalf("start %d: the invalid block's body stayed in storage", start)
		}
		if start == 2 {
			// The node goes on along the valid chain.
			if err := src.MineBlocks(1); err != nil {
				t.Fatal(err)
			}
			feedBranch(t, again, src, 3, 3)
			if tip, err := again.store.Tip(); err != nil || tip.Height != 3 {
				t.Fatalf("the UTXO set did not advance to 3: %+v (%v)", tip, err)
			}
		}
		again.Close()
	}

	// And the index, rewritten by the valid block, opens on it.
	last, height, err := OpenNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile, dir)
	if err != nil || height != 3 {
		t.Fatalf("after the valid block: height %d (%v)", height, err)
	}
	last.Close()
}

// A stored body the node could not check is another matter: nothing says the block is bad,
// so nothing is marked and the start stops, as it did. Here the settlement of the stored
// block cannot be checked, because the body of the block below it cannot be read.
func TestStartupStopsOnABodyItCannotCheck(t *testing.T) {
	src := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer src.Close()
	if err := src.MineBlocks(2); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	node, _, err := OpenNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile, dir)
	if err != nil {
		t.Fatal(err)
	}
	feedBranch(t, node, src, 1, 2)
	_, _, belowID := node.chain.Tip()
	below, err := node.store.Block(belowID)
	if err != nil {
		t.Fatal(err)
	}

	blk := mineBlockWith(t, src, nil, shareOn(t, src, 1, 11))
	id := blk.Header.ID()
	if err := node.store.DropBody(belowID); err != nil {
		t.Fatal(err)
	}
	storedUnapplied(t, node, blk)

	if again, _, err := OpenNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile, dir); err == nil {
		again.Close()
		t.Fatal("the start went through over a block that could not be checked")
	} else if !errors.Is(err, chain.ErrSettlementUnchecked) {
		t.Fatalf("the start failed on something else: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "chain"))
	if err != nil {
		t.Fatal(err)
	}
	if st.IsInvalid(id) || !st.HasBody(id) {
		t.Fatalf("a block that could not be checked was settled: marked %v, body %v", st.IsInvalid(id), st.HasBody(id))
	}
	// With the body below back in place the same block is checked and applied.
	if err := st.PutBlock(below); err != nil {
		t.Fatal(err)
	}
	st.Close()
	again, height, err := OpenNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile, dir)
	if err != nil || height != 3 {
		t.Fatalf("with the body back: height %d (%v)", height, err)
	}
	defer again.Close()
	if tip, err := again.store.Tip(); err != nil || tip.ID != id {
		t.Fatalf("the UTXO set is at %+v (%v), expected the stored block", tip, err)
	}
}

// The id of a block does not cover the witnesses, so a stored body that fails on a signature
// may be a tampered copy of a good block. The start tells the two apart as a running node
// does: the copy is dropped, the block is not marked, and the body the miner made is applied
// when it arrives.
func TestStartupDropsAStoredTamperedCopy(t *testing.T) {
	before := chain.RegTest
	before.Forks = nil
	src, good, tampered := spendScene(t, before, false)
	id := good.Header.ID()
	op := chain.Outpoint{TxID: good.Txs[1].Inputs[0].PrevTxID, Index: good.Txs[1].Inputs[0].PrevIndex}
	coin, ok, err := src.store.LookupCoin(op)
	if err != nil || !ok {
		t.Fatalf("setup: the coin the block spends: %v", err)
	}

	dir := t.TempDir()
	node, _, err := OpenNode(before, chain.RegtestGenesis(), mh.TestProfile, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := node.store.AddCoin(op, coin); err != nil {
		t.Fatal(err)
	}
	feedBranch(t, node, src, 1, 2)
	storedUnapplied(t, node, tampered)

	again, height, err := OpenNode(before, chain.RegtestGenesis(), mh.TestProfile, dir)
	if err != nil {
		t.Fatalf("the datadir does not open: %v", err)
	}
	defer again.Close()
	if _, h, _ := again.chain.Tip(); height != 2 || h != 2 {
		t.Fatalf("height %d, the tip at %d, expected 2", height, h)
	}
	if again.store.IsInvalid(id) || again.chain.IsInvalid(id) {
		t.Fatal("the block was marked invalid for a copy of its body")
	}
	if again.store.HasBody(id) {
		t.Fatal("the tampered body is still stored")
	}
	honest := p2p.NewPeer(p2p.Address{}, p2p.PeerInbound)
	if err := again.acceptBlock(honest, good); err != nil {
		t.Fatal(err)
	}
	if tip, err := again.store.Tip(); err != nil || tip.ID != id {
		t.Fatalf("the honest copy was not applied: %+v (%v)", tip, err)
	}
}

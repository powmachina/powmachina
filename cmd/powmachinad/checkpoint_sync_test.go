package main

import (
	"errors"
	"slices"
	"testing"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/p2p"
)

// Below a checkpoint a full node does not hash the shares again. Seen on a block that settles a share
// without the work: refused as any other, taken when the binary names the block, and refused again
// with -verify-all-shares. Everything else about its settlement is still checked, and the credits
// come out the same whether the shares were hashed or not.
func TestSharesBelowACheckpointAreNotHashed(t *testing.T) {
	src := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer src.Close()
	src.SetDagMode(dagFull)
	if err := src.MineBlocks(4); err != nil {
		t.Fatal(err)
	}
	if err := src.SubmitBlock(mineBlockWith(t, src, nil, shareOn(t, src, 1, 11), shareOn(t, src, 2, 12))); err != nil {
		t.Fatal(err)
	}
	_, height, _ := src.chain.Tip()
	var history []*chain.Block
	for h := uint64(1); h <= height; h++ {
		id, _ := src.chain.BlockIDAt(h)
		b, err := src.store.Block(id)
		if err != nil {
			t.Fatal(err)
		}
		history = append(history, b)
	}

	// A share that claims 1,024 units and has not done the work for them.
	var bad *chain.Share
	for nonce := uint64(100); bad == nil; nonce++ {
		s := shareOn(t, src, 3, nonce)
		s.Commit.Weight = 10
		s.Header.MerkleRoot = chain.ShareRoot(s.BodyRoot, &s.Commit)
		if _, err := src.chain.CheckShare(s, epochHasher{c: src.epochs}); errors.Is(err, chain.ErrSharePoW) {
			bad = s
		} else if err != nil {
			t.Fatal(err)
		}
	}
	forged := mineBlockWith(t, src, nil, bad)
	settledTwice := mineBlockWith(t, src, nil, shareFrom(t, src, history[len(history)-1]))

	// node syncs the history in a network whose last checkpoint is `cp`, then takes `last`.
	node := func(cp *chain.Block, verifyAll bool, last *chain.Block) (*Node, error) {
		params := chain.RegTest
		params.VerifyAllShares = verifyAll
		if cp != nil {
			params.Checkpoints = []chain.Checkpoint{{Height: uint64(cp.Header.Height), ID: cp.Header.ID()}}
		}
		n := NewNode(params, chain.RegtestGenesis(), mh.TestProfile)
		t.Cleanup(func() { n.Close() })
		n.SetDagMode(dagFull)
		blocks := history
		if last != nil {
			blocks = append(slices.Clone(history), last)
		}
		// As in a sync: the headers first, then the bodies.
		peer := p2p.NewPeer(p2p.Address{}, p2p.PeerInbound)
		var headers []*chain.Header
		for _, b := range blocks {
			headers = append(headers, b.Header)
		}
		if _, err := n.acceptHeaders(peer, headers); err != nil {
			t.Fatal(err)
		}
		for _, b := range history {
			if err := n.acceptBlock(peer, b); err != nil {
				t.Fatalf("block %d of the history: %v", b.Header.Height, err)
			}
		}
		if applied, _ := n.store.Tip(); applied.ID != history[len(history)-1].Header.ID() {
			t.Fatalf("the history did not apply: at %d", applied.Height)
		}
		if last == nil {
			return n, nil
		}
		return n, n.checkSettlement(last)
	}

	if _, err := node(nil, false, forged); !errors.Is(err, chain.ErrSharePoW) {
		t.Fatalf("no checkpoint: %v, want ErrSharePoW", err)
	}
	if _, err := node(history[len(history)-1], false, forged); !errors.Is(err, chain.ErrSharePoW) {
		t.Fatalf("a block above the checkpoint: %v, want ErrSharePoW", err)
	}
	if _, err := node(forged, true, forged); !errors.Is(err, chain.ErrSharePoW) {
		t.Fatalf("-verify-all-shares: %v, want ErrSharePoW", err)
	}
	if _, err := node(forged, false, forged); err != nil {
		t.Fatalf("the checkpoint itself: %v", err)
	}
	if _, err := node(settledTwice, false, settledTwice); !errors.Is(err, chain.ErrShareSettled) {
		t.Fatalf("a share settled twice below a checkpoint: %v, want ErrShareSettled", err)
	}
	n, _ := node(history[len(history)-1], false, nil)
	if got, want := n.store.CreditsRoot(), src.store.CreditsRoot(); got != want {
		t.Fatalf("the credits differ: %x, want %x", got, want)
	}
}

// shareFrom returns the share with nonce 11 that TestSharesBelowACheckpointAreNotHashed settled in b.
func shareFrom(t *testing.T, n *Node, b *chain.Block) *chain.Share {
	t.Helper()
	parent, ok := n.chain.HeaderByID(b.Header.PrevBlock)
	if !ok {
		t.Fatal("the parent is missing")
	}
	bits, err := n.chain.NextBitsOn(b.Header.PrevBlock, mh.LaneG)
	if err != nil {
		t.Fatal(err)
	}
	s := &chain.Share{Header: chain.Header{Version: 1, PrevBlock: b.Header.PrevBlock, Bits: bits,
		Height: parent.Height + 1, Time: parent.Time + 1, Nonce: 11, Lane: mh.LaneG}, BodyRoot: [32]byte{1}}
	s.Commit.Payout = [32]byte{1}
	s.Header.MerkleRoot = chain.ShareRoot(s.BodyRoot, &s.Commit)
	return s
}

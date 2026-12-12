package main

import (
	"errors"
	"testing"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/p2p"
)

// A node that is shutting down does not verify the rest of a headers message: on a light node that
// was ~100 ms of PoW a header, and Close waited for all of it.
func TestAcceptHeadersStopsWhenClosing(t *testing.T) {
	src := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer src.Close()
	if err := src.MineBlocks(3); err != nil {
		t.Fatal(err)
	}
	var headers []*chain.Header
	for h := uint64(1); h <= 3; h++ {
		id, _ := src.chain.BlockIDAt(h)
		blk, err := src.store.Block(id)
		if err != nil {
			t.Fatal(err)
		}
		headers = append(headers, blk.Header)
	}

	dst := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	dst.Close()
	added, err := dst.acceptHeaders(p2p.NewPeer(p2p.Address{}, p2p.PeerInbound), headers)
	if !errors.Is(err, errNodeClosing) || added != 0 {
		t.Fatalf("%d added, error %v; want none and errNodeClosing", added, err)
	}
	if _, h, _ := dst.chain.Tip(); h != 0 {
		t.Fatalf("a closing node filed headers up to %d", h)
	}
}

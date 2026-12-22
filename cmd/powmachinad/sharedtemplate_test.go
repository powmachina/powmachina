package main

import (
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/work"
)

// A block found on a job of a template that other jobs share is a valid block: the node takes it
// with the shares it settles, and the other jobs' blocks stay what they were.
func TestNodeTakesABlockOfASharedTemplate(t *testing.T) {
	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()
	if err := node.MineBlocks(3); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if _, err := node.SubmitShare(shareOn(t, node, byte(i+1), uint64(20+i))); err != nil {
			t.Fatal(err)
		}
	}
	lane := mh.LaneG
	for _, l := range node.AllowedLanes() {
		lane = l // whichever the rotation lets have the next block
		if l == mh.LaneG {
			break
		}
	}
	tpl, err := node.WorkTemplate(lane)
	if err != nil {
		t.Fatal(err)
	}
	p, err := work.Prepare(tpl, node.Params())
	if err != nil {
		t.Fatal(err)
	}
	if id := node.TipID(); p.PrevBlock != id {
		t.Fatal("the template does not build on TipID: the stratum server would never share it")
	}
	var jobs []*work.Job
	for i := range 2 {
		j, err := p.BuildShares([]byte{31: byte(i + 1)}, 1, tpl.FinalityKey)
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, j)
	}
	other := jobs[1].Block(1).Header.ID()
	deadline := time.Now().Add(time.Minute)
	for nonce := uint64(0); ; nonce++ {
		if time.Now().After(deadline) {
			t.Fatal("no block found")
		}
		h := jobs[0].Header
		h.Nonce = nonce
		hash, err := node.PoWHash(&h)
		if err != nil {
			t.Fatal(err)
		}
		if !mh.MeetsTarget(&hash, &jobs[0].BlockTarget) {
			continue
		}
		b := jobs[0].Block(nonce)
		if len(b.Settlement.Shares) != 3 {
			t.Fatalf("the block settles %d shares, want 3", len(b.Settlement.Shares))
		}
		if err := node.SubmitBlock(b); err != nil {
			t.Fatalf("the node refuses the block: %v", err)
		}
		break
	}
	b := jobs[1].Block(1)
	if err := b.CheckRoot(); err != nil || b.Header.ID() != other {
		t.Fatalf("the other job's block changed: %v", err)
	}
}

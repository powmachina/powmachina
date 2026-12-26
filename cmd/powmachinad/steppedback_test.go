package main

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/p2p"
	"powmachina/internal/work"
)

// mineTemplateAt builds a block on the given lane's current template and submits it, returning
// the node's verdict.
func mineTemplateAt(t *testing.T, n *Node, lane mh.Lane) error {
	t.Helper()
	tpl, err := n.WorkTemplate(lane)
	if err != nil {
		t.Fatalf("no template for lane %v: %v", lane, err)
	}
	job, err := work.Build(tpl, bytes.Repeat([]byte{0x42}, 32), n.params)
	if err != nil {
		t.Fatal(err)
	}
	pow, err := n.pow(tpl.Height)
	if err != nil {
		t.Fatal(err)
	}
	for nonce := uint64(0); ; nonce++ {
		h := job.Header
		h.Nonce = nonce
		if ok, _ := pow.VerifyPoW(&h); ok {
			return n.SubmitBlock(job.Block(nonce))
		}
	}
}

// When the header tip steps back — a block parked because its body never came, or one found
// invalid — a transaction the mempool took for the higher height (a lock time, a maturing
// coinbase, a new-rule signature) must not stay in the templates the node builds on the lower
// tip. Before the fix the builder skipped fitForHeight whenever the parent was the tip, so such
// a transaction poisoned every template and the node refused every block of its own until a
// restart. The builder now always fits the template to the height the next block really has.
func TestSteppedBackTipDoesNotPoisonTemplates(t *testing.T) {
	withholder := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer withholder.Close()
	if err := withholder.MineBlocks(2); err != nil {
		t.Fatal(err)
	}
	node, addr, cleanup := listeningNode(t)
	defer cleanup()
	rawPeer(t, addr, 0xFEEDFACE)
	deadline := time.Now().Add(5 * time.Second)
	for len(node.connSnapshot()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the peer never connected")
		}
		time.Sleep(10 * time.Millisecond)
	}
	feedBranch(t, node, withholder, 1, 2)
	sk, pk, op, coin := fundedKey(t, node, 77, 5*chain.POWM)

	// The withholder finds block 3 and hands over its header only.
	if err := withholder.MineBlocks(1); err != nil {
		t.Fatal(err)
	}
	hdr, _, withheld := withholder.chain.Tip()
	if _, err := node.acceptHeaders(p2p.NewPeer(p2p.Address{}, p2p.PeerInbound), []*chain.Header{hdr}); err != nil {
		t.Fatal(err)
	}
	_, headerTip, _ := node.chain.Tip()

	// A transaction locked to the next height is valid for the header tip, so the mempool takes it.
	tx := spendWithLock(t, sk, pk, op, coin, 4*chain.POWM, uint32(headerTip+1))
	if err := node.SubmitTx(tx); err != nil {
		t.Fatalf("the mempool refused the transaction: %v", err)
	}

	// The body never comes: the block is parked and the tip steps back to 2.
	now := time.Now()
	node.SyncBodiesOnce(now)
	node.SyncBodiesOnce(now.Add(bodyParkAfter + time.Second))
	if !node.chain.IsParked(withheld) {
		t.Fatal("the block was not parked")
	}
	_, tipHeight, tipID := node.chain.Tip()
	if node.mempool.Len() != 1 {
		t.Fatalf("expected the transaction to stay in the pool, pool holds %d", node.mempool.Len())
	}

	// The node builds a block on its own template and must accept it: the locked transaction is
	// left out, because it does not fit the real next height.
	allowed, _ := node.chain.AllowedLanesOn(tipID, time.Now())
	tpl, err := node.WorkTemplate(allowed[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(tpl.Txs) != 0 {
		t.Fatalf("the template for height %d still carries %d locked transaction(s)", tpl.Height, len(tpl.Txs))
	}
	if err := mineTemplateAt(t, node, allowed[0]); err != nil {
		t.Fatalf("the node refused a block of its own template: %v", err)
	}
	if _, h, _ := node.chain.Tip(); h != tipHeight+1 {
		t.Fatalf("the tip did not advance: height %d", h)
	}
}

// While the tip sits below the finalized block — its body was parked — the node has no work to
// hand out: the only block it takes at that height is the finalized one, so a block a miner found
// on the lower tip was refused when it came back, and the work behind it was wasted. The work is
// there again once the body has come and the tip is back.
func TestNoWorkBelowTheFinalizedBlock(t *testing.T) {
	withholder := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer withholder.Close()
	if err := withholder.MineBlocks(2); err != nil {
		t.Fatal(err)
	}
	node, addr, cleanup := listeningNode(t)
	defer cleanup()
	rawPeer(t, addr, 0xFEEDFACE)
	waitFor(t, 5*time.Second, func() bool { return len(node.connSnapshot()) == 1 }, "the peer never connected")
	feedBranch(t, node, withholder, 1, 2)
	anyTemplate := func() error {
		t.Helper()
		_, _, tipID := node.chain.Tip()
		allowed, err := node.chain.AllowedLanesOn(tipID, time.Now())
		if err != nil || len(allowed) == 0 {
			t.Fatalf("no lane is allowed on the tip: %v", err)
		}
		_, err = node.WorkTemplate(allowed[0])
		return err
	}
	if err := anyTemplate(); err != nil {
		t.Fatalf("a node at its tip has no work: %v", err)
	}

	// Block 3 is final, and the node has its header only.
	if err := withholder.MineBlocks(1); err != nil {
		t.Fatal(err)
	}
	hdr, height, withheld := withholder.chain.Tip()
	peer := p2p.NewPeer(p2p.Address{}, p2p.PeerInbound)
	if _, err := node.acceptHeaders(peer, []*chain.Header{hdr}); err != nil {
		t.Fatal(err)
	}
	node.finality.Restore(height, withheld)

	// The body never comes: the block is parked and the tip steps back below it.
	now := time.Now()
	node.SyncBodiesOnce(now)
	node.SyncBodiesOnce(now.Add(bodyParkAfter + time.Second))
	if !node.chain.IsParked(withheld) {
		t.Fatal("the block was not parked")
	}
	if _, tip, _ := node.chain.Tip(); tip != height-1 {
		t.Fatalf("the tip is at %d, want %d", tip, height-1)
	}
	if err := anyTemplate(); !errors.Is(err, work.ErrSyncing) {
		t.Fatalf("a tip below the finalized block: want %v, got %v", work.ErrSyncing, err)
	}

	// The body comes, the tip is the finalized block again and the work is back.
	body, err := withholder.store.Block(withheld)
	if err != nil {
		t.Fatal(err)
	}
	if err := node.acceptBlock(peer, body); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, func() bool { _, _, tip := node.chain.Tip(); return tip == withheld && !node.chain.IsParked(withheld) },
		"the node did not return to the finalized block")
	waitForApplied(t, node, height, 10*time.Second)
	if err := anyTemplate(); err != nil {
		t.Fatalf("back on the finalized block there is no work: %v", err)
	}
}

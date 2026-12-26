package main

import (
	"crypto/rand"
	"errors"
	"net"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/p2p"
	"powmachina/internal/store"
)

// mineBlockWith builds a block on the given node's tip with the supplied transactions and
// finds its PoW.
//
// It is the same thing MineBlocks does, but without checking the contents — precisely so that
// a block with **valid PoW and an invalid body** can be constructed. Anybody with hashrate can
// produce such a block and the node has to survive it.
func mineBlockWith(t *testing.T, src *Node, txs []*chain.Tx, shares ...*chain.Share) *chain.Block {
	t.Helper()
	tip, height, tipID := src.chain.Tip()
	lanes := src.chain.AllowedLanesNow(time.Now())
	if len(lanes) == 0 {
		t.Fatal("no lane is allowed")
	}
	lane := lanes[0]
	for _, l := range lanes {
		if l == mh.LaneG { // on regtest lane G is orders of magnitude cheaper than RandomX
			lane = l
			break
		}
	}
	bits, err := src.chain.NextBitsFor(lane)
	if err != nil {
		t.Fatal(err)
	}
	var extra [32]byte
	if _, err := rand.Read(extra[:]); err != nil {
		t.Fatal(err)
	}
	payouts, err := chain.CreditPayouts(height+1, src.store)
	if err != nil {
		t.Fatal(err)
	}
	cb := chain.BuildCoinbase(height+1, payouts, extra, src.params)
	blk := &chain.Block{
		Header: &chain.Header{Version: 1, PrevBlock: tipID, Bits: bits,
			Height: uint32(height + 1), Lane: lane},
		Txs: append([]*chain.Tx{cb}, txs...),
	}
	copy(blk.Share.Payout[:], src.minerKey)
	blk.Share.Weight = chain.MaxShareWeight
	chain.SealCoinbase(blk.Txs, src.store.CreditsRoot())
	if len(shares) > 0 {
		s, err := chain.NewSettlement(shares, height+1)
		if err != nil {
			t.Fatal(err)
		}
		blk.Settlement = *s
	}
	pow, err := src.pow(height + 1)
	if err != nil {
		t.Fatal(err)
	}
	h := blk.Header
	blk.Seal()
	h.Time = uint32(time.Now().Unix())
	if low := src.chain.MinTime(); h.Time < low {
		h.Time = low
	}
	if h.Time <= tip.Time {
		h.Time = tip.Time + 1
	}
	for nonce := uint64(0); nonce < 5_000_000; nonce++ {
		h.Nonce = nonce
		ok, err := pow.VerifyPoW(h)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			return blk
		}
	}
	t.Fatal("no nonce found")
	return nil
}

// spendNothing is a transaction that spends an output that does not exist. The header knows
// nothing about it — the merkle root matches, the PoW matches; the invalidity only shows up on
// validation against the UTXO set.
func spendNothing() *chain.Tx {
	return &chain.Tx{Version: 1,
		Inputs:  []chain.TxIn{{PrevTxID: [32]byte{0xDE, 0xAD}, PrevIndex: 0}},
		Outputs: []chain.TxOut{{Value: 1000, Script: make([]byte, 32)}},
		Witness: []chain.Witness{{Items: [][]byte{make([]byte, 64)}}}}
}

// A block with valid PoW and an invalid body must not stop the node: the branch is marked
// invalid, the chain stays at the last valid height and further valid blocks are applied.
//
// Without that, applying stops at that height for good — and since such a header spreads like
// any other, the whole network stops. The cost to the attacker is one block of work.
func TestInvalidBodyDoesNotStallNode(t *testing.T) {
	src := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer src.Close()
	if err := src.MineBlocks(2); err != nil {
		t.Fatal(err)
	}

	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()
	feedBranch(t, node, src, 1, 2)
	_, good, goodID := node.chain.Tip()
	if good != 2 {
		t.Fatalf("setup: expected height 2, got %d", good)
	}

	bad := mineBlockWith(t, src, []*chain.Tx{spendNothing()})
	peer := p2p.NewPeer(p2p.Address{}, p2p.PeerInbound)
	if _, err := node.acceptHeaders(peer, []*chain.Header{bad.Header}); err != nil {
		t.Fatalf("the invalid block's header should have passed (it is formally fine): %v", err)
	}
	if _, h, _ := node.chain.Tip(); h != 3 {
		t.Fatalf("the header should have been filed, the tip is %d", h)
	}
	if err := node.acceptBlock(peer, bad); err != nil {
		t.Fatalf("the body must not return an error, it must drop the branch: %v", err)
	}

	// The chain has to return to the last valid height…
	_, h, id := node.chain.Tip()
	if h != good || id != goodID {
		t.Fatalf("the tip is %d (%x), expected %d (%x)", h, id[:6], good, goodID[:6])
	}
	if !node.chain.IsInvalid(bad.Header.ID()) {
		t.Fatal("the block is not marked invalid")
	}
	// …the invalid block's body must not stay in storage (otherwise the node hands it out to peers)…
	if node.store.HasBody(bad.Header.ID()) {
		t.Fatal("the invalid block's body stayed in storage")
	}
	// …the same header must not become the tip again (we know it in memory, so it is a
	// duplicate — what matters is that the tip does not move)…
	if _, err := node.chain.AddHeader(bad.Header, nil); !errors.Is(err, chain.ErrDuplicate) {
		t.Fatalf("a second submission should be a duplicate, got %v", err)
	}
	if _, h2, _ := node.chain.Tip(); h2 != good {
		t.Fatalf("the tip moved to %d after the second submission", h2)
	}
	// …and anything growing out of the invalid block is refused before the expensive checks
	// (that is, without computing PoW — the attack cannot be repeated for free).
	child := &chain.Header{Version: 1, PrevBlock: bad.Header.ID(), Height: bad.Header.Height + 1,
		Lane: bad.Header.Lane, Bits: bad.Header.Bits, Time: bad.Header.Time + 1}
	if _, err := node.chain.AddHeader(child, nil); !errors.Is(err, chain.ErrInvalidAncestor) {
		t.Fatalf("a child of the invalid block should have been refused, got %v", err)
	}
	// …and the node has to continue normally on the valid branch.
	if err := src.MineBlocks(1); err != nil {
		t.Fatal(err)
	}
	feedBranch(t, node, src, 3, 3)
	if _, h, _ := node.chain.Tip(); h != 3 {
		t.Fatalf("the node did not continue on the valid branch, the tip is %d", h)
	}
	tip, err := node.store.Tip()
	if err != nil || tip.Height != 3 {
		t.Fatalf("the UTXO set did not advance to 3: %+v (%v)", tip, err)
	}
}

// The mark on an invalid branch has to survive a restart — otherwise the node accepts the same
// header again after startup, downloads the body again and stalls again.
func TestInvalidBranchSurvivesRestart(t *testing.T) {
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

	bad := mineBlockWith(t, src, []*chain.Tx{spendNothing()})
	peer := p2p.NewPeer(p2p.Address{}, p2p.PeerInbound)
	if _, err := node.acceptHeaders(peer, []*chain.Header{bad.Header}); err != nil {
		t.Fatal(err)
	}
	if err := node.acceptBlock(peer, bad); err != nil {
		t.Fatal(err)
	}
	badID := bad.Header.ID()
	if !node.chain.IsInvalid(badID) {
		t.Fatal("the block is not marked invalid")
	}
	node.Close()

	again, height, err := OpenNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile, dir)
	if err != nil {
		t.Fatalf("the restart failed: %v", err)
	}
	defer again.Close()
	if height != 2 {
		t.Fatalf("height %d after the restart, expected 2", height)
	}
	if !again.chain.IsInvalid(badID) {
		t.Fatal("the invalid-branch mark did not survive the restart")
	}
	if _, err := again.chain.AddHeader(bad.Header, nil); !errors.Is(err, chain.ErrInvalidAncestor) {
		t.Fatalf("the header was accepted again after the restart: %v", err)
	}
}

// -reconsider-invalid: the operator drops the marks by hand and the node starts without them.
func TestReconsiderInvalidFlagDropsTheMarks(t *testing.T) {
	dir := t.TempDir()
	if n, err := clearInvalidMarks(dir); err != nil || n != 0 {
		t.Fatalf("a datadir that does not exist yet: %d (%v)", n, err)
	}
	src := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer src.Close()
	if err := src.MineBlocks(2); err != nil {
		t.Fatal(err)
	}
	node, _, err := OpenNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile, dir)
	if err != nil {
		t.Fatal(err)
	}
	feedBranch(t, node, src, 1, 2)
	bad := mineBlockWith(t, src, []*chain.Tx{spendNothing()})
	peer := p2p.NewPeer(p2p.Address{}, p2p.PeerInbound)
	if _, err := node.acceptHeaders(peer, []*chain.Header{bad.Header}); err != nil {
		t.Fatal(err)
	}
	if err := node.acceptBlock(peer, bad); err != nil {
		t.Fatal(err)
	}
	if !node.chain.IsInvalid(bad.Header.ID()) {
		t.Fatal("the block is not marked invalid")
	}
	node.Close()

	if n, err := clearInvalidMarks(dir); err != nil || n != 1 {
		t.Fatalf("dropped %d marks (%v), want 1", n, err)
	}
	again, height, err := OpenNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile, dir)
	if err != nil {
		t.Fatalf("the restart failed: %v", err)
	}
	defer again.Close()
	// The header is a header like any other again: the tip of the headers, with its body to come.
	if height != 3 || again.chain.IsInvalid(bad.Header.ID()) {
		t.Fatalf("headers at %d, still marked: %v", height, again.chain.IsInvalid(bad.Header.ID()))
	}
	if tip, err := again.store.Tip(); err != nil || tip.Height != 2 {
		t.Fatalf("the UTXO set moved: %+v (%v)", tip, err)
	}
	// Checked again, it fails again and is marked again.
	if err := again.acceptBlock(peer, bad); err != nil {
		t.Fatal(err)
	}
	if _, h, _ := again.chain.Tip(); h != 2 || !again.chain.IsInvalid(bad.Header.ID()) {
		t.Fatalf("after the second look: headers at %d, marked: %v", h, again.chain.IsInvalid(bad.Header.ID()))
	}
}

// A node that met the first block of a new rule on the old release marks it invalid. The mark
// must not outlive the upgrade: the new release on the same datadir checks the block again and
// follows the upgraded chain. Before, it stood at the fork height until the datadir was deleted.
func TestLateUpgraderFollowsTheChainAfterTheUpgrade(t *testing.T) {
	newRules := chain.RegTest
	newRules.Forks = append([]chain.ForkAt{}, chain.RegTest.Forks...)
	oldRules := chain.RegTest
	oldRules.Forks = nil
	for i, f := range newRules.Forks {
		if f.Fork == chain.ForkStrictOutputs {
			newRules.Forks[i].Height = 3
			continue
		}
		oldRules.Forks = append(oldRules.Forks, f)
	}
	upgraded := NewNode(newRules, chain.RegtestGenesis(), mh.TestProfile)
	defer upgraded.Close()
	ln, err := p2p.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go upgraded.Listen(ln)
	if err := upgraded.MineBlocks(6); err != nil {
		t.Fatal(err)
	}
	tcp := ln.Addr().(*net.TCPAddr)
	addr := p2p.Address{IP: tcp.IP, Port: uint16(tcp.Port), LastSeen: time.Now()}

	dir := t.TempDir()
	// run starts a node on the datadir and lets it sync until it has applied `want` blocks and,
	// with `marks` > 0, marked that many invalid.
	run := func(params chain.NetParams, want uint64, marks int) (opened uint64) {
		n, opened, err := OpenNodeWith(params, chain.RegtestGenesis(), mh.TestProfile, dir, store.Options{})
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		defer n.Close()
		n.addrs.Add(addr, addr.IP)
		var applied uint64
		var bad [][32]byte
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			n.MaintainOutbound()
			n.SyncBodiesOnce(time.Now())
			if tip, err := n.store.Tip(); err == nil {
				applied = tip.Height
			}
			bad, _ = n.store.InvalidIDs()
			if applied == want && len(bad) == marks {
				return opened
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("applied %d blocks with %d marked invalid, want %d and %d", applied, len(bad), want, marks)
		return opened
	}

	// The old release stops below the fork and marks the first block under the new rule.
	run(oldRules, 2, 1)
	// The old release again: its own verdict holds across a restart.
	if opened := run(oldRules, 2, 1); opened != 2 {
		t.Fatalf("the old release reopened at %d, want 2", opened)
	}
	// The new release on the same datadir: the mark is gone and the chain is followed.
	run(newRules, 6, 0)
}

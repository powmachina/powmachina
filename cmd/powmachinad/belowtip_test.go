package main

import (
	"bytes"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/p2p"
	"powmachina/internal/rpc"
	"powmachina/internal/work"
)

// On mainnet launch day a device without a job was told "lane G: paused by server: the state is
// not at the tip yet" for as long as the tip's body took — tens of seconds while the finder ran
// v1.0.1. These tests guard the work the node hands out instead: on the block it applied last.

// anyLaneTemplate asks for a template on every lane and returns the first one; a lane the rotation
// rule blocks is skipped, any other error is returned.
func anyLaneTemplate(t *testing.T, get func(mh.Lane) (*rpc.Template, error)) (*rpc.Template, mh.Lane, error) {
	t.Helper()
	var last error
	for _, l := range []mh.Lane{mh.LaneG, mh.LaneC} {
		tpl, err := get(l)
		if err == nil {
			return tpl, l, nil
		}
		if strings.Contains(err.Error(), "rotation rule") {
			last = err
			continue
		}
		return nil, l, err
	}
	return nil, 0, last
}

// spendWithLock is spend with a lock time: the transaction may go into a block at that height or above.
func spendWithLock(t *testing.T, sk *[32]byte, pk []byte, op chain.Outpoint, coin chain.Coin, value int64,
	lock uint32) *chain.Tx {
	t.Helper()
	tx := &chain.Tx{Version: 1, LockTime: lock,
		Inputs:  []chain.TxIn{{PrevTxID: op.TxID, PrevIndex: op.Index}},
		Outputs: []chain.TxOut{{Value: value, Script: pk}}}
	sig, err := chain.SignInput(tx, 0, []chain.Coin{coin}, sk, chain.RegTest.At(1))
	if err != nil {
		t.Fatal(err)
	}
	tx.Witness = []chain.Witness{{Items: [][]byte{sig}}}
	return tx
}

// headerOnly hands a node the header of the source's tip and not its body.
func headerOnly(t *testing.T, node, src *Node, from, to uint64) {
	t.Helper()
	var headers []*chain.Header
	for h := from; h <= to; h++ {
		id, ok := src.chain.BlockIDAt(h)
		if !ok {
			t.Fatalf("the source has no block %d", h)
		}
		hdr, _ := src.chain.HeaderByID(id)
		headers = append(headers, hdr)
	}
	if _, err := node.acceptHeaders(p2p.NewPeer(p2p.Address{}, p2p.PeerInbound), headers); err != nil {
		t.Fatal(err)
	}
}

// While the tip's body is missing, a template that may go below the tip is built on the applied
// block, consistently: the height, the difficulty and the transactions are those of the block above
// the applied one. A block found on it is valid — a node that has only the applied chain takes it.
func TestTemplateBelowTipBuildsOnTheAppliedBlock(t *testing.T) {
	src := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer src.Close()
	if err := src.MineBlocks(2); err != nil {
		t.Fatal(err)
	}
	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()
	verifier := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer verifier.Close()
	for _, n := range []*Node{node, verifier} {
		feedBranch(t, n, src, 1, 2)
	}
	applied, _ := node.chain.BlockIDAt(2)

	// Three transactions for the mempool, accepted against the block above the header tip (4): one
	// that fits anywhere, one locked until height 4 and its child. The coins are on both nodes.
	type key struct {
		sk   *[32]byte
		pk   []byte
		op   chain.Outpoint
		coin chain.Coin
	}
	var keys []key
	for _, seed := range []byte{61, 62} {
		sk, pk, op, coin := fundedKey(t, node, seed, 1_000_000)
		fundedKey(t, verifier, seed, 1_000_000)
		keys = append(keys, key{sk, pk, op, coin})
	}

	if err := src.MineBlocks(1); err != nil {
		t.Fatal(err)
	}
	headerOnly(t, node, src, 3, 3)
	if _, h, _ := node.chain.Tip(); h != 3 {
		t.Fatalf("setup: the header tip is %d, want 3", h)
	}
	if a, _ := node.appliedHeight(); a != 2 {
		t.Fatalf("setup: applied height %d, want 2", a)
	}

	free := spend(t, keys[0].sk, keys[0].pk, keys[0].op, keys[0].coin, 900_000)
	locked := spendWithLock(t, keys[1].sk, keys[1].pk, keys[1].op, keys[1].coin, 900_000, 4)
	child := spend(t, keys[1].sk, keys[1].pk, chain.Outpoint{TxID: locked.TxID()},
		chain.Coin{Value: 900_000, Script: keys[1].pk}, 800_000)
	for i, tx := range []*chain.Tx{free, locked, child} {
		if err := node.SubmitTx(tx); err != nil {
			t.Fatalf("transaction %d: %v", i, err)
		}
	}

	// gettemplate without below_tip answers as before v1.0.3.
	if _, _, err := anyLaneTemplate(t, node.Template); !errors.Is(err, work.ErrTipNotApplied) {
		t.Fatalf("a plain template while the body is missing: %v, want ErrTipNotApplied", err)
	}

	tpl, lane, err := anyLaneTemplate(t, node.TemplateBelowTip)
	if err != nil {
		t.Fatalf("no template below the tip: %v", err)
	}
	if tpl.PrevBlock != hex.EncodeToString(applied[:]) || tpl.Height != 3 {
		t.Fatalf("the template builds on %s at %d, want the applied block %x at 3", tpl.PrevBlock[:12], tpl.Height, applied[:6])
	}
	bits, err := node.chain.NextBitsOn(applied, lane)
	if err != nil || tpl.Bits != hex.EncodeToString([]byte{byte(bits >> 24), byte(bits >> 16), byte(bits >> 8), byte(bits)}) {
		t.Fatalf("the bits %s are not the applied block's next bits %08x (%v)", tpl.Bits, bits, err)
	}
	freeID, lockedID, childID := free.TxID(), locked.TxID(), child.TxID()
	if !slices.Contains(tpl.TxIDs, hex.EncodeToString(freeID[:])) {
		t.Fatal("the template left out a transaction that fits at height 3")
	}
	if slices.Contains(tpl.TxIDs, hex.EncodeToString(lockedID[:])) || slices.Contains(tpl.TxIDs, hex.EncodeToString(childID[:])) {
		t.Fatal("the template carries a transaction locked until height 4, or its child")
	}

	// The stratum port gets the same work. Mine it.
	wt, err := node.WorkTemplate(lane)
	if err != nil || wt.NoBlock {
		t.Fatalf("stratum template: %+v, %v", wt, err)
	}
	j, err := work.Build(wt, bytes.Repeat([]byte{7}, 32), chain.RegTest)
	if err != nil {
		t.Fatal(err)
	}
	pow, err := node.pow(3)
	if err != nil {
		t.Fatal(err)
	}
	var blk *chain.Block
	for nonce := uint64(0); nonce < 5_000_000 && blk == nil; nonce++ {
		h := j.Header
		h.Nonce = nonce
		if ok, err := pow.VerifyPoW(&h); err != nil {
			t.Fatal(err)
		} else if ok {
			blk = j.Block(nonce)
		}
	}
	if blk == nil {
		t.Fatal("no nonce found")
	}
	id := blk.Header.ID()

	// Valid: a node standing on the applied block takes it as its new tip, through every check.
	if err := verifier.SubmitBlock(blk); err != nil {
		t.Fatalf("the block found below the tip is not valid: %v", err)
	}
	if a, _ := verifier.appliedHeight(); a != 3 {
		t.Fatalf("the verifier applied up to %d, want 3", a)
	}

	// The node itself takes it too: as its tip when it wins against the body-less one, otherwise
	// stored beside it (and the miner hears "stale", so its work goes in as a share).
	err = node.SubmitBlock(blk)
	switch {
	case err == nil:
		if _, _, tip := node.chain.Tip(); tip != id {
			t.Fatal("submitblock succeeded but the block is not the tip")
		}
		if a, _ := node.appliedHeight(); a != 3 {
			t.Fatalf("the node applied up to %d, want 3", a)
		}
	case errors.Is(err, ErrBlockStale) && errors.Is(err, work.ErrBlockBeside):
		if !node.chain.Has(id) || !node.store.HasBody(id) {
			t.Fatal("the block was refused as stale but not stored")
		}
	default:
		t.Fatalf("the node refused the block found on its own template: %v", err)
	}
}

// Work below the tip is only for a small lag on the active branch with the state settled: a node
// catching up, or one in the middle of a reorg, keeps answering ErrTipNotApplied.
func TestTemplateBelowTipOnlyForASmallLag(t *testing.T) {
	src := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer src.Close()
	if err := src.MineBlocks(5); err != nil {
		t.Fatal(err)
	}
	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()
	feedBranch(t, node, src, 1, 2)

	headerOnly(t, node, src, 3, 4)
	if _, _, err := anyLaneTemplate(t, node.TemplateBelowTip); err != nil {
		t.Fatalf("two blocks behind: %v", err)
	}

	node.applyMu.Lock()
	node.reorged = true
	node.applyMu.Unlock()
	if _, _, err := anyLaneTemplate(t, node.TemplateBelowTip); !errors.Is(err, work.ErrTipNotApplied) {
		t.Fatalf("in the middle of a reorg: %v, want ErrTipNotApplied", err)
	}
	node.applyMu.Lock()
	node.reorged = false
	node.applyMu.Unlock()

	headerOnly(t, node, src, 5, 5)
	if _, _, err := anyLaneTemplate(t, node.TemplateBelowTip); !errors.Is(err, work.ErrTipNotApplied) {
		t.Fatalf("three blocks behind: %v, want ErrTipNotApplied", err)
	}
	// A block on the applied block is not taken there either: it is simply stale.
	if err := node.SubmitBlock(&chain.Block{Header: &chain.Header{PrevBlock: mustBlockID(t, node, 2), Height: 3}}); !errors.Is(err, ErrBlockStale) {
		t.Fatalf("a block three below the tip: %v, want ErrBlockStale", err)
	}
}

func mustBlockID(t *testing.T, n *Node, height uint64) [32]byte {
	t.Helper()
	id, ok := n.chain.BlockIDAt(height)
	if !ok {
		t.Fatalf("no block at %d", height)
	}
	return id
}

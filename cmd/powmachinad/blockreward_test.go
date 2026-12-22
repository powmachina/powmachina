package main

import (
	"testing"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
)

// blockReward against the state a block leaves: every miner's credit, the fees, the pot — at the
// ordinary price, with more units than the pot covers, with a payout in the same block and with a
// dust credit that returns to the pot.
func TestBlockRewardMatchesTheCredits(t *testing.T) {
	set := chain.NewUTXOSet()
	finder, big, small := [32]byte{1}, [32]byte{2}, [32]byte{3}
	block := func(height uint32, own uint8, txs []*chain.Tx, shares map[[32]byte][]uint8) *chain.Block {
		var list []*chain.Share
		n := uint64(0)
		for p, weights := range shares {
			for _, w := range weights {
				n++
				s := &chain.Share{Header: chain.Header{Version: 1, Height: height - 1, Bits: chain.RegtestTargetBits, Nonce: n},
					BodyRoot: p, Commit: chain.ShareCommit{Payout: p, Weight: w}}
				s.Header.MerkleRoot = chain.ShareRoot(s.BodyRoot, &s.Commit)
				list = append(list, s)
			}
		}
		b := &chain.Block{Header: &chain.Header{Version: 1, Height: height}, Share: chain.ShareCommit{Payout: finder, Weight: own}}
		if len(list) > 0 {
			st, err := chain.NewSettlement(list, uint64(height))
			if err != nil {
				t.Fatal(err)
			}
			b.Settlement = *st
		}
		b.Txs = append([]*chain.Tx{chain.BuildCoinbase(uint64(height), nil, [32]byte{}, chain.RegTest)}, txs...)
		return b
	}
	coin := chain.Outpoint{TxID: [32]byte{9}}
	set.AddCoin(coin, chain.Coin{Value: 5000, Script: small[:]})
	spend := &chain.Tx{Version: 1, Inputs: []chain.TxIn{{PrevTxID: coin.TxID}}, Outputs: []chain.TxOut{{Value: 3766, Script: big[:]}}}

	heavy := make([]uint8, 40)
	for i := range heavy {
		heavy[i] = chain.MaxShareWeight
	}
	for _, c := range []struct {
		name          string
		b             *chain.Block
		fees          int64
		byPrice, dust bool
	}{
		{"no shares", block(1, 0, nil, nil), 0, true, false},
		{"shares and a fee", block(2, 1, []*chain.Tx{spend}, map[[32]byte][]uint8{finder: {0, 3}, big: {11, 11, 5}, small: {0}}), 1234, true, false},
		{"more units than the pot covers", block(3, 1, nil, map[[32]byte][]uint8{finder: {11}, big: heavy}), 0, false, false},
		{"payouts and dust", block(3+uint32(chain.InactiveBlocks), 2, nil, map[[32]byte][]uint8{big: {4}}), 0, true, true},
	} {
		undo, err := set.Apply(c.b)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		r := blockReward(c.b, undo)
		if r.Fees != c.fees || (r.Price > 0) != c.byPrice || (r.Returned > 0) != c.dust {
			t.Errorf("%s: fees %d, price %d, returned %d", c.name, r.Fees, r.Price, r.Returned)
		}
		if got := r.Pot - r.Paid; got != set.Pot() {
			t.Errorf("%s: the pot after is %d, the state has %d", c.name, got, set.Pot())
		}
		var sum int64
		for p, credit := range r.Credits {
			sum += credit
			after, _, err := set.Credit(p)
			if err != nil {
				t.Fatal(err)
			}
			before := int64(0)
			// What was paid out in this block is gone before the shares are credited.
			if e := undo.Credits[p]; e != nil && after.PaidAt != uint64(c.b.Header.Height) && chain.CreditExpiry(*e) > uint64(c.b.Header.Height) {
				before = e.Amount
			}
			if after.Amount-before != credit {
				t.Errorf("%s: miner %x was credited %d, the reward says %d", c.name, p[:1], after.Amount-before, credit)
			}
		}
		if sum != r.Paid || c.byPrice && r.Paid != r.Price*int64(r.Units) {
			t.Errorf("%s: paid %d, the credits make %d, %d units at %d", c.name, r.Paid, sum, r.Units, r.Price)
		}
	}
}

// The node answers for every block of its branch, the last one too, and not for one it left.
func TestNodeTellsWhatABlockPaid(t *testing.T) {
	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()
	if err := node.MineBlocks(3); err != nil {
		t.Fatal(err)
	}
	if err := node.SubmitBlock(mineBlockWith(t, node, nil, shareOn(t, node, 1, 11), shareOn(t, node, 2, 12))); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		_, tip, _ := node.chain.Tip()
		var last int64
		for h := uint64(1); h <= tip; h++ {
			id, _ := node.chain.BlockIDAt(h)
			b, ok := node.Block(id)
			if !ok {
				t.Fatalf("no body at %d", h)
			}
			r, ok := node.BlockReward(b)
			if !ok {
				t.Fatalf("height %d: no answer", h)
			}
			if r.Pot != last+chain.MinerSubsidy(h) {
				t.Fatalf("height %d: the pot is %d after one that left %d", h, r.Pot, last)
			}
			last = r.Pot - r.Paid
		}
		if last != node.store.Pot() {
			t.Fatalf("the last block left %d, the state has %d", last, node.store.Pot())
		}
	}
	check()
	if err := node.MineBlocks(1); err != nil {
		t.Fatal(err)
	}
	check()
	// A block that was never applied, on a height of the branch.
	other := mineBlockWith(t, node, nil)
	other.Header.Height = 2
	if _, ok := node.BlockReward(other); ok {
		t.Fatal("an answer for a block that is not on the branch")
	}
}

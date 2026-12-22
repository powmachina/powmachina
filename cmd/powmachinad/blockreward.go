package main

import (
	"math/bits"
	"sync"

	"powmachina/internal/chain"
	"powmachina/internal/rpc"
)

// What a block paid its shares, for getblock (the Sharepool spec §3.2).
//
// The price of a share unit depends on the pot, and the pot on every block below. The node does not
// have to walk them: the undo data of an applied block holds the pot and the credits as they were
// before it. The numbers follow chain.CreditStep, which stays the only thing that decides what is
// credited, and they are held against what it left behind — the pot the next block started from.
// A block whose numbers do not add up to it, or whose undo data the node does not have, is
// answered without them: the RPC states what was credited or nothing, never an estimate.

// rewardsKept bounds the cache of rewards: the explorer asks for the last blocks again and again.
const rewardsKept = 256

type rewardCache struct {
	mu   sync.Mutex
	byID map[[32]byte]*rpc.BlockReward
}

func (c *rewardCache) get(id [32]byte) *rpc.BlockReward {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byID[id]
}

func (c *rewardCache) put(id [32]byte, r *rpc.BlockReward) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byID == nil || len(c.byID) >= rewardsKept {
		c.byID = make(map[[32]byte]*rpc.BlockReward)
	}
	c.byID[id] = r
}

// BlockReward is what the block paid; ok is false when the node cannot say it exactly.
func (n *Node) BlockReward(b *chain.Block) (*rpc.BlockReward, bool) {
	id, height := b.Header.ID(), uint64(b.Header.Height)
	if height == 0 {
		return nil, false
	}
	// Only a block of the active branch: another one paid nothing, and its undo data goes.
	if at, ok := n.chain.BlockIDAt(height); !ok || at != id {
		return nil, false
	}
	if r := n.rewards.get(id); r != nil {
		return r, true
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	undo, err := n.store.Undo(id)
	if err != nil {
		return nil, false
	}
	after, ok := n.potAfter(id, height)
	if !ok {
		return nil, false
	}
	r := blockReward(b, undo)
	if r.Pot-r.Paid != after {
		return nil, false
	}
	n.rewards.put(id, r)
	return r, true
}

// potAfter is the pot a block of the active branch left: what the next one started from, or the
// state's when it is the last one applied. Called under n.mu.
func (n *Node) potAfter(id [32]byte, height uint64) (int64, bool) {
	if next, ok := n.chain.BlockIDAt(height + 1); ok {
		if undo, err := n.store.Undo(next); err == nil {
			return undo.Pot, true
		}
	}
	if tip, err := n.store.Tip(); err != nil || tip.ID != id {
		return 0, false
	}
	pot := n.store.Pot()
	// A block applied in between would have moved both.
	tip, err := n.store.Tip()
	return pot, err == nil && tip.ID == id
}

func blockReward(b *chain.Block, undo *chain.BlockUndo) *rpc.BlockReward {
	height := uint64(b.Header.Height)
	r := &rpc.BlockReward{Credits: make(map[[32]byte]int64)}
	for _, e := range undo.Spent {
		r.Fees += e.Coin.Value
	}
	for _, tx := range b.Txs {
		if tx.IsCoinbase() {
			continue
		}
		for _, o := range tx.Outputs {
			r.Fees -= o.Value
		}
	}
	// The credits of keys that stopped mining, too small to pay out, go back into the pot.
	for _, c := range undo.Credits {
		if c != nil && chain.CreditExpiry(*c) <= height && chain.CreditIsDust(*c) {
			r.Returned += c.Amount
		}
	}
	r.Pot = undo.Pot + chain.MinerSubsidy(height) + r.Fees + r.Returned

	tally := b.Settlement.Tally()
	own := tally[b.Share.Payout]
	own.Shares++
	own.Units += b.Share.Units()
	tally[b.Share.Payout] = own
	for _, t := range tally {
		r.Units += t.Units
	}
	price := r.Pot / chain.PotPriceDivisor
	hi, lo := bits.Mul64(uint64(price), r.Units)
	byPrice := hi == 0 && lo <= uint64(r.Pot)
	if byPrice {
		r.Price = price
	}
	for p, t := range tally {
		var credit int64
		if byPrice {
			credit = price * int64(t.Units)
		} else {
			// More units than the pot covers at the price: it was split in proportion.
			h, l := bits.Mul64(uint64(r.Pot), t.Units)
			q, _ := bits.Div64(h, l, r.Units)
			credit = int64(q)
		}
		r.Credits[p] = credit
		r.Paid += credit
	}
	return r
}

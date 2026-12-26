package main

import (
	"runtime"
	"sync"
	"weak"

	"powmachina/internal/store"
)

// The number of coins in the UTXO set, counted once per applied tip.
//
// The store has no counter: the count is a walk over the whole set (store.CoinCount). `getinfo` and
// `/metrics` both report it, and every page of the explorer asks for `getinfo` — so the walk ran on
// every one of those calls, and its cost grows with the chain. The set changes only when a block is
// applied or unwound, so the count of one applied tip is good until the tip is another one.

// utxoCount is one node's count and the applied tip it was taken at.
type utxoCount struct {
	// mu is held over the walk too: callers that arrive during one wait for its result instead of
	// each walking the set themselves.
	mu    sync.Mutex
	known bool
	tip   store.Tip
	count int
}

// utxoCounts keeps the count beside the node it belongs to, by a weak pointer: a node that is no
// longer used takes its entry with it.
var utxoCounts sync.Map // weak.Pointer[Node] -> *utxoCount

func (n *Node) utxoCount() *utxoCount {
	key := weak.Make(n)
	if c, ok := utxoCounts.Load(key); ok {
		return c.(*utxoCount)
	}
	c, loaded := utxoCounts.LoadOrStore(key, &utxoCount{})
	if !loaded {
		runtime.AddCleanup(n, func(k weak.Pointer[Node]) { utxoCounts.Delete(k) }, key)
	}
	return c.(*utxoCount)
}

// cachedCoinCount is coinCount that walks the set only when the applied tip has changed since the
// last walk. Like coinCount it answers -1 when the set cannot be counted; that is never kept.
func (n *Node) cachedCoinCount() int {
	c := n.utxoCount()
	c.mu.Lock()
	defer c.mu.Unlock()
	tip, err := n.store.Tip()
	if err == nil && c.known && c.tip == tip {
		return c.count
	}
	count := n.coinCount()
	// A block applied during the walk leaves a count that may belong to either tip. It is still
	// the answer for this call, but it is kept only when the tip stood still.
	after, afterErr := n.store.Tip()
	if count >= 0 && err == nil && afterErr == nil && after == tip {
		c.known, c.tip, c.count = true, tip, count
	} else {
		c.known = false
	}
	return count
}

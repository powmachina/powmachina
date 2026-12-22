package chain

import (
	"math/big"
	"slices"
)

// The active branch: its index by height, and where the tip goes when the block it stands on cannot
// be used any more.

// setTipLocked moves the tip and brings the height index with it. Every change of the tip goes
// through here. It costs as many steps as blocks change: one for a block on top, the depth of the
// fork for a reorg.
func (hc *HeaderChain) setTipLocked(n *node) {
	hc.tip = n
	base := hc.baseLocked()
	want := int(n.height-base) + 1
	if want < len(hc.active) {
		clear(hc.active[want:])
		hc.active = hc.active[:want]
	}
	for len(hc.active) < want {
		hc.active = append(hc.active, nil)
	}
	for a := n; a != nil && hc.active[a.height-base] != a; a = hc.byID[a.header.PrevBlock] {
		hc.active[a.height-base] = a
		if a.id == hc.genesis {
			break
		}
	}
}

// baseLocked is the genesis height, the first one in the index.
func (hc *HeaderChain) baseLocked() uint64 { return hc.byID[hc.genesis].height }

// activeAtLocked returns the active branch's block at a height, nil above the tip.
func (hc *HeaderChain) activeAtLocked(height uint64) *node {
	base := hc.baseLocked()
	if height < base || height-base >= uint64(len(hc.active)) {
		return nil
	}
	return hc.active[height-base]
}

// onActiveLocked says whether a block is on the active branch.
func (hc *HeaderChain) onActiveLocked(n *node) bool { return hc.activeAtLocked(n.height) == n }

// usableLocked says whether a block can be the tip: neither it nor anything below it is invalid or
// parked.
func (hc *HeaderChain) usableLocked(n *node) bool {
	return !n.tainted && !hc.hasParkedAncestorLocked(n)
}

// reselectLocked chooses the tip again after a block was marked invalid, parked or unparked. It
// returns true if the tip moved.
//
// The tip steps down to its own nearest usable ancestor, and any other branch has to win from there
// the way it always does: under finality, the reorg limit and MESS. A block that turned out unusable
// is no reason to waive them for a branch they had refused.
func (hc *HeaderChain) reselectLocked() bool {
	old := hc.tip
	cur := old
	for cur.id != hc.genesis && !hc.usableLocked(cur) {
		cur = hc.byID[cur.header.PrevBlock]
	}
	if cur != old {
		hc.setTipLocked(cur)
	}

	// The work is one comparison and rules out nearly every block there is, so it goes first.
	var cands []*node
	for _, n := range hc.byID {
		if n.work.Cmp(cur.work) > 0 && !isSiblingLocked(n, cur) && hc.usableLocked(n) {
			cands = append(cands, n)
		}
	}
	slices.SortFunc(cands, func(a, b *node) int {
		if c := b.work.Cmp(a.work); c != 0 {
			return c
		}
		if lessID(a.id, b.id) {
			return -1
		}
		return 1
	})
	best := cur
	for _, n := range cands {
		if ok, _ := hc.beatsTipLocked(n); ok {
			best = n
			break
		}
	}
	if best == cur {
		return cur != old
	}
	// Between siblings the votes and the lower ID decide, not the work (siblings.go). A sibling of
	// the best block stands on the same parent, so the reorg limit and MESS hold for it too.
	first := best
	for _, n := range hc.byID {
		if isSiblingLocked(n, first) && hc.usableLocked(n) && hc.prefersSiblingLocked(n, best) &&
			!hc.leavesFinalityLocked(n, hc.byID[n.header.PrevBlock]) {
			best = n
		}
	}
	hc.setTipLocked(best)
	return hc.tip != old
}

// beatsTipLocked says whether a competing branch may replace the active one: more work, and on a
// chain the node may defend also finality, the reorg limit and MESS. It moves nothing.
func (hc *HeaderChain) beatsTipLocked(cand *node) (bool, error) {
	if !hc.anchoredLocked() {
		// A chain that has not reached the checkpoints has no first-seen advantage and no depth
		// to hide behind: more work wins.
		return cand.work.Cmp(hc.tip.work) > 0, nil
	}
	fork := hc.forkPointBoundedLocked(cand, ReorgLimit+1)
	if fork == nil {
		return false, nil
	}
	if hc.leavesFinalityLocked(cand, fork) {
		return false, ErrFinalityRewrite
	}
	age := int64(hc.tip.header.Time) - int64(fork.header.Time)
	localWork := new(big.Int).Sub(hc.tip.work, fork.work)
	candWork := new(big.Int).Sub(cand.work, fork.work)
	return AcceptsReorg(localWork, candWork, age), nil
}

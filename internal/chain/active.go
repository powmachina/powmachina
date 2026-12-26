package chain

import (
	"math/big"
	"slices"
	"time"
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
	age := hc.messAgeLocked(fork)
	localWork := new(big.Int).Sub(hc.tip.work, fork.work)
	candWork := new(big.Int).Sub(cand.work, fork.work)
	return AcceptsReorg(localWork, candWork, age), nil
}

// messAgeLocked is the age MESS gives a fork that leaves the active branch at `fork`: how long the
// node has been defending what it would lose.
//
// By the headers it is the time of our tip minus the time of the fork block. But header times say
// when a branch was mined, not when this node got it. A node that was away — started from a
// checkpoint, or back after hours offline — takes the first branch a peer hands it, and if that is
// one small miner's private branch with hours on its headers, the node would defend it against the
// real chain with the full multiple. So the age is also at most the time the node has really held
// the branch, by its own clock (node.seen):
//
//   - since our first block after the fork arrived, and
//   - twice the time since the block that completes half of our work after the fork arrived. A
//     branch that grew in front of the node has half of its work for half of its age, so this takes
//     nothing from it. It is there for a branch whose first block the node did see — one block sent
//     to it alone just before it went away — while the rest came in one piece much later.
//
// The smallest of the three counts. A block with no recorded arrival counts by its header time, as
// before. Arrival is written once, when the header is accepted; announcing a block again does not
// move it, so nobody can make a chain the node has held for hours look young. A clock that went
// backwards gives an age of zero: less protection for a while, never more.
func (hc *HeaderChain) messAgeLocked(fork *node) int64 {
	age := int64(hc.tip.header.Time) - int64(fork.header.Time)
	first := hc.activeAtLocked(fork.height + 1)
	if first == nil {
		return age // the tip is the fork block: nothing of ours is at stake
	}
	now := hc.now().Unix()
	age = min(age, now-first.arrival())

	// The lowest block of ours with at least half of the work since the fork below or in it. The
	// work only grows with the height, so it is a binary search in the height index.
	ours := new(big.Int).Sub(hc.tip.work, fork.work)
	lo, hi := first.height, hc.tip.height
	twice := new(big.Int)
	for lo < hi {
		mid := lo + (hi-lo)/2
		twice.Sub(hc.activeAtLocked(mid).work, fork.work)
		twice.Lsh(twice, 1)
		if twice.Cmp(ours) >= 0 {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	if held := now - hc.activeAtLocked(lo).arrival(); held < age/2 {
		age = 2 * held
	}
	return max(age, 0)
}

// arrival is when the node accepted the block, or the block's own time when that was not kept.
func (n *node) arrival() int64 {
	if n.seen > 0 {
		return n.seen
	}
	return int64(n.header.Time)
}

// SeenAt returns when the node accepted a header, in unix seconds by its own clock. It is false for
// a header the node does not hold and for one whose arrival nobody recorded. The storage keeps it
// next to the header and hands it back at a restart (LoadHeaderSeen).
func (hc *HeaderChain) SeenAt(id [32]byte) (int64, bool) {
	hc.mu.RLock()
	defer hc.mu.RUnlock()
	n, ok := hc.byID[id]
	if !ok || n.seen <= 0 {
		return 0, false
	}
	return n.seen, true
}

// BlockIDAtHeld is BlockIDAt for a block the node has held for at least `hold` by its own clock: it
// is the lookup finality decides by (NetParams.FinalityHold). A block that came later than that —
// or whose arrival lies ahead of a clock that went back — is not there for it yet.
func (hc *HeaderChain) BlockIDAtHeld(height uint64, hold time.Duration) ([32]byte, bool) {
	hc.mu.RLock()
	defer hc.mu.RUnlock()
	n := hc.activeAtLocked(height)
	if n == nil {
		return [32]byte{}, false
	}
	if hold > 0 && hc.now().Unix()-n.arrival() < int64(hold/time.Second) {
		return [32]byte{}, false
	}
	return n.id, true
}

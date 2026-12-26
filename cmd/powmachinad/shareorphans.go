package main

import (
	"errors"
	"net"
	"sync"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/p2p"
)

// A share can arrive before the block it builds on: a miner gets a new job the moment its node has
// the block, and the share it finds can overtake the block on the way to a third node. That node
// does not know the parent yet and used to drop the share — and nobody sends it again, so the
// miner lost it. Such shares wait here, briefly, for their block.
//
// The parent is unknown, so nothing about the share can be checked yet (not even its PoW, which
// needs the parent's difficulty): the room is small, a peer gets a part of it, and a share waits
// at most a minute. A block that does not come in a minute is not coming for this share anyway —
// it would expire eight blocks later.
const (
	maxOrphanShares     = 4096
	maxOrphanSharesPeer = 512
	orphanShareTTL      = time.Minute
)

// maxBadOrphans is how many bad shares of one peer are looked at before the rest are dropped.
const maxBadOrphans = 4

type orphanShare struct {
	s            *chain.Share
	from, origin string
	host         string // the machine behind from (orphanHost): the budget is per host, not per connection
	at           time.Time
}

type shareOrphans struct {
	mu       sync.Mutex
	byParent map[[32]byte][]orphanShare
	perPeer  map[string]int
	n        int
}

// add files a share whose parent is unknown; false = no room.
func (o *shareOrphans) add(s *chain.Share, from, origin string, now time.Time) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.byParent == nil {
		o.byParent, o.perPeer = map[[32]byte][]orphanShare{}, map[string]int{}
	}
	host := orphanHost(from)
	if o.perPeer[host] >= maxOrphanSharesPeer {
		o.expireLocked(now)
		if o.perPeer[host] >= maxOrphanSharesPeer {
			return false // one host cannot take more than its share, however many connections it opens
		}
	}
	if o.n >= maxOrphanShares {
		o.expireLocked(now)
		// Still full of live waiters: make room for this one by dropping the oldest across all hosts,
		// rather than refusing — an honest share that overtook its block should not lose its place to
		// a room a griefer filled first.
		for o.n >= maxOrphanShares && o.evictOldestLocked() {
		}
		if o.n >= maxOrphanShares {
			return false
		}
	}
	p := s.Header.PrevBlock
	o.byParent[p] = append(o.byParent[p], orphanShare{s: s, from: from, origin: origin, host: host, at: now})
	o.perPeer[host]++
	o.n++
	return true
}

// orphanHost is whose budget a waiting share counts against: the machine behind the address it
// came from, the way bans tell machines apart (p2p.HostKey). An IPv6 host has a whole /64 to
// itself, so by the exact address one of them would take the room with a new address for every
// connection. What is not an address — a share of the node's own miner, a test's "peer" — keeps
// its name.
func orphanHost(from string) string {
	host := hostOf(from)
	if ip := net.ParseIP(host); ip != nil {
		return p2p.HostKey(p2p.Address{IP: ip})
	}
	return host
}

// evictOldestLocked drops the single oldest waiting share and reports whether one was dropped.
func (o *shareOrphans) evictOldestLocked() bool {
	var oldP [32]byte
	oldI, found := -1, false
	for p, list := range o.byParent {
		for i, e := range list {
			if !found || e.at.Before(o.byParent[oldP][oldI].at) {
				oldP, oldI, found = p, i, true
			}
		}
	}
	if !found {
		return false
	}
	list := o.byParent[oldP]
	e := list[oldI]
	o.byParent[oldP] = append(list[:oldI], list[oldI+1:]...)
	if len(o.byParent[oldP]) == 0 {
		delete(o.byParent, oldP)
	}
	o.n--
	if o.perPeer[e.host]--; o.perPeer[e.host] <= 0 {
		delete(o.perPeer, e.host)
	}
	return true
}

// take hands back the shares waiting for a block that has now arrived.
func (o *shareOrphans) take(parent [32]byte, now time.Time) []orphanShare {
	o.mu.Lock()
	defer o.mu.Unlock()
	list := o.byParent[parent]
	if len(list) == 0 {
		return nil
	}
	delete(o.byParent, parent)
	out := list[:0]
	for _, e := range list {
		o.n--
		o.perPeer[e.host]--
		if o.perPeer[e.host] <= 0 {
			delete(o.perPeer, e.host)
		}
		if now.Sub(e.at) <= orphanShareTTL {
			out = append(out, e)
		}
	}
	return out
}

func (o *shareOrphans) expireLocked(now time.Time) {
	for p, list := range o.byParent {
		keep := list[:0]
		for _, e := range list {
			if now.Sub(e.at) <= orphanShareTTL {
				keep = append(keep, e)
				continue
			}
			o.n--
			o.perPeer[e.host]--
			if o.perPeer[e.host] <= 0 {
				delete(o.perPeer, e.host)
			}
		}
		if len(keep) == 0 {
			delete(o.byParent, p)
		} else {
			o.byParent[p] = keep
		}
	}
}

func (o *shareOrphans) len() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.n
}

// retryOrphanShares takes the shares that waited for a block. Not under applyMu: taking a share can
// switch to a sibling, which applies blocks.
func (n *Node) retryOrphanShares(parent [32]byte) {
	bad := map[string]int{}
	for _, e := range n.shareOrphans.take(parent, time.Now()) {
		if e.from != "" && bad[e.from] >= maxBadOrphans {
			continue
		}
		if err := n.acceptShare(e.s, e.from, e.origin); errors.Is(err, errBadShare) {
			// Nothing could be checked when it came in, so its sender pays now, and the rest of
			// what it sent is not worth a hash each.
			n.mu.Lock()
			l := n.shareLinks[e.from]
			n.mu.Unlock()
			if l != nil && l.peer != nil {
				n.chargeBadShare(l.peer, err)
			}
			bad[e.from]++
		}
	}
}

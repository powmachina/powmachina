package main

import (
	"log"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/rpc"
)

// A tip that stopped moving.
//
// A node cut off from the network looked exactly like a healthy one: the log was quiet and the
// status said synced, because with no peer there was nobody to report a longer chain. The node
// now tells the two apart by the one thing a stranger cannot fake — how long ago its own tip
// last moved.

const (
	// stallAfter is how old the tip may get before the node calls it stalled. Twenty block
	// times, and twice the rotation relief: with one lane missing the chain still makes a block
	// every six minutes or so, and that is a slow network, not a node that lost it.
	stallAfter = max(20*chain.BlockTime, 2*chain.LaneRotationRelief)
	// stallWarnEvery is how often a stalled node says so.
	stallWarnEvery = 10 * time.Minute
	// stallCheckEvery is how often the node looks.
	stallCheckEvery = time.Minute
)

// noteProgress records that the chain moved: a header was accepted or a block applied.
func (n *Node) noteProgress() { n.progress.Store(time.Now().UnixNano()) }

// netHealth is how the node stands towards the network at `now`.
//
// Stalled needs both an old tip and no progress since: a node downloading history has a tip
// months old and is doing fine. Alone is stricter on purpose, it does not wait: with no peer
// and an old tip nothing can be said about the network at all.
func (n *Node) netHealth(now time.Time) rpc.NetHealth {
	tip, _, _ := n.chain.Tip()
	age := now.Sub(tip.Timestamp())
	peers, _ := n.peers.PeerHeights()
	idle := now.Sub(time.Unix(0, n.progress.Load()))
	return rpc.NetHealth{
		TipAge:         age,
		Stalled:        age > stallAfter && idle > stallAfter,
		Alone:          peers == 0 && age > stallAfter,
		OutboundPeers:  n.peers.Outbound(),
		OutboundGroups: n.peers.OutboundGroups(),
	}
}

// NetHealth implements rpc.Backend.
func (n *Node) NetHealth() rpc.NetHealth { return n.netHealth(time.Now()) }

// warnStalled says that the tip stopped moving, once in stallWarnEvery while it lasts. It runs
// from a maintenance loop of its own.
func (n *Node) warnStalled(now time.Time) {
	h := n.netHealth(now)
	if !h.Stalled {
		n.stallWarned = time.Time{}
		return
	}
	if !n.stallWarned.IsZero() && now.Sub(n.stallWarned) < stallWarnEvery {
		return
	}
	n.stallWarned = now
	_, height, _ := n.chain.Tip()
	peers, best := n.peers.PeerHeights()
	hint := ""
	switch {
	case peers == 0:
		hint = " — the node is alone: check the network, the firewall and the -addnode peers"
	case n.peers.NetworkHeight() > height:
		// By the median of the peers the node chose, not by the highest: that one is printed, but
		// any single peer can make it whatever it likes.
		hint = " — the peers report a longer chain this node does not follow: check that it runs the current release"
	}
	log.Printf("⚠ no block for %s, the tip is %d; peers %d (outbound %d in %d groups); the highest chain a peer reports: %d%s",
		h.TipAge.Round(time.Second), height, peers, h.OutboundPeers, h.OutboundGroups, best, hint)
}

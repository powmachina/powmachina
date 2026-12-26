package main

import (
	"fmt"
	"testing"
	"time"

	"powmachina/internal/chain"
)

func orphanAt(i int) *chain.Share {
	return &chain.Share{Header: chain.Header{PrevBlock: [32]byte{byte(i), byte(i >> 8), byte(i >> 16)}}}
}

// The per-peer budget is a host's, not a connection's. One host that opens a fresh connection
// (a new ephemeral port, a new `from`) for each slice still fills only its own share of the room.
func TestOrphanBudgetIsPerHostNotConnection(t *testing.T) {
	var o shareOrphans
	now := time.Now()
	for i := 0; i < maxOrphanSharesPeer+100; i++ {
		from := fmt.Sprintf("198.51.100.7:%d", 1024+i) // same host, a new port each time
		o.add(orphanAt(i), from, from, now)
	}
	if o.len() != maxOrphanSharesPeer {
		t.Fatalf("one host took %d places over many connections, want at most %d", o.len(), maxOrphanSharesPeer)
	}
	// Another host still finds its room.
	if !o.add(orphanAt(99999), "203.0.113.9:5000", "203.0.113.9:5000", now) {
		t.Fatal("a second host found no room though only one host had filled its share")
	}

	// An IPv6 host has a /64 of addresses: a new one for every connection is still the one host,
	// the way a ban sees it.
	before := o.len()
	for i := 0; i < maxOrphanSharesPeer+100; i++ {
		from := fmt.Sprintf("[2001:db8:1:2::%x]:7696", i+1)
		o.add(orphanAt(200000+i), from, from, now)
	}
	if got := o.len() - before; got != maxOrphanSharesPeer {
		t.Fatalf("one IPv6 /64 took %d places over many addresses, want at most %d", got, maxOrphanSharesPeer)
	}
	// The /64 next to it is somebody else.
	if !o.add(orphanAt(300000), "[2001:db8:1:3::1]:7696", "[2001:db8:1:3::1]:7696", now) {
		t.Fatal("another IPv6 /64 found no room")
	}
	// Where a share came from is not always an address: those keep a budget under their own name.
	for i := 0; i < maxOrphanSharesPeer+1; i++ {
		if got, want := o.add(orphanAt(400000+i), "peer", "peer", now), i < maxOrphanSharesPeer; got != want {
			t.Fatalf("share %d of \"peer\": taken = %v", i, got)
		}
	}
	if !o.add(orphanAt(500000), "", "", now) {
		t.Fatal("a share with no sender found no room")
	}
	// Taking them back empties the budgets, whatever they were keyed by.
	o.expireLocked(now.Add(2 * orphanShareTTL))
	if o.len() != 0 || len(o.perPeer) != 0 {
		t.Fatalf("after everything expired: %d shares, %d budgets", o.len(), len(o.perPeer))
	}
}

// A full room drops the oldest waiter for a newcomer rather than refusing it, so an honest
// share that overtook its block is not kept out by a room filled earlier.
func TestFullOrphanRoomEvictsOldest(t *testing.T) {
	var o shareOrphans
	now := time.Now()
	for i := 0; i < maxOrphanShares; i++ {
		from := fmt.Sprintf("10.%d.%d.%d:9", i>>16&0xff, i>>8&0xff, i&0xff) // a distinct host each
		o.add(orphanAt(i), from, from, now)
	}
	if o.len() != maxOrphanShares {
		t.Fatalf("room holds %d, want it full at %d", o.len(), maxOrphanShares)
	}
	// A newcomer, later, must get in — the room makes space by dropping the oldest.
	if !o.add(orphanAt(maxOrphanShares+1), "203.0.113.50:9", "203.0.113.50:9", now.Add(time.Second)) {
		t.Fatal("a full room refused a newcomer instead of dropping the oldest waiter")
	}
	if o.len() != maxOrphanShares {
		t.Fatalf("after eviction the room holds %d, want %d", o.len(), maxOrphanShares)
	}
}

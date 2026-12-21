package main

import (
	"net"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/p2p"
)

// fakeConn registers a connection to a peer at ip:port without any network behind it, the way the
// handshake does, and returns the peer that messages from it would carry.
func fakeConn(t *testing.T, n *Node, ip string, port uint16) *p2p.Peer {
	t.Helper()
	near, far := net.Pipe()
	t.Cleanup(func() { _ = near.Close(); _ = far.Close() })
	addr := p2p.Address{IP: net.ParseIP(ip), Port: port}
	n.addConn(addr, p2p.NewConn(near, chain.RegTest.Magic), nil)
	return p2p.NewPeer(addr, p2p.PeerInbound)
}

// Same-genesis peers are counted by the release they report, per connection; whatever is not a
// clean release counts as unknown, and a connection that closed is forgotten.
func TestPeerReleasesAreCountedPerConnection(t *testing.T) {
	n := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer n.Close()

	a := fakeConn(t, n, "198.51.100.1", 1)
	b := fakeConn(t, n, "198.51.100.2", 1)
	c := fakeConn(t, n, "203.0.113.3", 1)
	d := fakeConn(t, n, "203.0.113.4", 1)
	_ = fakeConn(t, n, "203.0.113.5", 1) // connected, never sent its genesis message

	n.notePeerRelease(a, "v1.0.2")
	n.notePeerRelease(b, "1.0.2") // the same release written without the v
	n.notePeerRelease(c, "v1.0.1")
	n.notePeerRelease(d, `v9.9.9"} 1`+"\n") // not a release: must not reach a label
	got := n.PeerReleases()
	want := map[string]int{"v1.0.2": 2, "v1.0.1": 1, "": 2}
	if len(got) != len(want) {
		t.Fatalf("peer releases %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("peer releases %v, want %v", got, want)
		}
	}

	// A second genesis message from the same connection replaces the first, it does not add.
	n.notePeerRelease(c, "v1.0.2")
	if got := n.PeerReleases(); got["v1.0.2"] != 3 || got["v1.0.1"] != 0 {
		t.Fatalf("after a repeated message: %v", got)
	}

	n.removeConn(a.Addr)
	if got := n.PeerReleases(); got["v1.0.2"] != 2 {
		t.Fatalf("a closed connection still counts: %v", got)
	}
	n.mu.Lock()
	left := len(n.peerReleases)
	n.mu.Unlock()
	if left != 3 {
		t.Fatalf("%d releases remembered, want 3 (b, c, d)", left)
	}

	// A message that comes after its connection is gone is not remembered.
	n.notePeerRelease(a, "v1.0.2")
	n.mu.Lock()
	_, kept := n.peerReleases[addrOf(a)]
	n.mu.Unlock()
	if kept {
		t.Fatal("the release of a closed connection was stored")
	}

	m := n.metrics(time.Now())
	vals := parseMetrics(t, m)
	if vals[`powm_peers_by_release{release="v1.0.2"}`] != 2 || vals[`powm_peers_by_release{release="unknown"}`] != 2 {
		t.Fatalf("powm_peers_by_release:\n%s", grepMetrics(m, "powm_peers_by_release"))
	}
}

// Over a real connection: the genesis message of a peer on our genesis records its release, and
// the record goes with the connection.
func TestPeerReleaseFromTheGenesisMessage(t *testing.T) {
	a, addrA, cleanup := listeningNode(t)
	defer cleanup()
	a.SetRelease("v1.0.2")

	c := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	c.SetRelease("v1.0.3")
	if err := c.connectOutbound(addrA, p2p.PeerOutboundFull); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool { return a.PeerReleases()["v1.0.3"] == 1 },
		"the release of a peer on the same genesis was not recorded")

	c.Close()
	waitFor(t, 5*time.Second, func() bool { return len(a.PeerReleases()) == 0 },
		"the release of a peer that left is still counted")
}

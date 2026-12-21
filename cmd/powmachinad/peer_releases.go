package main

import (
	"powmachina/internal/p2p"
	"powmachina/internal/stratum"
)

// Which releases the peers on our own network run.
//
// Every peer says which release it runs in its genesis message (genesis_peers.go). Until v1.0.3 the
// node only looked at it for a peer on another genesis, to notice a testnet reset. For a peer on our
// genesis it was thrown away, and with it the one thing an operator wants to know on a launch day:
// how much of the network already runs the release that fixes what is hurting it. On 2026-12-21 a
// single slow-sending v1.0.1 node held bodies back from its peers, and nobody could see how many
// of them were still out there.
//
// What a peer says about itself is not evidence of anything — it can claim any release. So the
// strings are only counted, never acted on: they go into getinfo.peer_releases and the
// powm_peers_by_release metric, and (newer_release.go) into an informational notice that needs
// several netgroups to agree. A string that is not exactly a clean release counts as unknown
// ("" in getinfo, release="unknown" in /metrics); only stratum.CanonicalRelease's rebuilt "vX.Y.Z"
// is ever stored, so no byte a peer chose reaches a log line, a JSON key or a label value.

// peerRelease is what one connection's peer reported.
type peerRelease struct {
	release string // canonical "vX.Y.Z", or "" when the peer sent no clean release
	group   string // the peer's netgroup (p2p.Netgroup), the unit the notice counts in
}

// notePeerRelease records the release a peer on our genesis reported. It is kept per connection and
// only while the connection is up: removeConn forgets it, so a peer that reconnects is counted once
// and one that left stops counting at once. A message that arrives for a connection that is not (or
// no longer) registered is ignored — otherwise it would stay in the map for good.
func (n *Node) notePeerRelease(peer *p2p.Peer, raw string) {
	rel, ok := stratum.CanonicalRelease(raw)
	if !ok {
		rel = ""
	}
	key := addrOf(peer)
	group := string(p2p.Netgroup(peer.Addr.IP, nil))
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, live := n.conns[key]; !live {
		return
	}
	if n.peerReleases == nil {
		n.peerReleases = make(map[string]peerRelease)
	}
	n.peerReleases[key] = peerRelease{release: rel, group: group}
}

// PeerReleases implements rpc.Backend: how many connected peers run each release. The key "" counts
// the peers that sent no clean release — an unstamped build, a node from before the genesis message,
// one that has not sent it yet, or one that sent something else. Every connection is counted once,
// so the values add up to the node's connections (powm_peers).
func (n *Node) PeerReleases() map[string]int {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make(map[string]int)
	for key := range n.conns {
		out[n.peerReleases[key].release]++
	}
	return out
}

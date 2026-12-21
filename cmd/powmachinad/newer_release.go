package main

import (
	"fmt"
	"sort"

	"powmachina/internal/chain"
	"powmachina/internal/stratum"
)

// The newer-release notice: peers on our own network run a release newer than this node.
//
// A node is updated by its owner, and the owner learns about a release from the website, the forum
// or Discord — or not at all. The nodes that were still on v1.0.1 on launch day held bodies back
// from everybody else, and their owners had no way to know from the node itself. The peers know:
// each one says in its genesis message which release it runs (peer_releases.go). When enough of
// them run something newer, the node says so — in the log, in getinfo.warnings and in the stratum
// login notice its miners print.
//
// It is informational and nothing else. It never changes what the node does, it is a "notice" and
// not a "warning" so -degrade-on-unknown-fork never reacts to it (getinfo keeps synced and
// trusted_work), and the link it gives is the fixed download page compiled into the binary, never
// anything a peer sent.
//
// Why a netgroup quorum: a release string is self-reported. Anybody can open connections and claim
// v9.9.9, and a notice that one machine can raise is a notice an attacker can aim at every node's
// owner ("update now") — at best noise, at worst a lure towards whatever a fake "update" turns out
// to be. So the reports are counted per netgroup, the unit the addrman already uses against an
// eclipse (p2p.Netgroup), like the genesis watch does (genesis_peers.go). And the version the notice
// names is the highest one that a quorum of netgroups reports at least: one group claiming v9.9.9
// next to two honest v1.0.3 groups makes the notice say v1.0.3, not v9.9.9.

const (
	// newerReleaseQuorum is how many netgroups have to report a newer release on mainnet.
	//
	// Higher than genesisQuorum (2) on purpose. Mainnet has many peers in many netgroups, so a real
	// release reaches three groups within hours of being published and the higher bar costs
	// nothing; it is also where a false "update" message would reach the most owners and miners,
	// so it is where faking one should cost the most. The testnet and regtest have a handful of
	// nodes, often two operators, and keep the genesis watch's bar so the notice can be seen there
	// at all.
	newerReleaseQuorum = 3
	// newerReleaseCode is the notice's code in getinfo.warnings.
	newerReleaseCode = "newer-release"
)

// newerReleaseQuorumFor is the quorum on the given network.
func newerReleaseQuorumFor(params chain.NetParams) int {
	if params.Magic == chain.MainNet.Magic {
		return newerReleaseQuorum
	}
	return genesisQuorum
}

// newerRelease reports whether peers in at least the quorum of netgroups run a release newer than
// this node, and which: the highest release that `quorum` netgroups run at least. groups is how
// many netgroups report anything newer. An unstamped build ("dev") cannot compare and never
// reports.
func (n *Node) newerRelease() (rel string, groups int, ok bool) {
	if _, own := stratum.CanonicalRelease(n.release); !own {
		return "", 0, false
	}
	n.mu.Lock()
	best := make(map[string]string) // netgroup -> the highest newer release a live peer in it reports
	for key := range n.conns {
		pr, have := n.peerReleases[key]
		if !have || pr.release == "" {
			continue
		}
		if newer, known := stratum.NewerRelease(n.release, pr.release); !known || !newer {
			continue
		}
		if cur, seen := best[pr.group]; !seen {
			best[pr.group] = pr.release
		} else if higher, _ := stratum.NewerRelease(cur, pr.release); higher {
			best[pr.group] = pr.release
		}
	}
	n.mu.Unlock()

	quorum := newerReleaseQuorumFor(n.params)
	if len(best) < quorum {
		return "", len(best), false
	}
	rels := make([]string, 0, len(best))
	for _, r := range best {
		rels = append(rels, r)
	}
	// Highest first; the quorum-th one is the highest that `quorum` groups run at least.
	sort.Slice(rels, func(i, j int) bool {
		newer, _ := stratum.NewerRelease(rels[j], rels[i])
		return newer
	})
	return rels[quorum-1], len(best), true
}

// releaseWarnings is the getinfo.warnings entry for a newer release, or nothing.
func (n *Node) releaseWarnings() []chain.UpgradeWarning {
	rel, groups, ok := n.newerRelease()
	if !ok {
		return nil
	}
	return []chain.UpgradeWarning{{
		// A notice, not a warning: -degrade-on-unknown-fork reacts to warnings only, and a claim
		// peers make about themselves must never switch anything in the node.
		Severity: "notice",
		Code:     newerReleaseCode,
		Message: fmt.Sprintf("peers in %d network groups report running PowMachina %s; this node runs %s — "+
			"a newer release is available: %s", groups, rel, n.release, updatePage),
	}}
}

// releaseNotice is the stratum login line for the same thing, or "".
func (n *Node) releaseNotice() string {
	rel, _, ok := n.newerRelease()
	if !ok {
		return ""
	}
	return fmt.Sprintf("this node runs PowMachina %s and the network already runs %s — you can keep mining, nothing "+
		"changes for your blocks or shares; the node's owner should update: %s", n.release, rel, updatePage)
}

// logNewerRelease writes one line when the notice appears or names another release, and one when it
// clears. last is what the previous call returned; it returns the release now in force ("" for
// none). It is called from the upgrade watcher (main.go), every few minutes.
func (n *Node) logNewerRelease(last string, logf func(string, ...any)) string {
	rel, groups, ok := n.newerRelease()
	switch {
	case ok && rel != last:
		logf("a newer release is available: peers in %d network groups report running %s, this node runs %s — "+
			"nothing changes in how the node works; update: %s", groups, rel, n.release, updatePage)
		return rel
	case !ok && last != "":
		logf("the newer-release notice cleared: fewer than %d network groups report a release newer than %s",
			newerReleaseQuorumFor(n.params), n.release)
		return ""
	case ok:
		return rel
	}
	return ""
}

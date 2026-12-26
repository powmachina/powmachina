package main

import (
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/p2p"
	"powmachina/internal/stratum"
)

// The genesis exchange (p2p.CmdGenesis).
//
// Right after the handshake each side says which genesis it stands on and which release it runs.
// A peer on another genesis is dropped: not a single block of it is any use, and before this a
// node from before a testnet reset kept such peers forever and never learned anything.
//
// The other direction matters more. When peers from at least genesisQuorum different netgroups say
// they are on one other genesis and run a newer release, the network has moved on — a testnet
// reset — and this node has not. It raises a warning (the log, getinfo.warnings, the stratum login
// notice) so its owner updates instead of mining a chain nobody follows.
//
// On mainnet the genesis never changes, so the warning is never raised there: a peer claiming
// another one is wrong or lying, and is only dropped. One machine cannot raise it anywhere either —
// the reports are counted per netgroup, the same unit the addrman uses against an eclipse.

const (
	// genesisQuorum is how many netgroups have to report the same newer network.
	genesisQuorum = 2
	// genesisReportTTL is how long a report counts. A node that was updated stops seeing the
	// reports (it no longer differs) and the warning clears after this.
	genesisReportTTL = time.Hour
	// genesisWarnCode is the warning's code in getinfo.warnings.
	genesisWarnCode = "network-moved-genesis"
)

type genesisReport struct {
	id      [32]byte
	release string
	seen    time.Time
}

// genesisWatch keeps the latest foreign-genesis report per netgroup.
type genesisWatch struct {
	mu      sync.Mutex
	byGroup map[string]genesisReport
}

func (w *genesisWatch) note(group string, r genesisReport) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.byGroup == nil {
		w.byGroup = map[string]genesisReport{}
	}
	w.byGroup[group] = r
}

// movedTo returns the newer network enough netgroups report — its genesis and the highest release
// seen for it — or ok=false. `release` is this node's own release; reports of an older or an
// unknown release do not count (an old node from before a reset is not "the network moved on").
func (w *genesisWatch) movedTo(release string, now time.Time) (id [32]byte, rel string, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	groups := map[[32]byte]int{}
	best := map[[32]byte]string{}
	for g, r := range w.byGroup {
		if now.Sub(r.seen) > genesisReportTTL {
			delete(w.byGroup, g)
			continue
		}
		if newer, known := stratum.NewerRelease(release, r.release); !known || !newer {
			continue
		}
		groups[r.id]++
		if b := best[r.id]; b == "" {
			best[r.id] = r.release
		} else if newer, _ := stratum.NewerRelease(b, r.release); newer {
			best[r.id] = r.release
		}
	}
	// The most reported network wins; ties are broken by the ID so the answer is stable.
	ids := make([][32]byte, 0, len(groups))
	for id := range groups {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if groups[ids[i]] != groups[ids[j]] {
			return groups[ids[i]] > groups[ids[j]]
		}
		return hex.EncodeToString(ids[i][:]) < hex.EncodeToString(ids[j][:])
	})
	if len(ids) == 0 || groups[ids[0]] < genesisQuorum {
		return id, "", false
	}
	return ids[0], best[ids[0]], true
}

// SetRelease sets the release this node is part of ("v0.2.15"); it goes out in the genesis message
// and decides which reports mean the network moved on. Empty or "dev" = an unstamped build: the
// node still sends and checks the genesis, but never raises the warning.
func (n *Node) SetRelease(v string) { n.release = v }

// sendGenesis tells a freshly connected peer which chain we stand on.
func (n *Node) sendGenesis(conn *p2p.Conn) {
	rel := n.release
	if len(rel) > p2p.MaxReleaseBytes {
		rel = rel[:p2p.MaxReleaseBytes]
	}
	payload, err := (&p2p.GenesisMsg{ID: n.chain.GenesisID(), Release: rel}).Encode()
	if err != nil {
		payload, _ = (&p2p.GenesisMsg{ID: n.chain.GenesisID()}).Encode()
	}
	_ = conn.Send(&p2p.Message{Command: p2p.CmdGenesis, Payload: payload})
}

// errForeignGenesis ends the connection to a peer on another chain. It is not misbehaviour: the
// peer is honest, only on another network (usually a testnet from before or after a reset).
var errForeignGenesis = errors.New("the peer is on another genesis")

// onGenesis handles a peer's genesis message.
func (n *Node) onGenesis(peer *p2p.Peer, payload []byte) error {
	g, err := p2p.DecodeGenesis(payload)
	if err != nil {
		n.peers.Charge(peer, p2p.MisbehaviorBadMessage, "a malformed message")
		return err
	}
	ours := n.chain.GenesisID()
	if g.ID == ours {
		n.notePeerRelease(peer, g.Release)
		return nil
	}
	if n.params.Magic != chain.MainNet.Magic {
		n.genesisWatch.note(string(p2p.Netgroup(peer.Addr.IP, nil)),
			genesisReport{id: g.ID, release: g.Release, seen: time.Now()})
	}
	// An address we dialled ourselves counts as a failed attempt, so the addrman stops offering a
	// node of another network again and again.
	if peer.Kind.Outbound() {
		n.addrs.Attempt(peer.Addr)
	}
	rel := g.Release
	if rel == "" {
		rel = "an unstamped build"
	}
	return fmt.Errorf("%w (%x…, %s) — disconnecting", errForeignGenesis, g.ID[:4], rel)
}

// genesisWarnings is what ForkStatus.Network carries: the network moved to a new genesis.
func (n *Node) genesisWarnings() []chain.UpgradeWarning {
	if n.params.Magic == chain.MainNet.Magic {
		return nil
	}
	id, rel, ok := n.genesisWatch.movedTo(n.release, time.Now())
	if !ok {
		return nil
	}
	return []chain.UpgradeWarning{{
		Severity: "warning",
		Code:     genesisWarnCode,
		Message: fmt.Sprintf("the %s has moved to a new genesis (%x…) that peers running %s are on; this node runs %s "+
			"and is mining a chain the others have left — update: %s",
			n.params.Name, id[:4], rel, n.release, updatePage),
	}}
}

// minerNotice is the stratum login notice for the same situation (stratum.ServerOptions.NodeNotice).
// When the network has not moved to another genesis, it is the newer-release notice instead, if
// there is one (newer_release.go): an old chain matters more than an old release.
func (n *Node) minerNotice() string {
	w := n.genesisWarnings()
	if len(w) == 0 {
		return n.releaseNotice()
	}
	return fmt.Sprintf("this node is on an old %s chain — the network moved to a new genesis. Blocks mined here do not "+
		"count. Ask the node's owner to update, or point the miner at an updated node: %s", n.params.Name, updatePage)
}

// updatePage is where an owner is pointed for a newer release.
const updatePage = "https://powmachina.com/download/"

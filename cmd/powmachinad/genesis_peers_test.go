package main

import (
	"strings"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/p2p"
)

// One machine, an older release or a stale report must not say the network moved on.
func TestGenesisWatchNeedsQuorumAndNewerRelease(t *testing.T) {
	now := time.Now()
	other := [32]byte{7}
	var w genesisWatch

	w.note("a", genesisReport{id: other, release: "v0.2.15", seen: now})
	if _, _, ok := w.movedTo("v0.2.14", now); ok {
		t.Fatal("a single netgroup raised the warning")
	}

	w.note("b", genesisReport{id: other, release: "v0.2.16", seen: now})
	id, rel, ok := w.movedTo("v0.2.14", now)
	if !ok || id != other || rel != "v0.2.16" {
		t.Fatalf("two netgroups on a newer release: %x %q %v", id[:2], rel, ok)
	}

	// The same reports seen from a node that is newer itself: these are old nodes, not the network.
	if _, _, ok := w.movedTo("v0.2.20", now); ok {
		t.Fatal("peers on an older release raised the warning")
	}
	// An unstamped build cannot compare releases and never warns.
	if _, _, ok := w.movedTo("dev", now); ok {
		t.Fatal("a dev build raised the warning")
	}
	// Reports expire.
	if _, _, ok := w.movedTo("v0.2.14", now.Add(genesisReportTTL+time.Minute)); ok {
		t.Fatal("expired reports still count")
	}
}

// A node from before a reset has to tell its owner; a mainnet node never does.
func TestGenesisWarningOnlyOffMainnet(t *testing.T) {
	report := func(n *Node) {
		other := [32]byte{9}
		n.genesisWatch.note("a", genesisReport{id: other, release: "v0.2.15", seen: time.Now()})
		n.genesisWatch.note("b", genesisReport{id: other, release: "v0.2.15", seen: time.Now()})
	}

	n := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer n.Close()
	n.SetRelease("v0.2.14")
	report(n)
	ws := n.ForkStatus().Warnings()
	if len(ws) != 1 || ws[0].Code != genesisWarnCode || ws[0].Severity != "warning" {
		t.Fatalf("warnings: %+v", ws)
	}
	if !strings.Contains(ws[0].Message, "v0.2.15") || !strings.Contains(ws[0].Message, updatePage) {
		t.Fatalf("the warning does not say what to update to: %q", ws[0].Message)
	}
	if n.minerNotice() == "" {
		t.Fatal("miners on this node are not told")
	}

	params := chain.RegTest
	params.Magic = chain.MainNet.Magic
	m := NewNode(params, chain.RegtestGenesis(), mh.TestProfile)
	defer m.Close()
	m.SetRelease("v0.2.14")
	report(m)
	if ws := m.ForkStatus().Warnings(); len(ws) != 0 {
		t.Fatalf("mainnet raised %+v", ws)
	}
	if m.minerNotice() != "" {
		t.Fatal("mainnet told its miners")
	}
}

// Two nodes on different genesis blocks (a testnet before and after a reset) shake hands, swap the
// genesis message and both hang up; the one that listened records the other's report.
func TestPeerOnAnotherGenesisIsDropped(t *testing.T) {
	a, addrA, cleanup := listeningNode(t)
	defer cleanup()
	a.SetRelease("v0.2.14")

	other := *chain.RegtestGenesis()
	other.Time++
	b := NewNode(chain.RegTest, &other, mh.TestProfile)
	defer b.Close()
	b.SetRelease("v0.2.15")

	conns := func(n *Node) int {
		n.mu.Lock()
		defer n.mu.Unlock()
		return len(n.conns)
	}
	recorded := func() bool {
		a.genesisWatch.mu.Lock()
		defer a.genesisWatch.mu.Unlock()
		r, ok := a.genesisWatch.byGroup[string(p2p.Netgroup(addrA.IP, nil))]
		return ok && r.id == other.ID() && r.release == "v0.2.15"
	}
	// Whoever hangs up first may do it with the other's messages unread; TCP then resets the
	// connection, and the report on its way can be lost with it. A node hears it at the next
	// connection, so this one dials again too.
	for try := 0; try < 5 && !recorded(); try++ {
		if err := b.connectOutbound(addrA, p2p.PeerOutboundFull); err != nil {
			t.Fatal(err)
		}
		waitFor(t, 5*time.Second, func() bool { return conns(b) == 0 },
			"the node that dialled kept a peer on another genesis")
		for end := time.Now().Add(time.Second); !recorded() && time.Now().Before(end); {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !recorded() {
		t.Fatal("the listening node did not record the report")
	}
	waitFor(t, 5*time.Second, func() bool { return conns(a) == 0 },
		"the listening node kept a peer on another genesis")

	// Nodes on the same genesis stay connected.
	c := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer c.Close()
	c.SetRelease("v0.2.15")
	if err := c.connectOutbound(addrA, p2p.PeerOutboundFull); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { return conns(a) == 1 }, "a peer on the same genesis did not connect")
	time.Sleep(300 * time.Millisecond)
	if conns(a) != 1 || conns(c) != 1 {
		t.Fatalf("a peer on the same genesis was dropped (%d/%d)", conns(a), conns(c))
	}
}

// expectGenesis reads the genesis announcement the node sends right after the
// handshake, so a raw test peer sees the messages it actually waits for next.
func expectGenesis(t *testing.T, conn *p2p.Conn) {
	t.Helper()
	msg, err := conn.Recv()
	if err != nil {
		t.Fatalf("expected the genesis announcement: %v", err)
	}
	if msg.Command != p2p.CmdGenesis {
		t.Fatalf("first message after the handshake is %q, want %q", msg.Command, p2p.CmdGenesis)
	}
	g, err := p2p.DecodeGenesis(msg.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if g.ID != chain.RegtestGenesis().ID() {
		t.Fatalf("announced genesis %x, want the regtest one", g.ID[:8])
	}
}

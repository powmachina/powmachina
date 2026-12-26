package main

import (
	"encoding/json"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/p2p"
	"powmachina/internal/rpc"
)

func getInfo(t *testing.T, n *Node) map[string]any {
	t.Helper()
	srv := rpc.NewServer(n, "")
	req := httptest.NewRequest("POST", "http://127.0.0.1/", strings.NewReader(`{"method":"getinfo"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	var out struct {
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.Result == nil {
		t.Fatalf("getinfo: %v %s", err, w.Body.String())
	}
	return out.Result
}

// A node with no peer and an old tip does not call itself synced, and once nothing has moved the
// tip for stallAfter it says so in the log — once in ten minutes, not every round.
func TestIsolatedNodeIsNotSyncedAndSaysSo(t *testing.T) {
	params := chain.TestNet
	params.DNSSeeds, params.FixedSeeds = nil, nil
	node := NewNode(params, chain.TestnetGenesis(), mh.TestProfile)
	defer node.Close()

	info := getInfo(t, node)
	if info["peers"] != float64(0) || info["synced"] != false {
		t.Fatalf("peers = %v, synced = %v: no peer and a tip from the genesis is not synced", info["peers"], info["synced"])
	}
	// The node has only just started: nothing has had the time to stall yet.
	if info["stalled"] != false {
		t.Fatal("a node that has just started reports a stalled tip")
	}
	if age, _ := info["tip_age_s"].(float64); age < stallAfter.Seconds() {
		t.Fatalf("tip_age_s = %v", info["tip_age_s"])
	}

	buf := captureLog(t)
	now := time.Now()
	node.warnStalled(now)
	if buf.has("no block for")() {
		t.Fatalf("a warning before anything stalled: %s", buf.String())
	}
	later := now.Add(stallAfter + time.Second)
	node.warnStalled(later)
	if !buf.has("no block for")() || !buf.has("the tip is 0; peers 0 (outbound 0 in 0 groups)")() || !buf.has("the node is alone")() {
		t.Fatalf("no warning about the stalled tip: %s", buf.String())
	}
	node.warnStalled(later.Add(stallCheckEvery))
	if got := strings.Count(buf.String(), "no block for"); got != 1 {
		t.Fatalf("%d warnings within ten minutes, want 1", got)
	}
	node.warnStalled(later.Add(stallWarnEvery))
	if got := strings.Count(buf.String(), "no block for"); got != 2 {
		t.Fatalf("%d warnings after ten minutes, want 2", got)
	}
	if h := node.netHealth(later); !h.Stalled || !h.Alone {
		t.Fatalf("stalled = %v, alone = %v", h.Stalled, h.Alone)
	}
}

// A fresh tip is a fresh tip with or without peers, and an old tip that still moves is a node
// catching up, not a stalled one. With a peer connected an old tip leaves the node synced: a
// network that stopped has to be able to start again.
func TestStallNeedsAnOldTipThatDoesNotMove(t *testing.T) {
	server, addr, cleanup := listeningNode(t)
	defer cleanup()
	if err := server.MineBlocks(2); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if h := server.netHealth(now.Add(stallAfter / 2)); h.Stalled || h.Alone {
		t.Fatalf("a tip %s old: stalled = %v, alone = %v", h.TipAge, h.Stalled, h.Alone)
	}
	if info := getInfo(t, server); info["synced"] != true || info["stalled"] != false {
		t.Fatalf("a node that has just mined a block: synced = %v, stalled = %v", info["synced"], info["stalled"])
	}
	later := now.Add(2 * stallAfter)
	if h := server.netHealth(later); !h.Stalled || !h.Alone {
		t.Fatalf("an old tip, nothing moving, no peer: stalled = %v, alone = %v", h.Stalled, h.Alone)
	}
	// Something moved the chain a moment before: catching up.
	server.progress.Store(later.Add(-time.Minute).UnixNano())
	if h := server.netHealth(later); h.Stalled {
		t.Fatal("a node whose chain moved a minute ago reports a stalled tip")
	}

	// A peer, and the node is not alone any more.
	client := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer client.Close()
	client.addrs.Add(addr, addr.IP)
	if err := client.FillOutboundOnce(p2p.PeerOutboundFull); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { p, _, _ := server.SyncState(); return p == 1 }, "the server did not file the peer")
	server.progress.Store(now.UnixNano())
	if h := server.netHealth(later); !h.Stalled || h.Alone {
		t.Fatalf("an old tip with a peer: stalled = %v, alone = %v", h.Stalled, h.Alone)
	}
	if h := client.netHealth(time.Now()); h.OutboundPeers != 1 || h.OutboundGroups != 1 {
		t.Fatalf("outbound %d in %d groups, want 1 in 1", h.OutboundPeers, h.OutboundGroups)
	}
}

// One peer's word about its height decides nothing. A peer that connected to the node and claimed
// the highest height there is used to turn `synced` off for the whole node — the wallet stopped
// sending — and, once the tip was an hour old, to stop the node handing out work. The node now
// measures itself against the median of the peers it chose, and notes a height from a header
// only when it holds that header.
func TestOnePeersClaimDoesNotUnsyncTheNode(t *testing.T) {
	src, srcAddr, stopSrc := listeningNode(t)
	defer stopSrc()
	node, addr, cleanup := listeningNode(t)
	defer cleanup()
	if err := node.MineBlocks(2); err != nil {
		t.Fatal(err)
	}
	node.addrs.Add(srcAddr, net.ParseIP("88.198.113.1"))
	if err := node.FillOutboundOnce(p2p.PeerOutboundFull); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { p, _, _ := src.SyncState(); return p == 1 }, "the source did not file the peer")

	// The liar connects to the node and claims the end of the range in its handshake.
	conn, err := p2p.Dial(addr.String(), chain.RegTest.Magic)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ver := &p2p.VersionMsg{Protocol: p2p.ProtocolVersion, Timestamp: time.Now().Unix(), Nonce: 0xBAD,
		UserAgent: "/test/", StartHeight: 4294967295}
	if _, err := conn.Handshake(ver, 0xBAD, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { p, _, _ := node.SyncState(); return p == 2 }, "the node did not file the peer")

	info := getInfo(t, node)
	if info["synced"] != true {
		t.Fatalf("synced = %v with best_known %v at height %v: one inbound peer's claim", info["synced"], info["best_known"], info["height"])
	}
	if best, _ := info["best_known"].(float64); best > 2 {
		t.Fatalf("best_known = %v, the peer the node chose is at most at 2", info["best_known"])
	}
	if node.behindTheNetwork(time.Now().Add(2 * staleTipAge)) {
		t.Fatal("an old tip and one inbound peer's claim: the node stopped handing out work")
	}
	// The claim is still what the log line about a stalled tip prints.
	if _, best := node.peers.PeerHeights(); best != 4294967295 {
		t.Fatalf("the highest claim = %d", best)
	}
}

// A height is noted from a header the node filed or already had, not from one it did not take.
func TestHeightIsNotedOnlyFromHeadersTheNodeHolds(t *testing.T) {
	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()
	if err := node.MineBlocks(3); err != nil {
		t.Fatal(err)
	}
	peer := p2p.NewPeer(p2p.Address{IP: net.ParseIP("88.198.113.7"), Port: 27696}, p2p.PeerOutboundFull)
	if err := peer.CompleteHandshake(&p2p.VersionMsg{Protocol: p2p.ProtocolVersion, Nonce: 7}, node.nonce); err != nil {
		t.Fatal(err)
	}
	if _, err := node.peers.Add(peer); err != nil {
		t.Fatal(err)
	}
	// A header at a made-up height on a parent nobody has: not filed, not charged, not noted.
	tip, _, _ := node.chain.Tip()
	fake := *tip
	fake.Height = 4000000000
	fake.PrevBlock = [32]byte{0xfa, 0xce}
	payload, err := p2p.EncodeHeaders([]*chain.Header{&fake})
	if err != nil {
		t.Fatal(err)
	}
	if err := node.handle(nil, peer, &p2p.Message{Command: p2p.CmdHeaders, Payload: payload}); err != nil {
		t.Fatalf("a header on an unknown parent: %v", err)
	}
	if got := peer.KnownHeight(); got != 0 {
		t.Fatalf("the peer is noted at %d for a header the node did not take", got)
	}
	if node.behindTheNetwork(time.Now().Add(2 * staleTipAge)) {
		t.Fatal("a header the node did not take made it a node that is behind")
	}
	// A header the node has: the peer reaches that far.
	second, _ := node.chain.BlockIDAt(2)
	known, _ := node.chain.HeaderByID(second)
	if payload, err = p2p.EncodeHeaders([]*chain.Header{known}); err != nil {
		t.Fatal(err)
	}
	if err := node.handle(nil, peer, &p2p.Message{Command: p2p.CmdHeaders, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if got := peer.KnownHeight(); got != 2 {
		t.Fatalf("the peer sent the header of block 2 and is noted at %d", got)
	}
}

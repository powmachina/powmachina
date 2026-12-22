package main

import (
	"crypto/ed25519"
	"net"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/p2p"
)

// What a peer can make the node do, and when it is hung up on.

func servingNode(t *testing.T, params chain.NetParams) (*Node, p2p.Address) {
	t.Helper()
	node := NewNode(params, chain.Genesis(params), mh.TestProfile)
	ln, err := p2p.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go node.Listen(ln)
	t.Cleanup(func() { ln.Close(); node.Close() })
	tcp := ln.Addr().(*net.TCPAddr)
	return node, p2p.Address{IP: tcp.IP, Port: uint16(tcp.Port)}
}

// drain reads until the node hangs up and closes the returned channel then.
func drain(conn *p2p.Conn) <-chan struct{} {
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		for {
			if _, err := conn.Recv(); err != nil {
				return
			}
		}
	}()
	return gone
}

func mustHangUp(t *testing.T, gone <-chan struct{}, why string) {
	t.Helper()
	select {
	case <-gone:
	case <-time.After(20 * time.Second):
		t.Fatalf("the node did not hang up on %s", why)
	}
}

// Shares whose PoW does not hold cost a hash each: a few of them end the connection.
func TestBadSharesEndTheConnection(t *testing.T) {
	node, addr := servingNode(t, chain.MainNet) // the real difficulty over the test DAG
	conn := testPeer(t, node, addr.String(), 77)
	defer conn.Close()
	gone := drain(conn)
	enc := p2p.NewShareEncoder()
	for i := range 60 {
		s := shareOn(t, node, 9, uint64(1000+i))
		s.Header.Time = uint32(time.Now().Unix())
		if conn.Send(&p2p.Message{Command: p2p.CmdShares, Payload: enc.Encode([]*chain.Share{s})}) != nil {
			break
		}
	}
	mustHangUp(t, gone, "a peer sending bad shares")
	if got := node.sharePoW.computed.Load(); got == 0 || got > 8 {
		t.Fatalf("%d hashes computed for the bad shares", got)
	}
}

// Shares that waited for their block are charged to their sender when they turn out bad.
func TestBadOrphanSharesAreCharged(t *testing.T) {
	src := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer src.Close()
	node, addr := servingNode(t, chain.RegTest)
	conn := testPeer(t, node, addr.String(), 78)
	defer conn.Close()
	gone := drain(conn)
	enc := p2p.NewShareEncoder()
	for round := uint64(1); round <= 3; round++ { // ten points a bad share, four looked at a block
		if err := src.MineBlocks(1); err != nil {
			t.Fatal(err)
		}
		var list []*chain.Share
		for i := range 50 {
			s := shareOn(t, src, 9, uint64(i))
			s.Header.Bits ^= 1 // bad on any branch
			list = append(list, s)
		}
		if err := conn.Send(&p2p.Message{Command: p2p.CmdShares, Payload: enc.Encode(list)}); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(10 * time.Second); node.shareOrphans.len() < 50; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the shares did not arrive")
			}
		}
		feedBranch(t, node, src, round, round)
		for end := time.Now().Add(10 * time.Second); node.shareOrphans.len() > 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the shares were not taken up again")
			}
		}
	}
	mustHangUp(t, gone, "a peer whose waiting shares were bad")
}

// A peer that gives up its slot gives up its connection.
func TestInboundCapBoundsTheConnections(t *testing.T) {
	node, addr := servingNode(t, chain.RegTest)
	limit := p2p.DefaultManagerConfig().MaxInbound
	for i := range limit + 20 {
		rawPeer(t, addr, uint64(5000+i))
	}
	open := func() int { node.mu.Lock(); defer node.mu.Unlock(); return len(node.live) }
	for end := time.Now().Add(10 * time.Second); open() > limit; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d connections open, the cap is %d", open(), limit)
		}
	}
	if got := node.peers.Count(p2p.PeerInbound); got != limit {
		t.Fatalf("%d inbound peers counted, want %d", got, limit)
	}
}

// A proof of double signing is checked before the quorum of its height is built, and one that proves
// nothing ends the connection.
func TestEquivocationGates(t *testing.T) {
	node, addr := servingNode(t, chain.RegTest)
	if err := node.MineBlocks(300); err != nil {
		t.Fatal(err)
	}
	node.seatMu.Lock()
	clear(node.quorums)
	node.seatMu.Unlock()
	built := func() int { node.seatMu.Lock(); defer node.seatMu.Unlock(); return len(node.quorums) }

	conn := rawPeer(t, addr, 99)
	gone := drain(conn)
	send := func(ev *chain.Equivocation) {
		raw, err := p2p.EncodeEquivocation(ev)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Send(&p2p.Message{Command: p2p.CmdEquivocation, Payload: raw})
	}
	// Valid signatures of a made-up key, far below what finality still asks about and above the tip.
	_, stranger, _ := ed25519.GenerateKey(nil)
	gen := node.chain.GenesisID()
	for _, h := range []uint64{11, 12, 13, 5000} {
		ev := &chain.Equivocation{Height: h, First: chain.Sign(stranger, gen, h, [32]byte{1}), Second: chain.Sign(stranger, gen, h, [32]byte{2})}
		ev.Key = ev.First.Key
		send(ev)
	}
	sig := make([]byte, 64)
	fin, _, _ := node.finality.Finalized()
	send(&chain.Equivocation{Key: [32]byte{1}, Height: fin,
		First:  chain.Attestation{Height: fin, BlockID: [32]byte{1}, Key: [32]byte{1}, Signature: sig},
		Second: chain.Attestation{Height: fin, BlockID: [32]byte{2}, Key: [32]byte{1}, Signature: sig}})
	mustHangUp(t, gone, "a peer with an unsigned proof")
	if n := built(); n != 0 {
		t.Fatalf("%d quorums built for proofs of nobody", n)
	}
}

// Old quorums leave the cache once finality has passed them.
func TestQuorumCacheIsBounded(t *testing.T) {
	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()
	if err := node.MineBlocks(quorumCacheMin + 250); err != nil {
		t.Fatal(err)
	}
	_, tip, _ := node.chain.Tip()
	for h := uint64(0); h <= tip; h++ {
		node.quorumAt(h)
	}
	node.seatMu.Lock()
	defer node.seatMu.Unlock()
	if len(node.quorums) > quorumCacheMin+1 {
		t.Fatalf("%d quorums cached", len(node.quorums))
	}
}

// Peers that do not read hold up neither the header poll nor what runs after it.
func TestStuckPeersDoNotStopTheDriver(t *testing.T) {
	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()
	for i := range 2 {
		a, b := net.Pipe() // nobody reads the other end
		defer a.Close()
		defer b.Close()
		node.addConn(p2p.Address{IP: net.IPv4(1, 2, 3, byte(i+4)), Port: 1}, p2p.NewConn(a, chain.RegTest.Magic), nil)
	}
	began := time.Now()
	node.SyncBodiesOnce(began)
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("one round took %v", took)
	}
}

package main

import (
	"net"
	"slices"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/p2p"
)

// The lowest missing body is asked of every peer at once, but not on every round: the driver is
// woken by every announcement, and a hundred peers relaying the same inv used to turn one missing
// body into ten thousand getdata messages.
func TestHeadBroadcastIsRateLimited(t *testing.T) {
	b := newBodySync()
	a, c := [32]byte{1}, [32]byte{2}
	t0 := time.Unix(1_800_000_000, 0)

	if !b.broadcast(a, t0) {
		t.Fatal("a new head was not broadcast")
	}
	if b.broadcast(a, t0.Add(time.Second)) {
		t.Fatal("the same head was broadcast again after a second")
	}
	if b.broadcast(a, t0.Add(headBroadcastEvery-time.Millisecond)) {
		t.Fatal("the same head was broadcast again before headBroadcastEvery")
	}
	if !b.broadcast(a, t0.Add(headBroadcastEvery)) {
		t.Fatal("the same head was not broadcast again after headBroadcastEvery")
	}
	// A different head goes out at once — that is a new block everything now waits for.
	if !b.broadcast(c, t0.Add(headBroadcastEvery+time.Second)) {
		t.Fatal("a new head was held back by the pause of the previous one")
	}
	if got := b.waiting(); got != 2 {
		t.Fatalf("in flight %d, expected 2", got)
	}
	if sent, _, _, _ := b.counters(); sent != 3 {
		t.Fatalf("sent %d, expected 3 (the held-back rounds must not count)", sent)
	}
}

// A message handler only wakes the driver. The wake must never block, however many peers relay
// the same announcement while a round runs, and a Node built by hand (no channel) must not hang.
func TestWakeBodySyncNeverBlocks(t *testing.T) {
	bare := &Node{}
	bare.wakeBodySync() // nil channel: falls to default

	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()
	done := make(chan struct{})
	go func() {
		for i := 0; i < 1000; i++ {
			node.wakeBodySync()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("wakeBodySync blocked")
	}
	if got := len(node.bodyWake); got != 1 {
		t.Fatalf("pending wakes %d, expected 1 (they collapse into one round)", got)
	}
}

// One peer that does not read must not hold up the driver. Sends wait for the write deadline
// (30 s) under the connection's lock; done in a loop, one such peer stopped the body sync — and
// with it every body from every healthy peer — on mainnet launch day.
func TestStuckPeerDoesNotBlockTheBodyDriver(t *testing.T) {
	src := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer src.Close()
	if err := src.MineBlocks(3); err != nil {
		t.Fatal(err)
	}
	var headers []*chain.Header
	tip, _, _ := src.chain.Tip()
	for h := tip; h != nil && h.Height > 0; {
		headers = append(headers, h)
		h, _ = src.chain.HeaderByID(h.PrevBlock)
	}
	slices.Reverse(headers)

	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()
	peer := p2p.NewPeer(p2p.Address{IP: net.ParseIP("203.0.113.9"), Port: 1}, p2p.PeerInbound)
	if _, err := node.acceptHeaders(peer, headers); err != nil {
		t.Fatal(err)
	}

	// net.Pipe has no buffer: nobody reads the far end, so every write waits for its deadline.
	var ends []net.Conn
	for i := 0; i < 3; i++ {
		near, far := net.Pipe()
		ends = append(ends, near, far)
		addr := p2p.Address{IP: net.ParseIP("203.0.113.9"), Port: uint16(100 + i)}
		node.addConn(addr, p2p.NewConn(near, chain.RegTest.Magic), nil)
	}
	defer func() {
		for _, c := range ends {
			_ = c.Close()
		}
	}()

	done := make(chan struct{})
	go func() {
		node.SyncBodiesOnce(time.Now())
		node.announce([]p2p.InvItem{{Type: p2p.InvBlock, ID: headers[0].ID()}}, "")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the body driver waited on a peer that does not read")
	}
	if got := node.bodies.waiting(); got != len(headers) {
		t.Fatalf("in flight %d, expected %d", got, len(headers))
	}
}

// The body timings only work in one order: a retry (and the broadcast of the lowest missing body)
// comes before the warning, the warning before the park, and the park leaves room for two retries.
// With the warning at or above the park it would never be written; with the timeout at half the
// park or more a lost body would get one retry at most.
func TestBodyTimingsKeepTheirOrder(t *testing.T) {
	switch {
	case headBroadcastEvery >= bodyRequestTimeout:
		t.Errorf("headBroadcastEvery %v is not below bodyRequestTimeout %v", headBroadcastEvery, bodyRequestTimeout)
	case bodyRequestTimeout >= bodyStallWarn:
		t.Errorf("bodyRequestTimeout %v is not below bodyStallWarn %v", bodyRequestTimeout, bodyStallWarn)
	case bodyStallWarn >= bodyParkAfter:
		t.Errorf("bodyStallWarn %v is not below bodyParkAfter %v", bodyStallWarn, bodyParkAfter)
	case 2*bodyRequestTimeout >= bodyParkAfter:
		t.Errorf("bodyParkAfter %v leaves no room for two retries of %v", bodyParkAfter, bodyRequestTimeout)
	case parkedAskInterval < bodyRequestTimeout:
		t.Errorf("parkedAskInterval %v asks for parked bodies more often than for missing ones (%v)",
			parkedAskInterval, bodyRequestTimeout)
	}
}

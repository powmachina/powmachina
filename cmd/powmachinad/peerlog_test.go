package main

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/p2p"
)

// logBuffer collects the log of a test; the node writes from several goroutines.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *logBuffer) has(s string) func() bool {
	return func() bool { return strings.Contains(l.String(), s) }
}

// captureLog redirects the log into a buffer until the test ends.
func captureLog(t *testing.T) *logBuffer {
	t.Helper()
	buf := &logBuffer{}
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return buf
}

// A peer that goes away leaves a line with the kind of connection, the reason and how many are
// left — and the last one leaving is said out loud.
func TestDisconnectIsLogged(t *testing.T) {
	server, addr, cleanup := listeningNode(t)
	defer cleanup()
	client := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer client.Close()
	client.addrs.Add(addr, addr.IP)
	if err := client.FillOutboundOnce(p2p.PeerOutboundFull); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { p, _, _ := server.SyncState(); return p == 1 }, "the server did not file the peer")

	buf := captureLog(t)
	// The server hangs up: its side closed the connection, the client's saw it closed.
	server.mu.Lock()
	for _, c := range server.conns {
		c.Close()
	}
	server.mu.Unlock()
	waitFor(t, 2*time.Second, buf.has("disconnected (outbound, the peer closed the connection, connected for"),
		"the client did not log the lost connection: "+buf.String())
	waitFor(t, 2*time.Second, buf.has("disconnected (inbound, closed by this node, connected for"),
		"the server did not log the connection it closed: "+buf.String())
	waitFor(t, 2*time.Second, buf.has("0 peers left)"), "the line does not count the peers left: "+buf.String())
	waitFor(t, 2*time.Second, buf.has("the last peer is gone"), "the last peer went without a word: "+buf.String())
}

// A handler that was writing when the connection went away fails on the socket, and that error is
// not the reason the connection ended: the line said "write tcp …: use of closed network
// connection" for a connection this node had closed itself, one time in six.
func TestASocketErrorOfAHandlerIsNotTheReason(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	_, werr := c.Write([]byte{1})
	if werr == nil {
		t.Fatal("a write to a closed connection did not fail")
	}
	if got := handlerReason(werr); got != "closed by this node" {
		t.Fatalf("a write to a connection this node closed: %q", got)
	}
	for _, errno := range []syscall.Errno{syscall.ECONNRESET, syscall.EPIPE} {
		for _, op := range []string{"read", "write"} {
			err := &net.OpError{Op: op, Net: "tcp", Err: os.NewSyscallError(op, errno)}
			if got := handlerReason(err); got != "the peer closed the connection" {
				t.Fatalf("a handler's %v: %q", err, got)
			}
			if got := disconnectReason(err); got != "the peer closed the connection" {
				t.Fatalf("the reading's %v: %q", err, got)
			}
		}
	}
	// Anything else a handler says is the reason, as it was.
	if got := handlerReason(errors.New("ping has 1 B, expected 8")); got != "ping has 1 B, expected 8" {
		t.Fatalf("a handler's own error: %q", got)
	}
}

// A ban leaves a line with its length and the reason, and the handler error is the reason the
// connection is said to have ended for.
func TestBanIsLogged(t *testing.T) {
	server, addr, cleanup := listeningNode(t)
	defer cleanup()
	conn, err := p2p.Dial(addr.String(), chain.RegTest.Magic)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	v := &p2p.VersionMsg{Protocol: p2p.ProtocolVersion, Timestamp: time.Now().Unix(), Nonce: 42,
		UserAgent: "/test/", Relay: true}
	if _, err := conn.Handshake(v, 42, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { p, _, _ := server.SyncState(); return p == 1 }, "the server did not file the peer")

	buf := captureLog(t)
	// Ten pings of the wrong size: ten malformed messages are a ban.
	for i := 0; i < p2p.BanThreshold/p2p.MisbehaviorBadMessage; i++ {
		if err := conn.Send(&p2p.Message{Command: p2p.CmdPing, Payload: []byte{1}}); err != nil {
			break // the server hung up on the first one, the rest is not needed
		}
	}
	waitFor(t, 2*time.Second, buf.has("disconnected (inbound, ping has 1 B, expected"),
		"the handler error is not the reason of the disconnect: "+buf.String())

	// The first bad ping ends the connection, so the score is filled up by hand the way the
	// handlers do it.
	peer := p2p.NewPeer(p2p.Address{IP: net.ParseIP("203.0.113.7"), Port: 7696}, p2p.PeerInbound)
	if !server.peers.Charge(peer, p2p.BanThreshold, "an invalid header at height 7") {
		t.Fatal("the charge did not cross the threshold")
	}
	if want := "peer 203.0.113.7 banned for 24h0m0s: an invalid header at height 7"; !buf.has(want)() {
		t.Fatalf("no line %q in: %s", want, buf.String())
	}
}

// The lines about peers are rate-limited, and the next one says how many were left out.
func TestPeerLogIsRateLimited(t *testing.T) {
	buf := captureLog(t)
	now := time.Now()
	l := newLimitedLog(now)
	for i := 0; i < 25; i++ {
		l.Printf(now, "line %d", i)
	}
	if got := strings.Count(buf.String(), "line "); got != 20 {
		t.Fatalf("%d lines in a burst, want 20", got)
	}
	l.Printf(now.Add(time.Second), "after the pause")
	if !buf.has("after the pause (5 lines about peers left out since the last one)")() {
		t.Fatalf("the lines left out are not counted: %s", buf.String())
	}
}

// A node with nothing to dial says so: every peer it knows banned used to be a loop that failed
// every 10 s without a line.
func TestNoOutboundPeerIsLogged(t *testing.T) {
	params := chain.TestNet
	params.DNSSeeds, params.FixedSeeds = nil, nil
	node := NewNode(params, chain.TestnetGenesis(), mh.TestProfile)
	defer node.Close()
	node.AllowPrivateNet()
	for i := 11; i <= 13; i++ {
		a := p2p.Address{IP: net.IPv4(10, 111, 111, byte(i)), Port: 17696, LastSeen: time.Now()}
		node.addrs.Add(a, a.IP)
		node.peers.Ban(a)
	}

	buf := captureLog(t)
	now := time.Now()
	node.noteDial(node.FillOutboundOnce(p2p.PeerOutboundFull))
	node.reportDials(now)
	node.reportDials(now.Add(30 * time.Second))
	if buf.has("no outbound peer")() {
		t.Fatalf("the line came before a minute was over: %s", buf.String())
	}
	node.reportDials(now.Add(61 * time.Second))
	want := "no outbound peer for 1m1s: 3 addresses known, 0 manual peers, 3 bans; 0 dials failed, the last error: " +
		p2p.ErrNoCandidate.Error()
	if !buf.has(want)() {
		t.Fatalf("no line %q in: %s", want, buf.String())
	}
	node.reportDials(now.Add(90 * time.Second))
	if got := strings.Count(buf.String(), "no outbound peer"); got != 1 {
		t.Fatalf("%d lines within a minute, want 1", got)
	}
	node.noteDial(fmt.Errorf("10.1.2.11: %w", errors.New("connection refused")))
	node.reportDials(now.Add(122 * time.Second))
	if !buf.has("no outbound peer for 2m2s")() || !buf.has("1 dials failed, the last error: 10.1.2.11: connection refused")() {
		t.Fatalf("the second line is missing or wrong: %s", buf.String())
	}

	// After the first ten minutes the line comes once in ten.
	for at := 3 * time.Minute; at <= 40*time.Minute; at += 10 * time.Second {
		node.reportDials(now.Add(at))
	}
	if got := strings.Count(buf.String(), "no outbound peer"); got < 11 || got > 14 {
		t.Fatalf("%d lines in forty minutes, want one a minute for ten and one in ten after", got)
	}
}

// With outbound peers a failed dial is everyday business: one line per ten minutes, with the count.
func TestFailedDialsAreSummed(t *testing.T) {
	_, addr, cleanup := listeningNode(t)
	defer cleanup()
	client := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer client.Close()
	client.addrs.Add(addr, addr.IP)
	if err := client.FillOutboundOnce(p2p.PeerOutboundFull); err != nil {
		t.Fatal(err)
	}

	buf := captureLog(t)
	now := time.Now()
	client.reportDials(now)
	for i := 0; i < 3; i++ {
		client.noteDial(errors.New("198.51.100.1: i/o timeout"))
		client.noteDial(p2p.ErrNoCandidate) // not a failed dial
	}
	client.reportDials(now.Add(5 * time.Minute))
	if buf.has("dials failed")() {
		t.Fatalf("the line came before ten minutes were over: %s", buf.String())
	}
	client.reportDials(now.Add(dialLogEvery))
	if want := "3 outbound dials failed in the last 10m0s, the last one: 198.51.100.1: i/o timeout (1 outbound peers)"; !buf.has(want)() {
		t.Fatalf("no line %q in: %s", want, buf.String())
	}
}

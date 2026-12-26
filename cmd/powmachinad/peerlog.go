package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"syscall"
	"time"

	"powmachina/internal/p2p"
)

// What the log says about connections that end.
//
// A node used to lose a peer, ban one, or fail every dial without a line: an operator looking at
// a node that had stopped following the network saw a quiet log and a healthy status. Each of
// those now leaves a line with the reason, rate-limited, because all of them can be provoked
// from the outside.

// limitedLog writes a burst of lines and one a second after that, and says how many it left out.
type limitedLog struct {
	mu      sync.Mutex
	bucket  *p2p.TokenBucket
	skipped int
}

func newLimitedLog(now time.Time) *limitedLog {
	return &limitedLog{bucket: p2p.NewTokenBucket(1, 20, now)}
}

func (l *limitedLog) Printf(now time.Time, format string, args ...any) {
	l.mu.Lock()
	if !l.bucket.Take(1, now) {
		l.skipped++
		l.mu.Unlock()
		return
	}
	skipped := l.skipped
	l.skipped = 0
	l.mu.Unlock()
	line := fmt.Sprintf(format, args...)
	if skipped > 0 {
		line += fmt.Sprintf(" (%d lines about peers left out since the last one)", skipped)
	}
	log.Print(line)
}

// disconnectReason puts the error a read ended on into words.
func disconnectReason(err error) string {
	var ne net.Error
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		// A reset is the same event seen a moment later: the peer closed while something of
		// ours was still on its way to it.
		return "the peer closed the connection"
	case errors.Is(err, net.ErrClosed):
		return "closed by this node"
	case errors.As(err, &ne) && ne.Timeout():
		return fmt.Sprintf("nothing received for %s", p2p.ReadTimeout)
	default:
		return err.Error()
	}
}

// handlerReason is the reason a connection ended on a handler's error. A handler that answers
// writes to the socket, and when the socket went away under it — closed by this node or by the
// peer — its error is only how the handler found out: the reason is that the connection was
// closed, the same one the reading would have given.
func handlerReason(err error) string {
	if errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return disconnectReason(err)
	}
	return err.Error()
}

// logDisconnect says that a peer is gone and why. Called once the peer has left its slot.
func (n *Node) logDisconnect(peer *p2p.Peer, why string) {
	select {
	case <-n.closing:
		return // the node hangs up on everybody, there is nothing to tell
	default:
	}
	now := time.Now()
	left, _ := n.peers.PeerHeights()
	n.peerLog.Printf(now, "peer %v disconnected (%s, %s, connected for %s, %d peers left)",
		peer.Addr.IP, peer.Kind, why, now.Sub(peer.Connected).Round(time.Second), left)
	if left > 0 {
		return
	}
	n.mu.Lock()
	ok := n.aloneLog.Take(1, now)
	n.mu.Unlock()
	if ok {
		log.Printf("⚠ the last peer is gone — the node hears nothing of the network until one connects")
	}
}

// logBan says that a peer lost its slot for misbehaving (Manager.Banned).
func (n *Node) logBan(addr p2p.Address, why string, banned bool) {
	if why == "" {
		why = "misbehaviour"
	}
	if !banned {
		n.peerLog.Printf(time.Now(), "manual peer %v disconnected, not banned: %s", addr.IP, why)
		return
	}
	n.peerLog.Printf(time.Now(), "peer %v banned for %s: %s", addr.IP, n.peers.BanDuration(), why)
}

// dialReport is what the outbound loop remembers between two lines about dials that failed.
type dialReport struct {
	// failed counts the dials that failed since the last line, lastErr is the last of them.
	failed  int
	lastErr error
	// noCandidate is the last refusal to name an address to dial at all.
	noCandidate error
	// emptySince is since when the node has no outbound connection, zero while it has one.
	emptySince time.Time
	lastLine   time.Time
}

const (
	// dialLogEvery is how often failed dials are reported while the node has outbound peers:
	// most addresses in an addrman are dead and a failed dial is everyday business.
	dialLogEvery = 10 * time.Minute
	// noOutboundLogEvery is how often a node with no outbound connection at all says so, for
	// the first noOutboundLoud of it; after that it is dialLogEvery as well. A node that only
	// ever takes connections is told often enough.
	noOutboundLogEvery = time.Minute
	noOutboundLoud     = 10 * time.Minute
)

// noteDial records the outcome of one attempt to fill an outbound slot.
func (n *Node) noteDial(err error) {
	switch {
	case err == nil, errors.Is(err, errNodeClosing):
	case errors.Is(err, p2p.ErrNoCandidate), errors.Is(err, p2p.ErrNoAddresses):
		n.dials.noCandidate = err
	default:
		n.dials.failed++
		n.dials.lastErr = err
	}
}

// reportDials writes the line about failed dials when one is due. A node with no outbound
// connection says so every minute at first, with what it has to choose from: every known peer banned, or
// banning us, used to be a loop that failed every 10 s in silence.
func (n *Node) reportDials(now time.Time) {
	d := &n.dials
	if d.lastLine.IsZero() {
		d.lastLine = now
	}
	outbound := n.peers.Outbound()
	if outbound > 0 {
		d.emptySince = time.Time{}
		if d.failed == 0 || now.Sub(d.lastLine) < dialLogEvery {
			return
		}
		log.Printf("%d outbound dials failed in the last %s, the last one: %v (%d outbound peers)",
			d.failed, now.Sub(d.lastLine).Round(time.Second), d.lastErr, outbound)
		d.failed, d.lastErr, d.noCandidate, d.lastLine = 0, nil, nil, now
		return
	}
	if d.emptySince.IsZero() {
		d.emptySince = now
	}
	every := noOutboundLogEvery
	if now.Sub(d.emptySince) > noOutboundLoud+noOutboundLogEvery {
		every = dialLogEvery
	}
	if now.Sub(d.emptySince) < noOutboundLogEvery || (d.lastLine.After(d.emptySince) && now.Sub(d.lastLine) < every) {
		return
	}
	last := d.lastErr
	if last == nil {
		last = d.noCandidate
	}
	fresh, tried := n.addrs.Size()
	log.Printf("⚠ no outbound peer for %s: %d addresses known, %d manual peers, %d bans; %d dials failed, the last error: %v",
		now.Sub(d.emptySince).Round(time.Second), fresh+tried, len(n.manualPeers), len(n.peers.ActiveBans()), d.failed, last)
	d.failed, d.lastErr, d.noCandidate, d.lastLine = 0, nil, nil, now
}

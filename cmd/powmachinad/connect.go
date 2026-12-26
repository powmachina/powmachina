package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"powmachina/internal/p2p"
)

// Keeping connections up.
//
// Several loops, each solving a different thing:
//
//	outbound — fills the missing outbound connections, always into a different network group
//	manual   — keeps the -addnode peers connected, whatever the slots and groups say
//	feeler   — tries one unverified address every two minutes and hangs up
//	anchors  — after a restart, connects first to the peers that proved themselves
//	ping     — keeps idle connections alive and hangs up on those that do not answer
//	stall    — says so when the tip has not moved for too long (stall.go)
//	bodies   — pulls block bodies according to the header manifest (bodysync.go)
//
// The feeler is a defence against an eclipse attack: an attacker floods the addrman with
// addresses that lead nowhere, and the normal selection would offer them forever. The feeler
// tries them, moves the working ones to the verified table and sorts the rest, so the table
// stays usable even after a restart (SECURITY.md §4).

// connectTo opens a connection, finishes the handshake and files the peer into a slot.
func (n *Node) connectTo(addr p2p.Address, kind p2p.PeerKind) (*p2p.Conn, *p2p.Peer, error) {
	conn, peer, err := n.handshakeWith(addr, kind)
	if err != nil {
		return nil, nil, err
	}
	if err := n.admitPeer(peer); err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, peer, nil
}

// handshakeWith opens a connection and finishes the handshake. The peer is in no slot yet:
// whoever needs to see what the other side is before making room for it (swapForFullDag)
// stops here and files it with admitPeer.
func (n *Node) handshakeWith(addr p2p.Address, kind p2p.PeerKind) (*p2p.Conn, *p2p.Peer, error) {
	// addr.String() is net.JoinHostPort: an IPv6 address goes in brackets, which the bare
	// "%s:%d" left out, so no IPv6 peer could be dialed.
	conn, err := p2p.Dial(addr.String(), n.params.Magic)
	if err != nil {
		n.addrs.Attempt(addr)
		return nil, nil, err
	}
	remote, err := conn.Handshake(n.version(), n.nonce, true)
	if err != nil {
		conn.Close()
		n.markSelfOrAttempt(addr, err)
		return nil, nil, err
	}
	peer := p2p.NewPeer(addr, kind)
	if err := peer.CompleteHandshake(remote, n.nonce); err != nil {
		conn.Close()
		n.markSelfOrAttempt(addr, err)
		return nil, nil, err
	}
	n.notePeerClock(remote)
	return conn, peer, nil
}

// admitPeer files a peer whose handshake is finished into a slot of its kind.
func (n *Node) admitPeer(peer *p2p.Peer) error {
	if _, err := n.peers.Add(peer); err != nil {
		return err
	}
	n.noteVerified(peer)
	return nil
}

// noteVerified records in the addrman that a connection to the peer went all the way through
// — the address is verified, with the services the peer has now, not those somebody said it
// had. A manual peer stays out of the addrman: it may be private, and nothing private may
// spread from there.
func (n *Node) noteVerified(peer *p2p.Peer) {
	if peer.Kind == p2p.PeerManual {
		return
	}
	addr := peer.Addr
	addr.Services = peer.Version.Services
	n.addrs.Good(addr)
}

// markSelfOrAttempt records a failed attempt — and when the node connected to itself, it
// remembers that the address is its own.
//
// A node behind NAT does not know its public address, so this is the only way to find out (the
// nonce in the handshake). Without it a node that is a DNS seed itself keeps calling itself.
func (n *Node) markSelfOrAttempt(addr p2p.Address, err error) {
	if errors.Is(err, p2p.ErrSelfConnection) {
		if !n.addrs.IsLocal(addr) {
			log.Printf("address %v is our own — dropped from the addrman", addr.IP)
		}
		n.addrs.MarkLocal(addr)
		return
	}
	n.addrs.Attempt(addr)
}

// FeelerOnce tries one unverified address and hangs up right away.
//
// It does not block a slot: a feeler connection does not count towards the slots and is closed
// right after the handshake.
func (n *Node) FeelerOnce() error {
	addr, err := n.addrs.SelectNew()
	if err != nil {
		return err
	}
	if n.peers.IsBanned(addr) {
		return nil
	}
	conn, peer, err := n.connectTo(addr, p2p.PeerFeeler)
	if err != nil {
		return err
	}
	// The address is verified (connectTo called Good) — we do not need the connection any more.
	n.peers.Remove(peer.Addr)
	conn.Close()
	return nil
}

// outboundCandidate picks the address for a new outbound connection. A full connection of a node
// that holds the full DAG goes to a peer like it first, while it has fewer than fullDagPeers;
// `forServices` says the address was picked that way.
//
// Not twice in a row when the first dial failed. The pick prefers a claimed service to any other
// address, and most claims are hearsay: with enough of them leading nowhere every dial would go
// to one and the slots would stay empty. After a failed dial of that kind the next pick is the
// ordinary one, so at least every other dial is.
func (n *Node) outboundCandidate(kind p2p.PeerKind) (addr p2p.Address, forServices bool, err error) {
	if kind == p2p.PeerOutboundFull && n.epochs.isFull() &&
		n.peers.CountServices(p2p.PeerOutboundFull, p2p.ServiceFullDag) < fullDagPeers &&
		!n.fullDagDialFailed.Swap(false) {
		if addr, err := n.peers.SelectOutboundServices(kind, p2p.ServiceFullDag); err == nil {
			return addr, true, nil
		}
	}
	addr, err = n.peers.SelectOutboundCandidate(kind)
	return addr, false, err
}

// MaintainOutbound fills the missing outbound connections.
//
// Both kinds of slot are maintained **independently**. If block-relay slots were only filled
// once the full ones were, they would never come about on a small network — and those are
// exactly where the anchor peers that protect the node across a restart come from.
func (n *Node) MaintainOutbound() {
	n.keepManualPeers(time.Now())
	cfg := p2p.DefaultManagerConfig()
	if n.peers.Count(p2p.PeerOutboundFull) < cfg.MaxOutboundFull {
		n.noteDial(n.FillOutboundOnce(p2p.PeerOutboundFull))
	} else {
		n.swapForFullDag()
	}
	if n.peers.Count(p2p.PeerOutboundBlock)+n.peers.Count(p2p.PeerAnchor) < cfg.MaxOutboundBlock {
		n.noteDial(n.FillOutboundOnce(p2p.PeerOutboundBlock))
	}
	n.reportDials(time.Now())
}

// FillOutboundOnce fills one missing outbound connection of the given kind.
func (n *Node) FillOutboundOnce(kind p2p.PeerKind) error {
	addr, forServices, err := n.outboundCandidate(kind)
	if err != nil {
		return err
	}
	if err := n.connectOutbound(addr, kind); err != nil {
		if forServices {
			n.fullDagDialFailed.Store(true)
		}
		return fmt.Errorf("%v: %w", addr.IP, err)
	}
	return nil
}

// manualPeer is one -addnode peer and when it is to be dialled next.
type manualPeer struct {
	addr p2p.Address
	// next is the earliest time of the next dial, wait the pause that led to it.
	next time.Time
	wait time.Duration
	// up is when the last dial succeeded; cleared once the connection is seen gone and the
	// pause has been set by how long it lasted.
	up time.Time
}

const (
	// manualRetryMax is the longest pause between two dials of a manual peer.
	manualRetryMax = 5 * time.Minute
	// manualSettled is how long a connection to a manual peer has to last for the next dial to
	// start without a pause again. A peer that hangs up right after the handshake is not up.
	manualSettled = time.Minute
)

// keepManualPeers reconnects the -addnode peers (Bootstrap). Nothing else dials them: they are
// not in the addrman, they do not take one of the outbound slots and the rule of one connection
// per network group does not apply to them — the operator named them, and a node whose only
// way to the network they are must not lose them to a random pick.
//
// A peer that does not answer is dialled with a growing pause, up to manualRetryMax.
func (n *Node) keepManualPeers(now time.Time) {
	for _, p := range n.manualPeers {
		n.mu.Lock()
		_, connected := n.conns[p.addr.String()]
		n.mu.Unlock()
		if connected {
			continue
		}
		if !p.up.IsZero() {
			if now.Sub(p.up) >= manualSettled {
				p.wait, p.next = 0, time.Time{}
			}
			p.up = time.Time{}
		}
		if now.Before(p.next) {
			continue
		}
		p.wait *= 2
		if p.wait < p2p.OutboundInterval {
			p.wait = p2p.OutboundInterval
		}
		if p.wait > manualRetryMax {
			p.wait = manualRetryMax
		}
		p.next = now.Add(p.wait)
		switch err := n.connectOutbound(p.addr, p2p.PeerManual); {
		case err == nil:
			p.up = now
		case errors.Is(err, errNodeClosing):
			return
		default:
			log.Printf("manual peer %s unreachable: %v — the next attempt in %s", p.addr, err, p.wait)
		}
	}
}

// connectOutbound connects to one address and serves the connection until it ends.
func (n *Node) connectOutbound(addr p2p.Address, kind p2p.PeerKind) error {
	conn, peer, err := n.connectTo(addr, kind)
	if err != nil {
		return err
	}
	return n.serveOutbound(addr, conn, peer, kind)
}

// serveOutbound takes over a connection whose peer is in its slot: it greets the peer and
// reads from it until the connection ends.
func (n *Node) serveOutbound(addr p2p.Address, conn *p2p.Conn, peer *p2p.Peer, kind p2p.PeerKind) error {
	n.addConn(addr, conn, peer)
	if !n.addLive(conn) {
		n.removeConn(addr)
		n.peers.Remove(addr)
		conn.Close()
		return errNodeClosing
	}
	log.Printf("outbound connection to %v (%s)", addr.IP, kind)

	// Which chain we stand on goes first, before anything the peer could act on (genesis_peers.go).
	n.sendGenesis(conn)
	// We ask for headers right away — otherwise the node would hang connected and learn nothing.
	if err := n.RequestHeaders(conn); err != nil {
		log.Printf("the headers request failed: %v", err)
	}
	if kind == p2p.PeerOutboundFull || kind == p2p.PeerManual {
		n.greetAddrs(conn)
	}

	if !n.goTracked(func() {
		var why string
		defer func() {
			n.removeConn(addr)
			n.removeLive(conn)
			n.peers.Remove(addr)
			conn.Close()
			n.logDisconnect(peer, why)
		}()
		why = n.readLoop(conn, peer, p2p.OutboundPeerLimits())
	}) {
		n.removeConn(addr)
		n.peers.Remove(addr)
		conn.Close()
		return errNodeClosing
	}
	return nil
}

// PingPeers sends a ping on every connection and hangs up on those that did not answer the
// previous one.
//
// Without it every connection dies on the read deadline (ReadTimeout, 90 s). With a block
// every 30 s a connection is idle most of the time, so this is not the state of an empty network
// but of normal operation: the network falls apart into individual machines and the log only
// shows nodes reconnecting forever. The node could answer a ping from the start, sending one
// it could not.
func (n *Node) PingPeers(now time.Time) {
	n.mu.Lock()
	conns := make([]*p2p.Conn, 0, len(n.conns))
	for _, c := range n.conns {
		conns = append(conns, c)
	}
	n.mu.Unlock()

	for _, c := range conns {
		if c.PingOverdue(now) {
			log.Printf("peer %v did not answer the ping, hanging up", c.RemoteAddress().IP)
			c.Close() // the read loop ends on an error and cleans up both the peer and the connection
			continue
		}
		msg, err := c.PingMessage(now)
		if err != nil {
			c.Close()
			continue
		}
		if msg == nil {
			continue // the previous ping is still being waited for, the deadline runs from it
		}
		// The write has a 30 s deadline and holds the connection lock. If pings were sent one
		// at a time, one stuck peer would delay the healthy ones past ReadTimeout and the other
		// side would disconnect them.
		go func(c *p2p.Conn) {
			if err := c.Send(msg); err != nil {
				c.ForgetPing()
				c.Close()
			}
		}(c)
	}
}

// StartNetwork starts the maintenance loops. They run until `stop` is closed.
func (n *Node) StartNetwork(stop <-chan struct{}) {
	n.startLoop(stop, p2p.OutboundInterval, n.MaintainOutbound)
	n.startLoop(stop, p2p.FeelerInterval, func() { _ = n.FeelerOnce() })
	n.startLoop(stop, p2p.PingInterval, func() { n.PingPeers(time.Now()) })
	n.startLoop(stop, stallCheckEvery, func() { n.warnStalled(time.Now()) })
	n.goTracked(func() { n.bodyLoop(stop) })
	n.startLoop(stop, poolExpireInterval, func() { n.expirePools(time.Now()) })
	go n.writeBanListLoop(stop)
}

// startLoop starts a maintenance loop and registers it so `Close` can wait for it.
func (n *Node) startLoop(stop <-chan struct{}, every time.Duration, fn func()) {
	n.goTracked(func() { n.loop(stop, every, fn) })
}

// loop runs `fn` every `every` until `stop` is closed **or until the node is closing**.
//
// The latter matters more than it seems: `Close()` closes storage, and if a driver tick is
// running at that moment, Pebble panics on "pebble: closed". That is why the node has a
// channel of its own which Close closes, and Close waits for the loops to finish.
func (n *Node) loop(stop <-chan struct{}, every time.Duration, fn func()) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-n.closing:
			return
		case <-t.C:
			fn()
		}
	}
}

// bodyLoop runs the body driver every bodySyncInterval and whenever a message handler wakes
// it (wakeBodySync). It is the only place the driver runs in a live node: the handlers used to
// call it inline, so every peer relaying an announcement ran one more round on its own read
// loop, and all of them queued on the same slow connection.
func (n *Node) bodyLoop(stop <-chan struct{}) {
	t := time.NewTicker(bodySyncInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-n.closing:
			return
		case <-t.C:
		case <-n.bodyWake:
		}
		// select picks at random among ready cases, so a wake can win over a closing node.
		// A round after Close would read closed storage (see loop).
		select {
		case <-stop:
			return
		case <-n.closing:
			return
		default:
		}
		n.SyncBodiesOnce(time.Now())
	}
}

// Anchor peers: which connections the node makes first after a restart.
//
// It is a defence against an eclipse attack at the most vulnerable moment. Whoever floods the
// addrman with their own addresses waits for a restart — and if the node started from scratch,
// they would take every slot. With anchors the node first returns to the peers that already
// proved themselves.

// SaveAnchors stores the current block-relay peers.
func (n *Node) SaveAnchors(path string) error {
	if path == "" {
		return nil
	}
	anchors := n.peers.Anchors(2)
	var sb strings.Builder
	sb.WriteString("# PowMachina anchor peers — the node connects to these first after a restart\n")
	for _, a := range anchors {
		sb.WriteString(fmt.Sprintf("%s:%d\n", a.IP, a.Port))
	}
	return os.WriteFile(path, []byte(sb.String()), 0o600)
}

// ConnectAnchors connects to the stored anchor peers. A missing file is not an error — on the
// first run there are none yet.
func (n *Node) ConnectAnchors(path string) {
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		host, portStr, err := net.SplitHostPort(line)
		if err != nil {
			continue
		}
		port, err := strconv.ParseUint(portStr, 10, 16)
		if err != nil {
			continue
		}
		addr := p2p.Address{IP: net.ParseIP(host), Port: uint16(port), LastSeen: time.Now()}
		if addr.IP == nil {
			continue
		}
		switch err := n.connectOutbound(addr, p2p.PeerAnchor); {
		case errors.Is(err, errNodeClosing):
			return
		case err != nil:
			log.Printf("anchor %s unreachable: %v", line, err)
		default:
			log.Printf("connection to anchor peer %s restored", line)
		}
	}
}

// Bootstrap takes the manually given addresses and fills the addrman from the network's seeds.
//
// The manual ones do not go to the addrman. There they would be a few entries among everything
// gossip brings, picked at random or not at all — and on a closed network, where every node is
// in one /16, all but one would be refused for sharing a group. They are kept connected on
// their own instead (keepManualPeers): whoever entered them knows who they trust.
func (n *Node) Bootstrap(ctx context.Context, manual []string) {
	for _, hostport := range manual {
		host, portStr, err := net.SplitHostPort(strings.TrimSpace(hostport))
		if err != nil {
			log.Printf("invalid peer address %q", hostport)
			continue
		}
		port, err := strconv.ParseUint(portStr, 10, 16)
		if err != nil {
			log.Printf("invalid port in %q", hostport)
			continue
		}
		ips, err := net.LookupIP(host)
		if err != nil || len(ips) == 0 {
			log.Printf("the address %q could not be resolved: %v", hostport, err)
			continue
		}
		for _, ip := range ips {
			addr := p2p.Address{IP: ip, Port: uint16(port), LastSeen: time.Now()}
			if port == 0 || ip.IsUnspecified() || ip.IsMulticast() {
				log.Printf("invalid peer address %q", hostport)
				continue
			}
			n.manualPeers = append(n.manualPeers, &manualPeer{addr: addr})
			log.Printf("peer %s added, kept connected as a manual peer", hostport)
		}
	}
	manualAddrs := make([]p2p.Address, 0, len(n.manualPeers))
	for _, p := range n.manualPeers {
		manualAddrs = append(manualAddrs, p.addr)
	}
	n.peers.SetManual(manualAddrs)

	if len(n.params.DNSSeeds) == 0 && len(n.params.FixedSeeds) == 0 {
		return // the network has no seeds (regtest) — the node relies on -connect or -addnode
	}
	added, err := p2p.Bootstrap(ctx, n.addrs, n.params.DNSSeeds, n.params.FixedSeeds,
		p2p.SystemResolver, n.params.P2PPort)
	switch {
	case err != nil:
		log.Printf("no addresses could be obtained from the seeds: %v", err)
	case added > 0:
		log.Printf("%d addresses obtained from the seeds", added)
	}
}

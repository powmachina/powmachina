package p2p

import (
	"errors"
	"slices"
	"sync"
	"time"
)

// Manager holds the connection slots and decides who to connect to.
//
// The whole point is spread: outbound connections have to lead into **different network groups**.
// Eight connections into one network are, from an eclipse attack's point of view, one connection —
// and eclipsing an exchange's node is cheaper than a 51 % attack (SECURITY.md §4).

type ManagerConfig struct {
	// MaxOutboundFull is the number of full outbound connections (blocks, transactions, addresses).
	MaxOutboundFull int
	// MaxOutboundBlock is the number of blocks-only connections. They do not exchange addresses, so
	// an attacker cannot influence them through `addr` messages — that is precisely their purpose.
	MaxOutboundBlock int
	// MaxInbound is the cap on incoming connections.
	MaxInbound int
	// BanDuration is how long a ban lasts.
	BanDuration time.Duration
	// RequireDistinctGroups turns the spread off, for tests and regtest only. While it is on, a
	// private address from a group already in use is taken only when the addrman has none from
	// another group left to offer: a closed network inside one /16 (-allow-private) would
	// otherwise stop at one connection. Public addresses are never let off the rule.
	RequireDistinctGroups bool
}

func DefaultManagerConfig() ManagerConfig {
	return ManagerConfig{
		MaxOutboundFull:       8,
		MaxOutboundBlock:      2,
		MaxInbound:            192,
		BanDuration:           24 * time.Hour,
		RequireDistinctGroups: true,
	}
}

var (
	ErrSlotsFull   = errors.New("p2p: the slots are full")
	ErrPeerBanned  = errors.New("p2p: the peer is banned")
	ErrDuplicate   = errors.New("p2p: we are already connected to this peer")
	ErrNoCandidate = errors.New("p2p: there is no peer meeting the conditions")
)

type Manager struct {
	mu    sync.Mutex
	cfg   ManagerConfig
	addrs *AddrMan
	peers map[string]*Peer
	// bans are by machine (HostKey), not by `IP:port` — an incoming connection has a different
	// source port every time and a ban on `IP:port` would be bypassed by a new connection.
	bans *BanList
	// manual are the machines the operator named with -addnode. They are never banned: the
	// operator chose them, and a ban would only hide a problem for a day.
	manual map[string]bool
	nonce  uint64
	now    func() time.Time
	// OnBan is called after every ban (outside the lock) — the node writes the firewall file from it.
	OnBan func()
	// Drop is called for a peer that lost its slot, by a ban or to make room for another (outside
	// the lock) — the node closes its connection. Without it the peer would leave the count and
	// go on being served.
	Drop func(Address)
	// Banned is called after a peer lost its slot for misbehaving (outside the lock), with the
	// reason — the node logs it. `banned` is false for a manual peer, which is only disconnected.
	Banned func(addr Address, why string, banned bool)
}

func NewManager(cfg ManagerConfig, addrs *AddrMan, nonce uint64) *Manager {
	return &Manager{
		cfg:   cfg,
		addrs: addrs,
		peers: make(map[string]*Peer),
		bans:  NewBanList(MaxBans),
		nonce: nonce,
		now:   time.Now,
	}
}

// Nonce is this node's random number — it serves to detect a connection to ourselves.
func (m *Manager) Nonce() uint64 { return m.nonce }

// SelectOutbound picks an address for a new outbound connection.
//
// It skips addresses we are already connected to, banned ones, and — this is the important part —
// addresses from a group we already have an outbound connection in. Only when the addrman holds
// no usable address from any other group does it take a private address from a group in use
// (closedNet).
func (m *Manager) SelectOutbound(kind PeerKind) (Address, error) {
	if !kind.Outbound() {
		return Address{}, errors.New("p2p: SelectOutbound is for outbound connections only")
	}
	m.mu.Lock()
	used := m.spreadGroupsLocked()
	m.mu.Unlock()

	// Feeler connections deliberately go into already used groups too — they verify old addresses
	// and close right away, so they do not block a slot.
	checkGroup := m.cfg.RequireDistinctGroups && kind != PeerFeeler

	pick := func(relaxed bool) (Address, error) {
		for i := 0; i < 64; i++ {
			addr, err := m.addrs.Select(kind == PeerAnchor)
			if err != nil {
				return Address{}, err
			}
			m.mu.Lock()
			_, connected := m.peers[addr.key()]
			banned := m.isBannedLocked(addr)
			m.mu.Unlock()

			if connected || banned {
				continue
			}
			if checkGroup && used[string(addr.group(m.addrs.asn))] && !(relaxed && closedNet(addr)) {
				continue
			}
			return addr, nil
		}
		return Address{}, ErrNoCandidate
	}
	addr, err := pick(false)
	if errors.Is(err, ErrNoCandidate) && checkGroup && !m.otherGroupKnown(used) {
		return pick(true)
	}
	return addr, err
}

// closedNet says whether an address is one the internet does not route: only a closed deployment
// has those in its addrman at all, and there every node may well sit in the same /16. A flood of
// public addresses from one network still gets one slot.
func closedNet(a Address) bool {
	return a.Onion == "" && a.IP != nil && !Routable(a.IP)
}

// otherGroupKnown says whether the addrman holds an address we could dial in a group no outbound
// connection leads into yet. While it does, the spread is kept; a group is shared only when
// there is nothing else to spread over.
func (m *Manager) otherGroupKnown(used map[string]bool) bool {
	m.mu.Lock()
	connected := make(map[string]bool, len(m.peers))
	for k := range m.peers {
		connected[k] = true
	}
	now := m.now()
	m.mu.Unlock()
	return m.addrs.Any(func(a Address) bool {
		return !connected[a.key()] && !m.bans.Banned(HostKey(a), now) && !used[string(a.group(m.addrs.asn))]
	})
}

// SelectOutboundCandidate is a wrapper over SelectOutbound, so that code keeping the addrman and
// the manager apart can use it too.
func (m *Manager) SelectOutboundCandidate(kind PeerKind) (Address, error) {
	return m.SelectOutbound(kind)
}

// SelectOutboundServices is SelectOutbound limited to addresses seen with every service in `want`
// — a node holding the full DAG looks for others like it this way, because shares only travel
// between those. The spread over network groups holds here too.
func (m *Manager) SelectOutboundServices(kind PeerKind, want uint64) (Address, error) {
	if !kind.Outbound() {
		return Address{}, errors.New("p2p: SelectOutboundServices is for outbound connections only")
	}
	// A snapshot, so the filter runs under the addrman's lock without taking the manager's.
	m.mu.Lock()
	used := m.spreadGroupsLocked()
	connected := make(map[string]bool, len(m.peers))
	for k := range m.peers {
		connected[k] = true
	}
	now := m.now()
	m.mu.Unlock()
	checkGroup := m.cfg.RequireDistinctGroups && kind != PeerFeeler
	pick := func(relaxed bool) (Address, error) {
		return m.addrs.SelectServices(want, func(a Address) bool {
			return connected[a.key()] || m.bans.Banned(HostKey(a), now) ||
				(checkGroup && used[string(a.group(m.addrs.asn))] && !(relaxed && closedNet(a)))
		})
	}
	addr, err := pick(false)
	if err != nil && checkGroup && !m.otherGroupKnown(used) {
		return pick(true)
	}
	return addr, err
}

// CountServices is the number of connections of a kind whose peer gave every service in `want` in
// its handshake.
func (m *Manager) CountServices(kind PeerKind, want uint64) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, p := range m.peers {
		if p.Kind == kind && p.Version != nil && p.Version.Services&want == want {
			n++
		}
	}
	return n
}

// NewestWithout is the youngest connection of a kind whose peer lacks a service in `want` — the
// one to give up for a peer that has them. The youngest, because the old ones have proved
// themselves and an attacker's connections are the new ones.
func (m *Manager) NewestWithout(kind PeerKind, want uint64) *Peer {
	m.mu.Lock()
	defer m.mu.Unlock()
	var newest *Peer
	for _, p := range m.peers {
		if p.Kind != kind || p.Version == nil || p.Version.Services&want == want {
			continue
		}
		if newest == nil || p.Connected.After(newest.Connected) {
			newest = p
		}
	}
	return newest
}

func (m *Manager) outboundGroupsLocked() map[string]bool {
	used := make(map[string]bool)
	for _, p := range m.peers {
		if p.Kind.Outbound() && p.Kind != PeerFeeler {
			used[string(p.Addr.group(m.addrs.asn))] = true
		}
	}
	return used
}

// spreadGroupsLocked are the groups a new outbound connection has to avoid. A manual peer is
// not among them: the operator put it there, it says nothing about where the others should lead.
func (m *Manager) spreadGroupsLocked() map[string]bool {
	used := make(map[string]bool)
	for _, p := range m.peers {
		if p.Kind.Outbound() && p.Kind != PeerFeeler && p.Kind != PeerManual {
			used[string(p.Addr.group(m.addrs.asn))] = true
		}
	}
	return used
}

// SetManual names the machines of the -addnode peers. They get a slot of their own kind
// (PeerManual, outside the outbound caps) and are never banned.
func (m *Manager) SetManual(addrs []Address) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.manual = make(map[string]bool, len(addrs))
	for _, a := range addrs {
		m.manual[HostKey(a)] = true
	}
}

// SetMaxInbound changes the cap on incoming connections. Connections already open stay.
func (m *Manager) SetMaxInbound(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg.MaxInbound = n
}

// Add files a new connection into a slot. With full inbound slots it returns a peer to evict, or
// refuses the newcomer with ErrSlotsFull when an eviction would not improve the spread.
func (m *Manager) Add(p *Peer) (evict *Peer, err error) {
	evict, err = m.add(p)
	if evict != nil && m.Drop != nil {
		m.Drop(evict.Addr)
	}
	return evict, err
}

func (m *Manager) add(p *Peer) (evict *Peer, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, dup := m.peers[p.Addr.key()]; dup {
		return nil, ErrDuplicate
	}
	if m.isBannedLocked(p.Addr) {
		return nil, ErrPeerBanned
	}

	switch {
	case p.Kind == PeerOutboundFull:
		if m.countLocked(PeerOutboundFull) >= m.cfg.MaxOutboundFull {
			return nil, ErrSlotsFull
		}
	case p.Kind == PeerOutboundBlock || p.Kind == PeerAnchor:
		if m.countLocked(PeerOutboundBlock)+m.countLocked(PeerAnchor) >= m.cfg.MaxOutboundBlock {
			return nil, ErrSlotsFull
		}
	case p.Kind == PeerInbound:
		if m.countLocked(PeerInbound) >= m.cfg.MaxInbound {
			evict = m.evictionCandidateLocked(string(p.Addr.group(m.addrs.asn)))
			if evict == nil {
				return nil, ErrSlotsFull
			}
			delete(m.peers, evict.Addr.key())
		}
	}

	m.peers[p.Addr.key()] = p
	return evict, nil
}

// evictionCandidateLocked picks an incoming connection to evict.
//
// It protects the spread: it evicts from the **largest** group, and within it the **youngest**
// connection. An attacker connecting with thousands of connections from one network therefore
// pushes out only themselves.
//
// It returns nil when the newcomer's group would end up as large as the one it takes from. Swapping
// one peer for its equal gains nothing, and the peer that lost its slot comes straight back for
// another: on 2026-12-22 a full public node went through 2,100 connections an hour that way.
func (m *Manager) evictionCandidateLocked(newcomer string) *Peer {
	byGroup := make(map[string][]*Peer)
	for _, p := range m.peers {
		if p.Kind != PeerInbound {
			continue
		}
		g := string(p.Addr.group(m.addrs.asn))
		byGroup[g] = append(byGroup[g], p)
	}
	var biggest []*Peer
	for _, peers := range byGroup {
		if len(peers) > len(biggest) {
			biggest = peers
		}
	}
	if len(biggest) <= len(byGroup[newcomer])+1 {
		return nil
	}
	newest := biggest[0]
	for _, p := range biggest[1:] {
		if p.Connected.After(newest.Connected) {
			newest = p
		}
	}
	return newest
}

func (m *Manager) countLocked(kind PeerKind) int {
	n := 0
	for _, p := range m.peers {
		if p.Kind == kind {
			n++
		}
	}
	return n
}

// Remove takes a connection out of its slot.
func (m *Manager) Remove(addr Address) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.peers, addr.key())
}

// Ban bans the machine a peer came from and disconnects it. A manual peer is only disconnected.
func (m *Manager) Ban(addr Address) { m.ban(addr, "") }

func (m *Manager) ban(addr Address, why string) {
	m.mu.Lock()
	now := m.now()
	banned := !m.manual[HostKey(addr)]
	if banned {
		m.bans.Ban(HostKey(addr), now.Add(m.cfg.BanDuration), now)
	}
	delete(m.peers, addr.key())
	// The ban is of the host, and a host may hold more than one slot (GateConfig.MaxPerHost): its
	// other connections go with this one. Left open they would keep their slots and keep talking
	// for as long as they liked — the ban only stood in the way of a new connection. Our own
	// machine is not one host in that sense: what connects from loopback are separate local nodes.
	var siblings []Address
	if banned && !isLoopback(addr) {
		host := HostKey(addr)
		for key, p := range m.peers {
			if HostKey(p.Addr) == host {
				siblings = append(siblings, p.Addr)
				delete(m.peers, key)
			}
		}
	}
	hook := m.OnBan
	m.mu.Unlock()
	if banned && hook != nil {
		hook()
	}
	if m.Banned != nil {
		m.Banned(addr, why, banned)
	}
	if m.Drop != nil {
		m.Drop(addr)
		for _, a := range siblings {
			m.Drop(a)
		}
	}
}

// BanDuration is how long a ban lasts.
func (m *Manager) BanDuration() time.Duration { return m.cfg.BanDuration }

// Holds says whether a peer still has its slot.
func (m *Manager) Holds(p *Peer) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.peers[p.Addr.key()] == p
}

// ActiveBans returns the valid bans as IP addresses and networks — for the firewall.
func (m *Manager) ActiveBans() []string {
	return m.bans.Active(m.now())
}

// Misbehaving adds to the score and bans the peer once it crosses the threshold.
func (m *Manager) Misbehaving(p *Peer, points int) bool { return m.Charge(p, points, "") }

// Charge is Misbehaving with the reason, which goes to the Banned hook when the charge is the
// one that crosses the threshold.
func (m *Manager) Charge(p *Peer, points int, why string) bool {
	if !p.Misbehaving(points) {
		return false
	}
	m.ban(p.Addr, why)
	return true
}

func (m *Manager) IsBanned(addr Address) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.isBannedLocked(addr)
}

func (m *Manager) isBannedLocked(addr Address) bool {
	return !m.manual[HostKey(addr)] && m.bans.Banned(HostKey(addr), m.now())
}

// Count returns the number of connections of a given kind.
func (m *Manager) Count(kind PeerKind) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.countLocked(kind)
}

// PeerHeights returns the number of peers and the highest height any of them reported, in the
// handshake or with headers this node verified.
//
// The highest is whatever one peer said, and a peer that connects to us can say anything: it is a
// number for a line in the log and nothing else. What the node decides by — whether it is behind,
// how far a download has to go — is NetworkHeight.
func (m *Manager) PeerHeights() (count int, best uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.peers {
		count++
		if h := p.KnownHeight(); h > best {
			best = h
		}
	}
	return count, best
}

// NetworkHeight is how far the chain reaches according to the peers: the median of the heights of
// the peers this node chose itself, 0 with no peer to ask.
//
// It is an **estimate of the sync target**: the wallet has no other way to say "I am at 40 %",
// because the node knows its own tip but not how far the chain reaches, and a node whose tip is
// old tells by it whether it is behind. It comes from strangers and is never used for consensus.
//
// One peer must not be able to move it, so it is not the maximum: a single inbound connection
// claiming height 4 294 967 295 used to make the whole node "not synced". Inbound peers come to
// us in any number and say what they like; outbound ones are picked by this node from different
// network groups, or named by the operator (-addnode), so most of them lying is an eclipse, a
// different problem. Of an even number the lower middle is taken: with two peers the one that
// claims more does not win.
//
// A node with inbound peers only has nobody it chose, and asks those: their median is still out
// of one peer's reach, and without it a node that cannot dial out would never see it is behind.
// Feelers and connections still in the handshake are not asked.
func (m *Manager) NetworkHeight() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	var chosen, came []uint64
	for _, p := range m.peers {
		switch {
		case p.Kind == PeerFeeler || !p.HandshakeDone():
		case p.Kind.Outbound():
			chosen = append(chosen, p.KnownHeight())
		default:
			came = append(came, p.KnownHeight())
		}
	}
	if len(chosen) == 0 {
		chosen = came
	}
	if len(chosen) == 0 {
		return 0
	}
	slices.Sort(chosen)
	return chosen[(len(chosen)-1)/2]
}

// OutboundGroups returns the number of distinct groups the outbound connections lead into.
// This number is a direct measure of resilience against an eclipse attack.
func (m *Manager) OutboundGroups() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.outboundGroupsLocked())
}

// Outbound returns the number of outbound connections that stay (feelers do not).
func (m *Manager) Outbound() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, p := range m.peers {
		if p.Kind.Outbound() && p.Kind != PeerFeeler {
			n++
		}
	}
	return n
}

// Anchors returns the addresses to store for the next startup.
//
// After a restart the node connects to them first — an attacker who flooded the addrman in the
// meantime therefore does not get every slot. Only block-relay connections are taken, because they
// do not exchange addresses.
func (m *Manager) Anchors(max int) []Address {
	m.mu.Lock()
	defer m.mu.Unlock()

	var candidates []*Peer
	for _, p := range m.peers {
		if (p.Kind == PeerOutboundBlock || p.Kind == PeerAnchor) && p.HandshakeDone() {
			candidates = append(candidates, p)
		}
	}
	// The longest-held connections first.
	for i := 1; i < len(candidates); i++ {
		for j := i; j > 0 && candidates[j].Connected.Before(candidates[j-1].Connected); j-- {
			candidates[j], candidates[j-1] = candidates[j-1], candidates[j]
		}
	}
	out := make([]Address, 0, max)
	for _, p := range candidates {
		if len(out) >= max {
			break
		}
		out = append(out, p.Addr)
	}
	return out
}

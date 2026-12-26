package p2p

import (
	"errors"
	"fmt"
	"net"
	"testing"
	"time"
)

func testManager(t *testing.T) (*Manager, *AddrMan) {
	t.Helper()
	am := fixedMan()
	return NewManager(DefaultManagerConfig(), am, 0x1234), am
}

// The core of the eclipse defence: outbound connections have to lead into different groups.
func TestOutboundRequiresDistinctGroups(t *testing.T) {
	m, am := testManager(t)
	// The attacker offers 500 addresses, all from one /16.
	for i := 0; i < 500; i++ {
		am.Add(addr(fmt.Sprintf("5.9.%d.%d", i/256, i%256), 8333), net.ParseIP("88.198.113.7"))
	}
	// One honest address from another network.
	am.Add(addr("45.83.2.9", 8333), net.ParseIP("45.83.2.1"))

	first, err := m.SelectOutbound(PeerOutboundFull)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Add(NewPeer(first, PeerOutboundFull)); err != nil {
		t.Fatal(err)
	}

	// The second choice must not end up in the same group.
	second, err := m.SelectOutbound(PeerOutboundFull)
	if err == ErrNoCandidate {
		t.Skip("no address from another group was left in the table")
	}
	if err != nil {
		t.Fatal(err)
	}
	if string(second.group(nil)) == string(first.group(nil)) {
		t.Fatalf("the second connection goes into the same group: %v and %v", first.IP, second.IP)
	}
}

// An attacker with hundreds of addresses in one network must not occupy more than one outbound slot.
func TestFloodCannotTakeMultipleOutboundSlots(t *testing.T) {
	m, am := testManager(t)
	for i := 0; i < 2000; i++ {
		am.Add(addr(fmt.Sprintf("5.9.%d.%d", i/256%256, i%256), 8333), net.ParseIP("88.198.113.7"))
	}
	for i := 0; i < m.cfg.MaxOutboundFull; i++ {
		a, err := m.SelectOutbound(PeerOutboundFull)
		if err != nil {
			break
		}
		m.Add(NewPeer(a, PeerOutboundFull))
	}
	if got := m.Count(PeerOutboundFull); got != 1 {
		t.Fatalf("an attacker from one network occupied %d slots, expected 1", got)
	}
	if got := m.OutboundGroups(); got != 1 {
		t.Fatalf("expected 1 group, got %d", got)
	}
}

func TestSlotLimits(t *testing.T) {
	m, am := testManager(t)
	for i := 0; i < 40; i++ {
		am.Add(addr(fmt.Sprintf("198.%d.0.1", i), 8333), net.ParseIP(fmt.Sprintf("203.%d.0.1", i)))
	}
	for i := 0; i < 50; i++ {
		a, err := m.SelectOutbound(PeerOutboundFull)
		if err != nil {
			break
		}
		if _, err := m.Add(NewPeer(a, PeerOutboundFull)); err != nil {
			break
		}
	}
	if got := m.Count(PeerOutboundFull); got > m.cfg.MaxOutboundFull {
		t.Fatalf("the cap on full outbound connections was exceeded: %d", got)
	}

	// Block-relay slots are separate and cannot be pushed out by full connections.
	a, err := m.SelectOutbound(PeerOutboundBlock)
	if err != nil {
		t.Skip("no free address for another slot")
	}
	if _, err := m.Add(NewPeer(a, PeerOutboundBlock)); err != nil {
		t.Fatalf("the block-relay slot should be free: %v", err)
	}
}

// With full inbound slots the eviction comes from the largest group — an attacker therefore pushes out themselves.
func TestInboundEvictionProtectsDiversity(t *testing.T) {
	cfg := DefaultManagerConfig()
	cfg.MaxInbound = 10
	m := NewManager(cfg, fixedMan(), 1)

	// Eight connections from the attacker's one network and two honest ones from others.
	base := time.Now().Add(-time.Hour)
	for i := 0; i < 8; i++ {
		p := NewPeer(addr(fmt.Sprintf("5.9.100.%d", i), 8333), PeerInbound)
		p.Connected = base.Add(time.Duration(i) * time.Minute)
		m.Add(p)
	}
	for i := 0; i < 2; i++ {
		p := NewPeer(addr(fmt.Sprintf("45.83.%d.1", i), 8333), PeerInbound)
		p.Connected = base
		m.Add(p)
	}

	newcomer := NewPeer(addr("88.198.113.5", 8333), PeerInbound)
	evicted, err := m.Add(newcomer)
	if err != nil {
		t.Fatal(err)
	}
	if evicted == nil {
		t.Fatal("with full slots somebody has to be evicted")
	}
	if got := string(evicted.Addr.group(nil)); got != string(Netgroup(net.ParseIP("5.9.100.1"), nil)) {
		t.Fatalf("the attacker from the largest group should have been evicted, evicted %v", evicted.Addr.IP)
	}
	if evicted.Addr.IP.String() != "5.9.100.7" {
		t.Fatalf("the youngest connection in the group should be evicted, evicted %v", evicted.Addr.IP)
	}
}

// Full slots with one peer from each network: a newcomer from another network is refused, nobody
// loses a slot to it. Otherwise the evicted peer reconnects, evicts the next one, and so on forever.
func TestFullInboundDoesNotChurn(t *testing.T) {
	cfg := DefaultManagerConfig()
	cfg.MaxInbound = 10
	m := NewManager(cfg, fixedMan(), 1)
	dropped := 0
	m.Drop = func(Address) { dropped++ }
	for i := range 10 {
		if _, err := m.Add(NewPeer(addr(fmt.Sprintf("45.%d.0.1", 10+i), 8333), PeerInbound)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 10 {
		if _, err := m.Add(NewPeer(addr(fmt.Sprintf("77.%d.0.1", 10+i), 8333), PeerInbound)); !errors.Is(err, ErrSlotsFull) {
			t.Fatalf("newcomer %d: %v, want ErrSlotsFull", i, err)
		}
	}
	// A second peer of a network already present has even less of a claim.
	if _, err := m.Add(NewPeer(addr("45.10.0.2", 8333), PeerInbound)); !errors.Is(err, ErrSlotsFull) {
		t.Fatalf("a second peer of one network: %v, want ErrSlotsFull", err)
	}
	if dropped != 0 || m.Count(PeerInbound) != 10 {
		t.Fatalf("%d peers dropped, %d left", dropped, m.Count(PeerInbound))
	}
	m.SetMaxInbound(11)
	if _, err := m.Add(NewPeer(addr("77.10.0.1", 8333), PeerInbound)); err != nil {
		t.Fatalf("a raised cap should let one more in: %v", err)
	}
}

func TestBanBlocksReconnect(t *testing.T) {
	m, am := testManager(t)
	a := addr("5.9.100.1", 8333)
	am.Add(a, net.ParseIP("88.198.113.7"))

	p := NewPeer(a, PeerInbound)
	if _, err := m.Add(p); err != nil {
		t.Fatal(err)
	}
	// Corrupted messages alone are not enough for a ban.
	for i := 0; i < 9; i++ {
		if m.Misbehaving(p, MisbehaviorBadMessage) {
			t.Fatalf("the ban came too early, at a score of %d", p.BanScore())
		}
	}
	if !m.Misbehaving(p, MisbehaviorBadMessage) {
		t.Fatal("a ban should have come after crossing the threshold")
	}
	if !m.IsBanned(a) {
		t.Fatal("the peer should be banned")
	}
	if _, err := m.Add(NewPeer(a, PeerInbound)); err != ErrPeerBanned {
		t.Fatalf("a banned peer must not connect, got %v", err)
	}
	// An invalid block is an instant ban.
	p2 := NewPeer(addr("45.83.2.5", 8333), PeerInbound)
	m.Add(p2)
	if !m.Misbehaving(p2, MisbehaviorInvalidBlock) {
		t.Fatal("an invalid block has to ban instantly")
	}
}

// Anchor peers are taken from the block-relay connections, ordered from the longest held.
func TestAnchorsPreferOldestBlockRelay(t *testing.T) {
	m, _ := testManager(t)
	base := time.Now().Add(-time.Hour)
	for i := 0; i < 2; i++ {
		p := NewPeer(addr(fmt.Sprintf("192.0.%d.1", i), 8333), PeerOutboundBlock)
		p.Connected = base.Add(time.Duration(i) * time.Minute)
		p.CompleteHandshake(&VersionMsg{Protocol: ProtocolVersion, Nonce: uint64(i + 99)}, m.Nonce())
		m.Add(p)
	}
	full := NewPeer(addr("5.9.100.1", 8333), PeerOutboundFull)
	full.CompleteHandshake(&VersionMsg{Protocol: ProtocolVersion, Nonce: 7}, m.Nonce())
	m.Add(full)

	anchors := m.Anchors(2)
	if len(anchors) != 2 {
		t.Fatalf("expected 2 anchor addresses, got %d", len(anchors))
	}
	if anchors[0].IP.String() != "192.0.0.1" {
		t.Fatalf("the first anchor should be the longest-held connection, it is %v", anchors[0].IP)
	}
	for _, a := range anchors {
		if a.IP.String() == "5.9.100.1" {
			t.Fatal("a full outbound connection must not be an anchor — it exchanges addresses")
		}
	}
}

// A closed network sits in one /16: with nothing else to spread over, the node still fills its
// slots there — and goes back to spreading as soon as it knows of another group.
func TestClosedNetworkFillsSlotsInOneGroup(t *testing.T) {
	am := fixedMan()
	am.AllowPrivate = true
	for i := 11; i <= 16; i++ {
		a := addr(fmt.Sprintf("10.1.2.%d", i), 17696)
		if !am.Add(a, a.IP) {
			t.Fatalf("the addrman refused %v", a)
		}
	}
	m := NewManager(DefaultManagerConfig(), am, 1)
	seen := map[string]bool{}
	for i := 0; i < 4; i++ {
		a, err := m.SelectOutbound(PeerOutboundFull)
		if err != nil {
			t.Fatalf("connection %d: %v", i+1, err)
		}
		if seen[a.key()] {
			t.Fatalf("%v offered twice", a)
		}
		seen[a.key()] = true
		if _, err := m.Add(NewPeer(a, PeerOutboundFull)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.SelectOutbound(PeerOutboundBlock); err != nil {
		t.Fatalf("a blocks-only connection: %v", err)
	}
	if _, err := m.SelectOutboundServices(PeerOutboundFull, 0); err != nil {
		t.Fatalf("a connection by services: %v", err)
	}

	// One address elsewhere, and the preference is back: it is the only one offered.
	other := addr("10.20.0.5", 17696)
	am.Add(other, other.IP)
	for i := 0; i < 5; i++ {
		a, err := m.SelectOutbound(PeerOutboundFull)
		if err != nil {
			t.Fatal(err)
		}
		if a.key() != other.key() {
			t.Fatalf("%v offered while another group was known", a)
		}
	}
}

// Public addresses stay under the rule whatever the addrman holds: a table flooded from one
// network is not a closed deployment.
func TestPublicAddressesNeverShareAGroup(t *testing.T) {
	m, am := testManager(t)
	for i := 0; i < 50; i++ {
		am.Add(addr(fmt.Sprintf("5.9.0.%d", i+1), 8333), net.ParseIP("88.198.113.7"))
	}
	first, err := m.SelectOutbound(PeerOutboundFull)
	if err != nil {
		t.Fatal(err)
	}
	m.Add(NewPeer(first, PeerOutboundFull))
	if _, err := m.SelectOutbound(PeerOutboundFull); !errors.Is(err, ErrNoCandidate) {
		t.Fatalf("a second connection into the same public /16: %v", err)
	}
	if _, err := m.SelectOutboundServices(PeerOutboundFull, 0); err == nil {
		t.Fatal("a second connection into the same public /16, picked by services")
	}
}

// A manual peer has a slot outside the caps, does not take a group away from the others and is
// not banned — it is disconnected and the node is told why.
func TestManualPeerHasItsOwnSlotAndIsNotBanned(t *testing.T) {
	m, am := testManager(t)
	manual := addr("45.83.2.9", 8333)
	m.SetManual([]Address{manual})
	var why string
	var banned, called bool
	m.Banned = func(a Address, w string, b bool) { called, why, banned = true, w, b }

	for i := 0; i < m.cfg.MaxOutboundFull; i++ {
		if _, err := m.Add(NewPeer(addr(fmt.Sprintf("60.%d.1.1", i+1), 8333), PeerOutboundFull)); err != nil {
			t.Fatal(err)
		}
	}
	p := NewPeer(manual, PeerManual)
	if _, err := m.Add(p); err != nil {
		t.Fatalf("a manual peer with the full slots taken: %v", err)
	}
	if m.Count(PeerOutboundFull) != m.cfg.MaxOutboundFull || m.Outbound() != m.cfg.MaxOutboundFull+1 {
		t.Fatalf("%d full, %d outbound", m.Count(PeerOutboundFull), m.Outbound())
	}
	// Its group stays open to an ordinary connection.
	same := addr("45.83.7.7", 8333)
	am.Add(same, same.IP)
	if a, err := m.SelectOutbound(PeerOutboundBlock); err != nil || a.key() != same.key() {
		t.Fatalf("the manual peer's group is closed to the others: %v %v", a, err)
	}

	if !m.Charge(p, BanThreshold, "an invalid header") {
		t.Fatal("the charge did not cross the threshold")
	}
	if !called || banned || why != "an invalid header" {
		t.Fatalf("hook: called=%v banned=%v why=%q", called, banned, why)
	}
	if m.IsBanned(manual) || len(m.ActiveBans()) != 0 {
		t.Fatal("a manual peer was banned")
	}
	if m.Holds(p) {
		t.Fatal("the manual peer kept its slot")
	}
	if _, err := m.Add(NewPeer(manual, PeerManual)); err != nil {
		t.Fatalf("the manual peer cannot come back: %v", err)
	}

	// Anybody else is banned, with the reason.
	q := NewPeer(addr("70.1.1.1", 8333), PeerInbound)
	m.Add(q)
	called = false
	m.Charge(q, BanThreshold, "too many messages")
	if !called || !banned || why != "too many messages" || !m.IsBanned(q.Addr) {
		t.Fatalf("hook: called=%v banned=%v why=%q", called, banned, why)
	}
}

// The height the node measures itself against is the median of the peers it chose: no single
// peer moves it, an inbound peer does not count while there is anybody else to ask, and a node
// that only has inbound peers still hears from them.
func TestNetworkHeightIsNotOnePeersWord(t *testing.T) {
	m, _ := testManager(t)
	join := func(ip string, kind PeerKind, height uint32) {
		t.Helper()
		p := NewPeer(addr(ip, 7696), kind)
		if err := p.CompleteHandshake(&VersionMsg{Protocol: ProtocolVersion, Nonce: 7, StartHeight: height}, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Add(p); err != nil {
			t.Fatal(err)
		}
	}
	if got := m.NetworkHeight(); got != 0 {
		t.Fatalf("no peers: %d", got)
	}

	// Inbound peers only: they are all there is. One that claims the end of the range is alone
	// with it once two others say otherwise.
	join("5.9.1.1", PeerInbound, 4294967295)
	join("45.83.2.9", PeerInbound, 700)
	join("88.198.3.3", PeerInbound, 700)
	if got := m.NetworkHeight(); got != 700 {
		t.Fatalf("three inbound peers, two at 700: %d", got)
	}
	if _, best := m.PeerHeights(); best != 4294967295 {
		t.Fatalf("the highest claim is still there to be printed, got %d", best)
	}

	// A peer the node chose: from now on the inbound ones are not asked at all.
	join("91.1.1.1", PeerOutboundFull, 1000)
	if got := m.NetworkHeight(); got != 1000 {
		t.Fatalf("one outbound peer at 1000: %d", got)
	}
	// Two outbound peers that disagree: the one that claims more does not win.
	join("92.2.2.2", PeerManual, 4294967295)
	if got := m.NetworkHeight(); got != 1000 {
		t.Fatalf("outbound peers at 1000 and the end of the range: %d", got)
	}
	// With a third the median is the middle one, and a feeler is not a peer to ask.
	join("93.3.3.3", PeerOutboundBlock, 1002)
	join("94.4.4.4", PeerFeeler, 5000)
	if got := m.NetworkHeight(); got != 1002 {
		t.Fatalf("outbound peers at 1000, 1002 and the end of the range: %d", got)
	}
}

// A ban is of the host: every connection that host holds goes, not only the one that earned it.
// The connections of other hosts stay, and so do those of a manual peer's host.
func TestBanDropsEveryConnectionOfTheHost(t *testing.T) {
	m := NewManager(DefaultManagerConfig(), fixedMan(), 1)
	var dropped []string
	m.Drop = func(a Address) { dropped = append(dropped, a.String()) }
	first, second := addr("45.10.0.1", 40001), addr("45.10.0.1", 40002)
	other := addr("77.10.0.1", 40001)
	for _, a := range []Address{first, second, other} {
		if _, err := m.Add(NewPeer(a, PeerInbound)); err != nil {
			t.Fatal(err)
		}
	}
	m.Ban(first)
	if len(dropped) != 2 || dropped[0] != first.String() || dropped[1] != second.String() {
		t.Fatalf("dropped %v, want both connections of the banned host", dropped)
	}
	if m.Count(PeerInbound) != 1 {
		t.Fatalf("%d peers left, want only the other host's", m.Count(PeerInbound))
	}

	// Two IPv6 addresses of one /64 are one host.
	dropped = nil
	a6, b6 := addr("2001:db8:1:2::1", 40001), addr("2001:db8:1:2:ffff::9", 40001)
	for _, a := range []Address{a6, b6} {
		if _, err := m.Add(NewPeer(a, PeerInbound)); err != nil {
			t.Fatal(err)
		}
	}
	m.Ban(a6)
	if len(dropped) != 2 {
		t.Fatalf("dropped %v, want both addresses of the /64", dropped)
	}
}

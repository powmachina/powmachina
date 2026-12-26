package stratum

import (
	"net/netip"
	"time"
)

// Where a connection comes from, and what the server remembers about it.
//
// The limits are per source: an IPv4 address, or a /64 of IPv6 — the smallest network a customer
// gets, so a whole one costs what a single IPv4 address does (p2p/guard.go counts the same way).

// sourceKey is the source of an address; one that is no IP address is its own source.
func sourceKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap().WithZone("")
	if a.Is4() {
		return a.String()
	}
	p, _ := a.Prefix(64)
	return p.String()
}

const (
	shareBurst = 40.0 // shares a connection may send at once
	shareRate  = 4.0  // and per second on average (2 lanes × 2)
	// maxInvalid is how many invalid messages a connection may send: one more and it is closed.
	maxInvalid = 50

	// sourceMemory is how long a source's invalid shares are remembered after its last connection
	// that sent some closed.
	sourceMemory = 10 * time.Minute
	// maxDebt caps what a source can owe of the share allowance: five minutes of the pace.
	maxDebt = shareRate * 300
	// maxSources caps the sources remembered.
	maxSources = 16384
)

// record is what a source's closed connections left behind, so that connecting again is not a fresh
// start: their invalid shares, and how much of the share allowance they had used up.
//
// Many honest devices can share one address, so a record never refuses a connection. A new one
// starts with less room — and its first accepted share clears the invalid ones it inherited, because
// they were not its own.
type record struct {
	invalid   int
	invalidAt time.Time
	debt      float64
	debtAt    time.Time
}

// now is the record as it stands after the time passed.
func (r record) now(t time.Time) record {
	if t.Sub(r.invalidAt) >= sourceMemory {
		r.invalid = 0
	}
	r.debt = max(0, r.debt-t.Sub(r.debtAt).Seconds()*shareRate)
	r.debtAt = t
	return r
}

// inherit gives a new connection what its source left behind. Called under s.mu, before the
// connection is served.
//
// A source that owes the whole burst or more starts with no share at all and earns the first one at
// the pace of the limit. Were one always granted, connecting again for every share would be a way
// around the limit: each connection would have its hash checked, whatever the source owed.
func (s *Server) inherit(c *sconn) {
	r, ok := s.records[c.source]
	if !ok {
		return
	}
	r = r.now(time.Now())
	c.inherited = r.invalid
	c.tokens = max(0, shareBurst-r.debt)
	c.startTokens = c.tokens
}

// remember files a closing connection's own invalid shares and the allowance it used.
func (s *Server) remember(c *sconn) {
	now := time.Now()
	c.mu.Lock()
	invalid := c.invalid
	used := c.startTokens - min(shareBurst, c.tokens+now.Sub(c.tokensAt).Seconds()*shareRate)
	c.mu.Unlock()
	if invalid == 0 && used <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, known := s.records[c.source]
	if !known && len(s.records) >= maxSources {
		return
	}
	r = r.now(now)
	r.debt = min(maxDebt, r.debt+max(0, used))
	if invalid > 0 {
		r.invalid, r.invalidAt = min(maxInvalid, r.invalid+invalid), now
	}
	s.records[c.source] = r
}

// forget drops the records that say nothing any more.
func (s *Server) forget() {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, r := range s.records {
		if r = r.now(now); r.invalid == 0 && r.debt == 0 {
			delete(s.records, k)
		}
	}
}

// makeRoom closes a connection for a new one from `source` when the server is full: one without an
// accepted share, from the source that holds the most connections, the oldest of them. A device whose work
// has been accepted is never closed for a new one, and a source cannot push out one that holds
// fewer connections than it would itself. Called under s.mu.
func (s *Server) makeRoom(source string) bool {
	var victim *sconn
	most := 0
	for c := range s.conns {
		if c.provenRecently() {
			continue
		}
		n := s.perSource[c.source]
		if victim == nil || n > most || n == most && c.since.Before(victim.since) {
			victim, most = c, n
		}
	}
	if victim == nil || most <= s.perSource[source] {
		return false
	}
	s.remove(victim)
	victim.conn.Close()
	return true
}

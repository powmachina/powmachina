package main

import (
	"sync"
	"sync/atomic"

	"powmachina/internal/chain"
)

// The PoW of a share, computed once per share.
//
// A share relayed over P2P reaches a node from every peer that has it — dozens of copies within
// the same few milliseconds. acceptShare asks the pool whether it has the share before hashing it
// and files it after, so every copy that came in before the first one was filed was hashed again:
// on launch day the node spent most of its one PoW core on copies of shares it was already
// hashing. The same share also comes in twice from a stratum device: the server hashes it to
// check the device's target, then the node hashes it again to check it as a Sharepool share.
//
// A share's id commits to every byte its PoW is computed over (the header with its nonce, lane and
// height, which picks the epoch), so the hash found for an id is the hash of that exact header and
// can be handed to any copy of it.

// sharePoWRecent is how many recent results are kept: the copies of a share come within
// milliseconds to seconds, a hundred shares a second at most. 4 096 × 64 B is a quarter MiB.
const sharePoWRecent = 4096

type sharePoW struct {
	mu       sync.Mutex
	inflight map[[32]byte]*powCall
	recent   map[[32]byte][32]byte
	ring     [][32]byte // the ids in `recent`, oldest at `next`
	next     int

	computed      atomic.Uint64 // hashes really computed through here
	avoidedFlight atomic.Uint64 // copies that waited for the same share's hash in flight
	avoidedRecent atomic.Uint64 // copies whose hash was among the recent results
}

type powCall struct {
	done chan struct{}
	hash [32]byte
	err  error
}

// via returns a PoWHasher that computes with `h` and shares the result between the copies of a
// share, in flight and recent.
func (d *sharePoW) via(h chain.PoWHasher) chain.PoWHasher { return dedupHasher{d, h} }

// recentOr returns a PoWHasher that takes a recent result when there is one and otherwise computes
// with `h` — without waiting for a hash in flight. A block's settlement is checked under applyMu,
// and a copy in flight may itself still be waiting for a hasher behind the shares; the block
// computes its own instead.
func (d *sharePoW) recentOr(h chain.PoWHasher) chain.PoWHasher { return recentHasher{d, h} }

type dedupHasher struct {
	d *sharePoW
	h chain.PoWHasher
}

func (x dedupHasher) PoWHash(h *chain.Header) ([32]byte, error) { return x.d.hash(h, x.h, true) }

type recentHasher struct {
	d *sharePoW
	h chain.PoWHasher
}

func (x recentHasher) PoWHash(h *chain.Header) ([32]byte, error) { return x.d.hash(h, x.h, false) }

func (d *sharePoW) hash(h *chain.Header, compute chain.PoWHasher, join bool) ([32]byte, error) {
	id := h.ID()
	d.mu.Lock()
	if hash, ok := d.recent[id]; ok {
		d.mu.Unlock()
		d.avoidedRecent.Add(1)
		return hash, nil
	}
	if c, ok := d.inflight[id]; ok && join {
		d.mu.Unlock()
		d.avoidedFlight.Add(1)
		<-c.done
		return c.hash, c.err
	}
	c := &powCall{done: make(chan struct{})}
	if d.inflight == nil {
		d.inflight = make(map[[32]byte]*powCall)
	}
	// A block's own computation (join = false) is not put in flight: when a copy of the share is
	// in flight already, the copies waiting on it keep waiting on that one.
	if join {
		d.inflight[id] = c
	}
	d.mu.Unlock()

	// The waiters are released however the computation ends, a panic included.
	defer func() {
		d.mu.Lock()
		if join {
			delete(d.inflight, id)
		}
		if c.err == nil {
			d.rememberLocked(id, c.hash)
		}
		d.mu.Unlock()
		close(c.done)
	}()
	d.computed.Add(1)
	c.hash, c.err = compute.PoWHash(h)
	return c.hash, c.err
}

// rememberLocked keeps a result among the recent ones, dropping the oldest when full. Errors are
// not kept: an epoch that could not be built, a node closing — the next copy should try again.
func (d *sharePoW) rememberLocked(id, hash [32]byte) {
	if _, ok := d.recent[id]; ok {
		return
	}
	if d.recent == nil {
		d.recent = make(map[[32]byte][32]byte, sharePoWRecent)
		d.ring = make([][32]byte, 0, sharePoWRecent)
	}
	if len(d.ring) < sharePoWRecent {
		d.ring = append(d.ring, id)
	} else {
		delete(d.recent, d.ring[d.next])
		d.ring[d.next] = id
		d.next = (d.next + 1) % sharePoWRecent
	}
	d.recent[id] = hash
}

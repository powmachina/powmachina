package mh

import (
	"errors"
	"sync"
)

// HasherPool lends Hashers over one epoch's RandomX context, so a node can verify PoW on more
// than one core.
//
// What is shared and what is not: the RandomX context (the cache, in fast mode the 2.1 GiB
// dataset) and the Verifier (the DAG and RANDMATH) are read-only after they are built and safe for
// any number of Hashers at once. A Hasher is per thread: its RandomX VM has a scratchpad and a
// JIT buffer the hash is computed in, and its B-core state is the lane G working set. So the pool
// holds Hashers, and every one of them hashes over the same context and the same DAG — an extra
// Hasher costs its VM (the 2 MiB scratchpad and the JIT code buffer) and a few KiB of B-core
// state, nothing per epoch.
//
// A light Verifier still hashes lane G one at a time (its workspace sits behind a lock); lane C in
// light mode, over the RandomX cache, runs in parallel like fast mode.
//
// Hashers are made when they are needed, up to the size, so an epoch that only verifies a header
// now and then keeps one. When the system refuses another VM (no memory, no large pages left),
// the pool stops growing and the callers wait for the Hashers it has.
//
// Callers are served in two classes. An urgent caller (a header's PoW, the shares of a block being
// applied) gets the next free Hasher before any ordinary one (a share relayed or submitted), so a
// flood of shares delays a block by at most the hashes already running, not by the queue.
type HasherPool struct {
	rx   *RandomX // nil: lane G only
	size int

	mu         sync.Mutex
	free       []*Hasher
	made       int
	growFailed bool
	urgent     []chan *Hasher
	normal     []chan *Hasher
	closed     bool
}

// ErrPoolClosed means the pool was closed while a caller waited for a Hasher.
var ErrPoolClosed = errors.New("mh: the hasher pool is closed")

// NewHasherPool builds a pool of up to `size` Hashers over rx (nil: lane G only). The first
// Hasher is made at once, so a context that cannot give even one VM fails here and not at the
// first hash. A size below 1 is 1.
func NewHasherPool(rx *RandomX, size int) (*HasherPool, error) {
	p := &HasherPool{rx: rx, size: max(size, 1)}
	h, err := p.newHasher()
	if err != nil {
		return nil, err
	}
	p.free, p.made = []*Hasher{h}, 1
	return p, nil
}

func (p *HasherPool) newHasher() (*Hasher, error) {
	if p.rx == nil {
		return NewHasher(), nil
	}
	return NewHasherWithRandomX(p.rx)
}

// Size is how many Hashers the pool may hold; Made how many it holds now.
func (p *HasherPool) Size() int { return p.size }

func (p *HasherPool) Made() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.made
}

// Do lends a Hasher to f and takes it back when f returns, a panic included. urgent puts the
// caller ahead of every ordinary one waiting.
func (p *HasherPool) Do(urgent bool, f func(*Hasher)) error {
	h, err := p.get(urgent)
	if err != nil {
		return err
	}
	defer p.put(h)
	f(h)
	return nil
}

// Hash is Hasher.Hash with a Hasher from the pool.
func (p *HasherPool) Hash(v *Verifier, header *[HeaderBytes]byte, nonce uint64, lane Lane, urgent bool) ([32]byte, error) {
	var out [32]byte
	var herr error
	if err := p.Do(urgent, func(h *Hasher) { out, herr = h.Hash(v, header, nonce, lane) }); err != nil {
		return [32]byte{}, err
	}
	return out, herr
}

func (p *HasherPool) get(urgent bool) (*Hasher, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, ErrPoolClosed
	}
	if n := len(p.free); n > 0 {
		h := p.free[n-1]
		p.free = p.free[:n-1]
		p.mu.Unlock()
		return h, nil
	}
	if p.made < p.size && !p.growFailed {
		// The VM is made outside the lock: it allocates megabytes, and the others need not wait
		// for that to give a Hasher back.
		p.made++
		p.mu.Unlock()
		h, err := p.newHasher()
		if err == nil {
			return h, nil
		}
		p.mu.Lock()
		p.made--
		p.growFailed = true
		if p.closed {
			p.mu.Unlock()
			return nil, ErrPoolClosed
		}
		if n := len(p.free); n > 0 {
			h := p.free[n-1]
			p.free = p.free[:n-1]
			p.mu.Unlock()
			return h, nil
		}
	}
	ch := make(chan *Hasher, 1)
	if urgent {
		p.urgent = append(p.urgent, ch)
	} else {
		p.normal = append(p.normal, ch)
	}
	p.mu.Unlock()
	h := <-ch
	if h == nil {
		return nil, ErrPoolClosed
	}
	return h, nil
}

// put gives a Hasher back: to the first urgent caller waiting, else to the first ordinary one,
// else to the free list.
func (p *HasherPool) put(h *Hasher) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		h.Close()
		return
	}
	var ch chan *Hasher
	switch {
	case len(p.urgent) > 0:
		ch, p.urgent = p.urgent[0], p.urgent[1:]
	case len(p.normal) > 0:
		ch, p.normal = p.normal[0], p.normal[1:]
	default:
		p.free = append(p.free, h)
	}
	p.mu.Unlock()
	if ch != nil {
		ch <- h // buffered: the waiter takes it whenever it runs
	}
}

// Close frees the Hashers. The callers waiting get ErrPoolClosed; a Hasher still lent out is
// closed when it comes back. The RandomX context outlives its VMs on its own (it is released when
// the last one is), so closing the pool before the context is safe in either order.
func (p *HasherPool) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	free := p.free
	waiting := append(p.urgent, p.normal...)
	p.free, p.urgent, p.normal = nil, nil, nil
	p.mu.Unlock()
	for _, h := range free {
		h.Close()
	}
	for _, ch := range waiting {
		ch <- nil
	}
}

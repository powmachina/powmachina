package main

import (
	"errors"
	"fmt"
	"log"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
)

// The epoch cache.
//
// Every epoch (20 000 blocks ≈ 6.9 days) has **its own DAG for lane G and its own RandomX key
// for lane C**. A node holding only one stops verifying blocks the moment the chain crosses an
// epoch boundary — and since it rejects the headers, it looks like a stalled network rather
// than a misconfiguration. So epochs are built on demand and at least two are kept.
//
// Why at least two: a reorg across an epoch boundary needs the old one too. `keepEpochs` is
// therefore a minimum, not an optimization.
//
// Only the newest needs its datasets, though: the old one is kept light once the tip is
// retireAfter blocks past the boundary (retire).
const keepEpochs = 2

// retireAfter is how many blocks past an epoch boundary the old epoch gives its datasets back
// (the DAG and RandomX's 2.1 GiB, over 3 GiB together) and is kept light.
//
// Until the shares of the old epoch have expired the blocks still settle them, about a thousand a
// block, and hashing those light would take minutes. After that only a reorg back across the
// boundary asks for the old epoch, and a light set verifies it just the same, only slower. The
// warmAhead on top is the margin for a reorg right at that point.
const retireAfter = chain.ShareExpiry + warmAhead

// warmAhead is how many blocks before an epoch boundary the next one starts being built.
//
// Building the full DAG costs seconds and a gigabyte of memory. If it started only with the
// block that already belongs to the new epoch, the node would freeze exactly when new blocks
// are arriving — and at an epoch boundary everybody is in the same position. With a 30 s
// block, 20 blocks is ~10 minutes of margin and it is paid once per epoch (6.9 days).
const warmAhead = 20

// epochSet is everything needed to verify a block of one epoch.
//
// The PoW is computed by a pool of hashers over the epoch's one RandomX context and one DAG
// (mh.HasherPool): every hash in the node goes through here — a header's, the shares of a block
// being applied, every share relayed by a peer or submitted on the stratum port. Behind one hasher
// and one mutex they all queued on a single core; on launch day a block waited ~12 s on average
// to be applied while its settlement's shares stood in line behind relayed ones, and stratum jobs
// and replies came late behind it (-pow-threads).
//
// mu guards the verifier, the RandomX context and the pool against switchLocked and close, which
// replace and free them. A hash holds it for reading while it runs, so a switch waits for the
// hashes in progress. With a pool of one (-pow-threads 1) a hash holds it exclusively instead:
// that is the node as it was before the pool, one hash at a time behind one lock, kept as the
// way back.
type epochSet struct {
	mu       sync.RWMutex
	epoch    uint64
	verifier *mh.Verifier
	rx       *mh.RandomX
	pool     *mh.HasherPool
	// single is fixed when the set is built (a switch keeps the size), so lock can read it
	// before it holds mu — the pool itself is what a switch replaces.
	single bool
}

// light says whether the set runs without the datasets.
func (s *epochSet) light() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.verifier.Light()
}

// replace swaps in what the set hashes with and frees what it had. It waits for the hashes in
// progress, so afterwards every hasher is back in the old pool.
func (s *epochSet) replace(v *mh.Verifier, rx *mh.RandomX, pool *mh.HasherPool) {
	s.mu.Lock()
	oldV, oldRx, oldPool := s.verifier, s.rx, s.pool
	s.verifier, s.rx, s.pool = v, rx, pool
	s.mu.Unlock()
	oldV.Close()
	oldPool.Close()
	oldRx.Close()
}

// lock takes mu for a hash: shared over a pool, exclusive over a single hasher.
func (s *epochSet) lock() (unlock func()) {
	if s.single {
		s.mu.Lock()
		return s.mu.Unlock
	}
	s.mu.RLock()
	return s.mu.RUnlock
}

// VerifyPoW implements chain.PoWChecker. A header is urgent: it goes ahead of the shares waiting
// for a hasher.
func (s *epochSet) VerifyPoW(h *chain.Header) (bool, error) {
	unlock := s.lock()
	defer unlock()
	var ok bool
	var herr error
	if err := s.pool.Do(true, func(hasher *mh.Hasher) { ok, herr = h.CheckPoW(hasher, s.verifier) }); err != nil {
		return false, err
	}
	return ok, herr
}

// Hash computes the header's PoW hash — a share needs the value, not just yes/no. urgent is for
// the shares of a block being applied (under applyMu, with everything else waiting on it).
func (s *epochSet) Hash(h *chain.Header, urgent bool) ([32]byte, error) {
	unlock := s.lock()
	defer unlock()
	pow := h.PoWInput()
	return s.pool.Hash(s.verifier, &pow, h.Nonce, h.Lane, urgent)
}

func (s *epochSet) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pool.Close()
	if s.rx != nil {
		s.rx.Close()
	}
	s.verifier.Close()
}

// defaultPoWThreads is the size of every epoch's hasher pool: -pow-threads, the cores by default.
// It is read when an epoch is built, and the datadir is opened (which verifies blocks) only after
// the flags are parsed, so it is a variable set once in main and not a field passed around.
var defaultPoWThreads = runtime.NumCPU()

// maxPoWThreads bounds -pow-threads: every hasher is a RandomX VM (~2 MiB) per held epoch, and
// more of them than cores only queue in the scheduler instead of in the pool.
const maxPoWThreads = 1024

// dagMode says whether the node holds the full DAG (~1 GiB and growing) or only the cache (light).
type dagMode int

const (
	// dagAuto: settled at start by the memory there is (dagModeFor) — full where it fits, light
	// otherwise; where the system does not say, dagSync.
	dagAuto dagMode = iota
	// dagFull: always full — a miner, a pool, an exchange: every share verified.
	dagFull
	// dagLight: always light — a machine with little RAM. The initial sync is slower (~2 h per year of history).
	dagLight
	// dagSync: the full DAG during the initial sync (hundreds of thousands of headers), light at
	// the tip — a wallet's node, which checks a sample of the shares and keeps 26 MiB at the tip.
	dagSync
)

func parseDagMode(s string) (dagMode, error) {
	switch s {
	case "", "auto":
		return dagAuto, nil
	case "full":
		return dagFull, nil
	case "light":
		return dagLight, nil
	case "sync":
		return dagSync, nil
	}
	return 0, fmt.Errorf("unknown mode %q (auto, full, light, sync)", s)
}

func (m dagMode) String() string {
	return [...]string{"auto", "full", "light", "sync"}[m]
}

type epochCache struct {
	mu      sync.Mutex
	profile mh.DagProfile
	// threads is the size of each epoch's hasher pool (defaultPoWThreads when the cache is made).
	threads int
	sets    map[uint64]*epochSet
	// order holds the use order, the most recent last
	order []uint64

	mode dagMode
	// syncing (only for dagSync) says whether the node is catching up on history. It is called
	// under c.mu — it must not take a lock that forHeight is called under.
	syncing func() bool
	// full is the mode the built sets are in right now. Atomic, so a handshake does not wait
	// for an epoch build (seconds under c.mu).
	full atomic.Bool
	// building is not nil while an epoch is being built, and is closed when the build ends. The
	// build runs outside mu, so the epochs already held go on verifying during it; one build at a
	// time, because each takes every core and gigabytes.
	building chan struct{}
	// closed is true after close(); further calls return an error instead of writing into a
	// freed map. The node closes even while a connection goroutine is still running.
	closed bool
}

// errEpochsClosed means the node is closing and the epochs have been freed.
var errEpochsClosed = errors.New("the epochs are closed (the node is shutting down)")

func newEpochCache(profile mh.DagProfile) *epochCache {
	c := &epochCache{profile: profile, threads: max(defaultPoWThreads, 1), sets: make(map[uint64]*epochSet)}
	c.full.Store(true)
	return c
}

// isFull says whether the node currently holds the full DAG.
func (c *epochCache) isFull() bool { return c.full.Load() }

// setMode sets the DAG mode. Called before the network starts.
func (c *epochCache) setMode(mode dagMode, syncing func() bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mode, c.syncing = mode, syncing
}

// wantFullLocked decides whether the DAG should be full. In auto mode it is decided by the age
// of our own tip — which a foreign peer cannot move backwards. The worst that withholding
// blocks (an eclipse) causes is a one-off build of the full DAG; whoever does not have the RAM
// for it runs the node with -dag=light.
func (c *epochCache) wantFullLocked() bool {
	switch c.mode {
	case dagFull:
		return true
	case dagLight:
		return false
	}
	return c.syncing == nil || c.syncing()
}

// switchLocked moves every held set into the requested mode. To light it is instant (the cache
// stays), to full the dataset is generated out of the cache (seconds).
func (c *epochCache) switchLocked(full bool) {
	if c.full.Load() == full {
		return
	}
	c.full.Store(full)
	if full {
		log.Printf("DAG: switching to full (catching up on history)")
	} else {
		log.Printf("DAG: switching to light — the node is at the tip, the full DAG is not needed")
	}
	for _, s := range c.sets {
		c.convertLocked(s, full)
	}
	// Give the freed dataset (a gigabyte) back to the system right away, not whenever the GC remembers.
	if !full {
		debug.FreeOSMemory()
	}
}

// convertLocked moves one set into the requested mode, unless it is in it already (a retired epoch
// is light in a full node).
func (c *epochCache) convertLocked(s *epochSet, full bool) {
	if s.light() == !full {
		return
	}
	// RandomX follows the DAG: its dataset (2.1 GiB) is what makes a lane C share cost 5 ms
	// instead of 35 — the difference between a node keeping up with the shares and not.
	rx, pool, err := newRandomXSet(s.epoch, c.fastRandomX(full), c.threads)
	if err != nil {
		log.Printf("epoch %d stays as it was: %v", s.epoch, err)
		return
	}
	// The set's verifier changes only under c.mu, which we hold.
	v := s.verifier
	if full {
		v = v.Filled()
	} else {
		v = v.Lightened()
	}
	s.replace(v, rx, pool)
}

// forHeight returns the set for the epoch of a given height; when it does not have it, it
// builds it.
//
// Building costs seconds (the DAG + the RandomX Argon2d cache) and gigabytes. It runs outside the
// lock: the next epoch is built ahead while blocks and shares of the current one keep arriving,
// and under the lock every one of them would wait until the build is done. A caller whose epoch is
// missing waits for the build in progress instead of building the same thing twice.
func (c *epochCache) forHeight(height uint64) (*epochSet, error) {
	epoch := mh.EpochForHeight(height)
	for {
		c.mu.Lock()
		// After close an error is returned rather than a panic. The caller is a connection
		// goroutine and it is allowed to end on an error — `Close` does wait for them, but racing
		// with them is worse than one `if`.
		if c.closed {
			c.mu.Unlock()
			return nil, errEpochsClosed
		}
		c.switchLocked(c.wantFullLocked())
		if s, ok := c.sets[epoch]; ok {
			c.touchLocked(epoch)
			c.mu.Unlock()
			return s, nil
		}
		if c.building == nil {
			break // with the lock held
		}
		busy := c.building
		c.mu.Unlock()
		<-busy
	}
	done := make(chan struct{})
	c.building = done
	full := c.full.Load()
	c.mu.Unlock()

	s, err := c.build(epoch, full)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.building = nil
	close(done)
	if err != nil {
		return nil, err
	}
	if c.closed {
		s.close()
		return nil, errEpochsClosed
	}
	// The mode may have changed during the build.
	c.convertLocked(s, c.full.Load())
	c.sets[epoch] = s
	c.touchLocked(epoch)
	c.evictLocked()
	return s, nil
}

// build makes the set of an epoch. Called without c.mu.
func (c *epochCache) build(epoch uint64, full bool) (*epochSet, error) {
	began := time.Now()
	var v *mh.Verifier
	if full {
		log.Printf("building epoch %d (full DAG + RandomX dataset) — this will take a moment", epoch)
		v = mh.NewVerifier(epoch, c.profile)
	} else {
		log.Printf("building epoch %d (light: DAG cache + RandomX key)", epoch)
		v = mh.NewLightVerifier(epoch, c.profile)
	}
	rx, pool, err := newRandomXSet(epoch, c.fastRandomX(full), c.threads)
	if err != nil {
		v.Close()
		return nil, fmt.Errorf("epoch %d: %w", epoch, err)
	}
	log.Printf("epoch %d is ready (%v)", epoch, time.Since(began).Round(time.Millisecond))
	return &epochSet{epoch: epoch, verifier: v, rx: rx, pool: pool, single: c.threads <= 1}, nil
}

// retirable returns the full sets of the epochs a chain applied up to `height` is done with.
func (c *epochCache) retirable(height uint64) []*epochSet {
	if height < retireAfter {
		return nil
	}
	current := mh.EpochForHeight(height - retireAfter)
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []*epochSet
	for epoch, s := range c.sets {
		if epoch < current && !s.light() {
			out = append(out, s)
		}
	}
	return out
}

// retire makes a set light and gives its datasets back to the system.
//
// The light RandomX (its Argon2d cache, a fraction of a second) is made before the lock is taken,
// so the current epoch does not wait for it.
func (c *epochCache) retire(s *epochSet) {
	rx, pool, err := newRandomXSet(s.epoch, false, c.threads)
	if err != nil {
		log.Printf("⚠ epoch %d keeps its datasets: %v", s.epoch, err)
		return
	}
	c.mu.Lock()
	// Meanwhile the set may have been evicted, or switched to light with the whole node.
	if c.sets[s.epoch] != s || s.light() {
		c.mu.Unlock()
		pool.Close()
		rx.Close()
		return
	}
	s.replace(s.verifier.Lightened(), rx, pool)
	c.mu.Unlock()
	debug.FreeOSMemory()
	log.Printf("epoch %d is kept light from now on: its shares have expired, the datasets are freed", s.epoch)
}

// fastRandomX says whether RandomX gets its full dataset: with the full DAG, on a network whose
// DAG is the real one. The test profile (regtest, the tests) keeps the cache only — RandomX's
// dataset is 2.1 GiB on every network, and a test runs dozens of nodes.
func (c *epochCache) fastRandomX(full bool) bool {
	return full && c.profile != mh.TestProfile
}

// newRandomXSet builds lane C's RandomX for an epoch and a pool of up to `threads` hashers over
// it: with the full dataset (`fast`, 2.1 GiB, filled on every core) or with the cache only. The
// pool makes its first hasher now and the others when the load asks for them.
func newRandomXSet(epoch uint64, fast bool, threads int) (*mh.RandomX, *mh.HasherPool, error) {
	rx, err := mh.NewRandomX(epoch, fast)
	if err != nil {
		return nil, nil, err
	}
	pool, err := mh.NewHasherPool(rx, threads)
	if err != nil {
		rx.Close()
		return nil, nil, err
	}
	return rx, pool, nil
}

func (c *epochCache) touchLocked(epoch uint64) {
	for i, e := range c.order {
		if e == epoch {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
	c.order = append(c.order, epoch)
}

func (c *epochCache) evictLocked() {
	for len(c.order) > keepEpochs {
		old := c.order[0]
		c.order = c.order[1:]
		if s, ok := c.sets[old]; ok {
			delete(c.sets, old)
			// Freeing outside the cache lock would be nicer, but the set is no longer
			// reachable and `close` takes a mutex of its own, so no cycle arises here.
			s.close()
			log.Printf("epoch %d freed (keeping the %d most recent)", old, keepEpochs)
		}
	}
}

// warm builds an epoch ahead of time. Called when the tip approaches a boundary, so the node
// does not freeze for seconds at the turn exactly when new blocks are arriving.
func (c *epochCache) warm(height uint64) {
	if _, err := c.forHeight(height); err != nil {
		log.Printf("⚠ the epoch for height %d could not be prepared: %v", height, err)
	}
}

func (c *epochCache) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.sets {
		s.close()
	}
	c.sets = nil
	c.order = nil
	c.closed = true
}

// warmNextEpoch builds the next epoch ahead of time once the tip has come within warmAhead
// blocks of it. It is built in the background: on a block's hot path it would be a delay of
// seconds exactly when further blocks are arriving.
//
// Without this the node freezes for seconds at an epoch boundary, and since everybody is in the
// same position at the boundary, it looks like a stalled network.
func (n *Node) warmNextEpoch(height uint64) {
	next := mh.EpochForHeight(height + warmAhead)
	if next == mh.EpochForHeight(height) {
		return
	}
	n.mu.Lock()
	if n.warmedEpoch == next {
		n.mu.Unlock()
		return // already being built or already built
	}
	n.warmedEpoch = next
	n.mu.Unlock()

	target := next * mh.EpochBlocks
	log.Printf("epoch %d is approaching (tip %d) — building it ahead", next, height)
	n.goTracked(func() { n.epochs.warm(target) })
}

// retireEpochs frees the datasets of the epochs the applied chain is done with (retireAfter). In
// the background: a block is being applied.
func (n *Node) retireEpochs(height uint64) {
	sets := n.epochs.retirable(height)
	if len(sets) == 0 || !n.retiring.CompareAndSwap(false, true) {
		return
	}
	if !n.goTracked(func() {
		defer n.retiring.Store(false)
		for _, s := range sets {
			n.epochs.retire(s)
		}
	}) {
		n.retiring.Store(false)
	}
}

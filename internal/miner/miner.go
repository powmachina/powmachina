// Package miner is the PowMachina miner: lane C on the CPU (MachinaHash-C = RandomX v2) and lane G on
// the GPU (MachinaHash-G through the libpowm-cuda plugin), both at once in one process.
//
// The work is supplied by a Feed: solo against your own node (NodeFeed — gettemplate, the miner
// assembles the coinbase itself, submitblock) or stratum (StratumFeed — a node with a stratum port or a
// pool). The miner's core only hashes. The CPU calls `internal/mh` directly; the GPU kernel is a
// bit-exact port and the miner verifies it against `internal/mh` at every epoch — if it differed, it
// turns the card off (project rules 1 and 3: one implementation, and the GPU must be bit-exact).
package miner

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"math"
	"math/big"
	"math/rand/v2"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/work"
)

// GPU is a card the miner can use (gpu.Device implements it).
type GPU interface {
	SetEpoch(cache []uint32, datasetItems uint32, ops [16][3]uint8) error
	SetJob(header *[80]byte, target *[32]byte) error
	Search(start uint64) ([]uint64, uint64, error)
	Hash(header *[80]byte, nonce uint64) ([32]byte, error)
	Config() (threadsPerBlock, blocks int, perThread uint32)
	// Index is the card's device ordinal (the nvidia-smi index), for the logs. It is not the
	// position in the selection — with --gpu-devices 4 the one card is still device 4, not GPU 0.
	Index() int
	// Memory is the card's VRAM in bytes (0 if it could not be read). The epoch recovery uses it to
	// tell a card too small for a dataset from one that faulted building a dataset it has room for.
	Memory() uint64
}

// Feed supplies the work and submits the nonces found.
type Feed interface {
	// Run sends jobs through `set` (nil = there is no work for the lane right now) until quit is closed.
	Run(lanes []mh.Lane, set func(mh.Lane, *work.Job), quit <-chan struct{}) error
	// Submit sends a nonce found for a job. It returns whether the other side accepted it and whether it was a block.
	Submit(j *work.Job, nonce uint64) (accepted, block bool, err error)
}

// HashrateReporter is a Feed that can pass on how fast a lane is hashing (a stratum connection).
type HashrateReporter interface {
	ReportHashrate(lane mh.Lane, hps float64)
}

// Options are the miner's settings.
type Options struct {
	Params  chain.NetParams
	Threads int // CPU threads for lane C; 0 = DefaultThreads, <0 = the CPU does not mine
	// GPUs are the opened cards for lane G (empty = the GPU does not mine).
	GPUs []GPU
	// Light: RandomX without the 2 GiB dataset — orders of magnitude slower, only for weak machines and tests.
	Light bool
	// NoAffinity: do not pin the threads to cores.
	NoAffinity bool
	// LargePages: try large pages (on EPYC ~2× faster; vm.nr_hugepages is needed).
	LargePages bool
	// GPUDuty is the fraction of time the miner may keep the card busy (0 < duty ≤ 1; 0 = full speed).
	// It serves to share the card with other work — after every kernel launch it waits long enough for
	// the ratio of work to silence to match the given fraction.
	//
	// The card's memory is not freed by it: lane G's DAG has to stay loaded, otherwise it would be
	// rebuilt every round (seconds).
	GPUDuty float64
	Log     *log.Logger
}

// task is a job prepared for hashing (with the epoch's data for the GPU).
type task struct {
	job   *work.Job
	epoch *epochData
	// block is the block's own target, read from the header's bits: a job from a pool carries only the
	// share target, and the miner must never look for anything harder than a block.
	block [32]byte
	// base is where the devices start counting nonces for this task, drawn at random. A pool sends the
	// same header again whenever it changes the share target; started from zero each time, a miner
	// would search one stretch of nonces over and over, and a header that holds no block in that
	// stretch would never give one.
	base uint64
	// blockOut: a block of this task has gone past the pace (the main Run loop only). One block is all
	// a header can give; where every hash is a block (regtest, a chain at its first difficulty) the
	// ones after it are solutions like any other and keep to the pace.
	blockOut bool
}

// newTask reads the block target out of the job's header. A header whose bits do not decode leaves it
// zero, which only means the target is never capped.
func newTask(j *work.Job) *task {
	t := &task{job: j, base: rand.Uint64() >> 16}
	if block, err := chain.CompactToTarget(binary.LittleEndian.Uint32(j.PoW[72:76])); err == nil {
		t.block = block
	}
	return t
}

// target is what the devices compare a hash with: the job's target halved `tighten` times, but never
// harder than a block. Every hash that meets it meets the job's target too, so the other side accepts
// it as it would any other — and every hash that is a block still meets it.
func (t *task) target(tighten uint32) [32]byte {
	if tighten == 0 || !mh.MeetsTarget(&t.block, &t.job.Target) {
		return t.job.Target
	}
	n := new(big.Int).SetBytes(t.job.Target[:])
	n.Rsh(n, uint(tighten))
	if n.Cmp(new(big.Int).SetBytes(t.block[:])) < 0 {
		return t.block
	}
	var out [32]byte
	n.FillBytes(out[:])
	return out
}

// epochData is what the GPU needs to build the dataset, plus a reference verifier for checking.
type epochData struct {
	epoch  uint64
	cache  []uint32
	items  uint32
	ops    [16][3]uint8
	verify *mh.Verifier // light — only to check the card
}

// Miner mines lane C on the CPU and lane G on the GPU.
type Miner struct {
	opt   Options
	found chan found
	lanes map[mh.Lane]*lane

	mu       sync.Mutex // preparing epochs (setJob is called by the feed)
	rx       *mh.RandomX
	rxEpoch  uint64
	stop     chan struct{}
	wg       sync.WaitGroup
	gpuStop  chan struct{}
	gpuWG    sync.WaitGroup
	gpuFatal chan error // a card that has given up; it stops the whole miner (nil = no cards)
	epochG   *epochData
	// cardBad counts, per card, the nonces it found whose reference hash missed the target (checkCard).
	cardBad []atomic.Uint32

	// Accepted/Rejected: nonces submitted (blocks when solo, shares with stratum). Blocks: blocks.
	Accepted, Rejected, Blocks atomic.Uint64
	// Stale: nonces the other side did not take, found for a job that had been replaced by then.
	// They are late, not wrong, and are kept apart from Rejected.
	Stale atomic.Uint64
	// Dropped: solutions that were never sent because too many already waited for the other side's
	// answer (outboxShares). Blocks are never among them.
	Dropped atomic.Uint64
	// DeviceHashes: the hash count per device (index 0 = the CPU, 1… = the GPUs in order).
	DeviceHashes []atomic.Uint64
}

type lane struct {
	id  mh.Lane
	job atomic.Pointer[task]

	// recent are the lane's last tasks, the current one last. A solution for a task that has just
	// been replaced is still worth sending: a share counts for 8 blocks after its parent, and when
	// the job was only refreshed on the same tip its block is still a block. A card hands over what
	// it found when its launch ends, a quarter of a second after it began, so at every change of
	// job there is such a launch in flight.
	recentMu sync.Mutex
	recent   []*task

	// tighten is how many times the lane halves the target it was given (see retune).
	tighten atomic.Uint32

	// out is what the lane found and has not sent yet (see submitLoop).
	out outbox

	// the submission pace (the main Run loop only)
	lastTask *task
	tokens   float64
	tokensAt time.Time
	seen     int // solutions the devices handed over since seenAt
	seenAt   time.Time

	// the speed while there is work (the main Run loop only; see measure)
	lastHashes  uint64
	lastAt      time.Time
	hadWork     bool
	workHashes  uint64
	workSeconds float64
	reportedAt  time.Time
}

// laneTasks is how many tasks a lane remembers. A stratum server keeps the last 8 jobs of a lane and
// answers "stale" for anything older; the miner needs only those a device may still be working on.
const laneTasks = 4

// set makes t the lane's task. nil is no work at all — the connection is gone or the lane is paused —
// and then what was found for the tasks before has nowhere to go either: the lane forgets those
// tasks and empties its outbox. Sent later, what waited there would reach a new connection that
// never gave out the job, or no connection at all, and be counted as rejected. A solution that gets
// into the outbox just after is not sent either — submitLoop asks holds before it sends.
func (l *lane) set(t *task) {
	l.recentMu.Lock()
	if t == nil {
		l.recent = nil
		l.out.clear()
	} else {
		l.recent = append(l.recent, t)
		if len(l.recent) > laneTasks {
			l.recent = l.recent[len(l.recent)-laneTasks:]
		}
	}
	l.recentMu.Unlock()
	l.job.Store(t)
}

// rest takes the lane's task away for a while without the work being lost: the devices stop, and
// what was found for the last tasks is still sent. The other side is the same and knows those jobs.
func (l *lane) rest() { l.job.Store(nil) }

// holds tells whether t is the lane's task or one of the few before it.
func (l *lane) holds(t *task) bool {
	l.recentMu.Lock()
	defer l.recentMu.Unlock()
	for _, r := range l.recent {
		if r == t {
			return true
		}
	}
	return false
}

// measure adds up the hashes a lane did while it had a job and, every 30 s of the clock, returns
// the rate over that time. A lane the rotation rule keeps asleep for most of a minute still hashes
// at full speed in the rest of it — averaged over the whole minute it would look several times
// slower than the hardware is. Seconds without a job are therefore left out, and a stretch with
// under five seconds of work says nothing and is carried over.
func (l *lane) measure(now time.Time, hashes uint64) (float64, bool) {
	hasWork := l.job.Load() != nil
	if !l.lastAt.IsZero() && hasWork && l.hadWork && hashes >= l.lastHashes {
		l.workHashes += hashes - l.lastHashes
		l.workSeconds += now.Sub(l.lastAt).Seconds()
	}
	l.lastHashes, l.lastAt, l.hadWork = hashes, now, hasWork
	if l.reportedAt.IsZero() {
		l.reportedAt = now
	}
	if now.Sub(l.reportedAt) < 30*time.Second || l.workSeconds < 5 {
		return 0, false
	}
	rate := float64(l.workHashes) / l.workSeconds
	l.workHashes, l.workSeconds, l.reportedAt = 0, 0, now
	return rate, true
}

// The pace: what a lane submits per second at most, what it aims for when it has to tighten, and below
// what it loosens again.
const (
	paceLimit  = 2.0
	paceAim    = 1.0
	paceLoosen = 0.25
)

// retune keeps the devices from finding more than the lane may submit.
//
// A target that yields dozens of solutions a second (a pool that starts every connection at a low
// difficulty, or one that never raises it) cannot be handled by dropping whatever comes after the
// second one. The miner cannot tell a share from a block — the pool can — so the block would go the
// same way as the rest: at 47 solutions a second that is 96 % of the blocks found.
//
// So the lane looks for a harder target instead. What it stops finding are the worst hashes; what is
// left is the best of them, and a block is always among those. It returns the new number of halvings
// and whether it changed.
func (l *lane) retune(now time.Time) (uint32, bool) {
	cur := l.tighten.Load()
	dt := now.Sub(l.seenAt).Seconds()
	if l.seenAt.IsZero() || dt < 0 {
		l.seen, l.seenAt = 0, now
		return cur, false
	}
	if dt < 2 {
		return cur, false
	}
	rate := float64(l.seen) / dt
	next := cur
	switch {
	case rate > paceLimit:
		next = min(cur+uint32(math.Ceil(math.Log2(rate/paceAim))), 64)
	case dt < 10:
		return cur, false // too early to call it quiet
	case rate < paceLoosen && cur > 0:
		next = cur - 1
	}
	l.seen, l.seenAt = 0, now
	if next == cur {
		return cur, false
	}
	l.tighten.Store(next)
	return next, true
}

// allow is the pace of what a lane submits: the first solution of a new task always goes, the rest
// at paceLimit. A solution for a task already replaced is never "the first of a new one".
func (l *lane) allow(t *task) bool {
	now := time.Now()
	if t != l.lastTask && t == l.job.Load() {
		l.lastTask = t
		return true
	}
	l.tokens = min(4, l.tokens+now.Sub(l.tokensAt).Seconds()*2)
	l.tokensAt = now
	if l.tokens < 1 {
		return false
	}
	l.tokens--
	return true
}

// outbox holds the solutions of a lane between Run, which picks what is sent, and the lane's
// submitLoop, which sends it. Sending waits for the other side's answer — up to 30 s over stratum, and
// a solo block that does not get through is retried for seconds — and must hold up neither the other
// lane nor the devices.
type outbox struct {
	mu    sync.Mutex
	items []found
	wake  chan struct{} // one token: there is something to take
}

// outboxShares is how many solutions that are not blocks wait at most. At two a second it is a
// quarter of a minute of a server that does not answer; past that the newest are dropped.
const outboxShares = 32

// put queues a solution and tells whether it did. A block always goes in; a share only while there
// is room.
func (o *outbox) put(f found) bool {
	o.mu.Lock()
	if !f.block && len(o.items) >= outboxShares {
		o.mu.Unlock()
		return false
	}
	o.items = append(o.items, f)
	o.mu.Unlock()
	select {
	case o.wake <- struct{}{}:
	default:
	}
	return true
}

// clear drops everything that waits.
func (o *outbox) clear() {
	o.mu.Lock()
	o.items = nil
	o.mu.Unlock()
}

// take returns the next solution to send: the oldest block if there is one, else the oldest share.
func (o *outbox) take() (found, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.items) == 0 {
		return found{}, false
	}
	at := 0
	for i := range o.items {
		if o.items[i].block {
			at = i
			break
		}
	}
	f := o.items[at]
	o.items = append(o.items[:at], o.items[at+1:]...)
	return f, true
}

type found struct {
	t     *task
	nonce uint64
	// block: the device saw that the hash meets the block's target (the CPU has the hash in hand; a
	// card returns nonces only and is asked for the hash of each, see cardFoundBlock).
	block bool
	// card is the position of the card that found it in the selection, -1 for the CPU.
	card int
}

// rxLargePages is what RandomX takes in 2 MiB pages before the threads: the dataset (2,080 MiB =
// 1,040 pages) and the cache it is built from (256 MiB = 128). Each thread adds one, its scratchpad.
// the tip used to say 1280 + 64 per thread — 2,304 pages
// (4.5 GiB) for 16 threads where 1,184 (2.3 GiB) are used.
const rxLargePages = 1040 + 128

// DefaultThreads is a sensible number of lane C threads: RandomX needs ~2 MiB of L3 per thread, so more
// threads than L3/2 MiB only fight over the cache (typically an 8-core with 16 MB of L3: 8, not 16).
func DefaultThreads() int {
	n := runtime.NumCPU()
	if l3 := L3Bytes(); l3 > 0 {
		if byCache := int(l3 / (2 << 20)); byCache >= 1 && byCache < n {
			n = byCache
		}
	}
	return n
}

// New creates the miner.
func New(opt Options) *Miner {
	if opt.Threads == 0 {
		opt.Threads = DefaultThreads()
	}
	if opt.Log == nil {
		opt.Log = log.Default()
	}
	m := &Miner{opt: opt, found: make(chan found, 256), lanes: map[mh.Lane]*lane{},
		DeviceHashes: make([]atomic.Uint64, 1+len(opt.GPUs)), cardBad: make([]atomic.Uint32, len(opt.GPUs))}
	if opt.Threads > 0 {
		m.lanes[mh.LaneC] = &lane{id: mh.LaneC}
	}
	if len(opt.GPUs) > 0 {
		m.lanes[mh.LaneG] = &lane{id: mh.LaneG}
	}
	for _, l := range m.lanes {
		l.out.wake = make(chan struct{}, 1)
	}
	return m
}

// Lanes are the lanes the miner has devices for.
func (m *Miner) Lanes() []mh.Lane {
	var out []mh.Lane
	for _, id := range []mh.Lane{mh.LaneC, mh.LaneG} {
		if m.lanes[id] != nil {
			out = append(out, id)
		}
	}
	return out
}

// laneHashes is the number of hashes a lane's devices have done: the CPU for lane C, the cards for G.
func (m *Miner) laneHashes(id mh.Lane) uint64 {
	if id == mh.LaneC {
		return m.DeviceHashes[0].Load()
	}
	var n uint64
	for i := 1; i < len(m.DeviceHashes); i++ {
		n += m.DeviceHashes[i].Load()
	}
	return n
}

// Hashes is the number of hashes since the start (every device).
func (m *Miner) Hashes() uint64 {
	var n uint64
	for i := range m.DeviceHashes {
		n += m.DeviceHashes[i].Load()
	}
	return n
}

// Run mines with the work from `feed` until `quit` is closed.
func (m *Miner) Run(feed Feed, quit <-chan struct{}) error {
	if len(m.lanes) == 0 {
		return errors.New("miner: no CPU threads and no GPU — nothing to mine with")
	}
	defer m.close()
	if len(m.opt.GPUs) > 0 {
		m.startGPUs()
	}
	feedErr := make(chan error, 1)
	go func() { feedErr <- feed.Run(m.Lanes(), m.setJob, quit) }()
	tune := time.NewTicker(time.Second)
	defer tune.Stop()
	reporter, _ := feed.(HashrateReporter)
	// Every lane sends what it found by itself. The senders are stopped and waited for before Run
	// returns, so that nothing of the miner goes on submitting after it.
	var senders sync.WaitGroup
	stopSenders := make(chan struct{})
	defer func() {
		close(stopSenders)
		senders.Wait()
	}()
	for _, l := range m.lanes {
		senders.Add(1)
		go m.submitLoop(l, feed, stopSenders, &senders)
	}
	for {
		select {
		case now := <-tune.C:
			for _, l := range m.lanes {
				if n, changed := l.retune(now); changed {
					m.opt.Log.Printf("lane %s: looking for a target %d× harder than asked, so that nothing found has to be dropped", l.id, uint64(1)<<min(n, 63))
				}
				if rate, ok := l.measure(now, m.laneHashes(l.id)); ok && reporter != nil {
					go reporter.ReportHashrate(l.id, rate) // a slow connection must not hold up the loop
				}
			}
		case <-quit:
			// Wait for the feed to finish. Otherwise `defer m.close()` runs alongside `setJob` from
			// the feed and overwrites its RandomX under its hands (found with -race).
			<-feedErr
			return nil
		case err := <-feedErr:
			return err
		case err := <-m.gpuFatal:
			// A card is stuck and cannot recover inside the process; stop so a supervisor restarts
			// the miner with a clean GPU state. nil when there are no cards — that case never fires.
			return err
		case f := <-m.found:
			l := m.lanes[f.t.job.Lane]
			if l == nil || !l.holds(f.t) {
				continue // the job is long gone, or there is no work at all
			}
			// A target that is already the block's cannot be tightened (task.target): what is found at
			// it says nothing about the pace, and counting it only talks of "2^63× harder".
			if tgt := f.t.target(l.tighten.Load()); tgt != f.t.block {
				l.seen++
			}
			// The first solution of a new job always goes (it may be a block), and so does one the
			// device knows to be a block; further ones from the same job at most 2 per second per lane
			// — at a low difficulty a card finds dozens of them per launch and the server would refuse
			// them anyway. This is only the stopgap for the seconds until retune has tightened the
			// target: past that the devices do not find more than the lane sends.
			if !l.allow(f.t) && (!f.block || f.t.blockOut) {
				continue
			}
			if f.block {
				f.t.blockOut = true
			}
			if !l.out.put(f) {
				m.Dropped.Add(1)
			}
		}
	}
}

// submitLoop sends what Run put into the lane's outbox, one solution after the other, until stop is
// closed. A card's nonce is checked against the reference first (checkCard). What is still waiting
// when the miner stops is not sent, and neither is a solution for a task the lane no longer holds:
// its work was taken away, or the task fell out of the last few, while the solution waited.
func (m *Miner) submitLoop(l *lane, feed Feed, stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	var checker *mh.Hasher
	if l.id == mh.LaneG {
		checker = mh.NewHasher() // for checkCard only, so no RandomX
		defer checker.Close()
	}
	for {
		select {
		case <-stop:
			return
		default:
		}
		f, ok := l.out.take()
		if !ok {
			select {
			case <-stop:
				return
			case <-l.out.wake:
			}
			continue
		}
		if !l.holds(f.t) {
			continue
		}
		if f.card >= 0 && !m.checkCard(f, checker) {
			continue
		}
		ok, block, err := feed.Submit(f.t.job, f.nonce)
		switch {
		case err != nil:
			m.Rejected.Add(1)
			m.opt.Log.Printf("lane %s: submit failed: %v", f.t.job.Lane, err)
		case !ok && l.job.Load() != f.t:
			// Late: the job was replaced before the answer came, and the other side says it no
			// longer takes work for it. Nothing is wrong with the device.
			m.Stale.Add(1)
		case !ok:
			m.Rejected.Add(1)
		default:
			m.Accepted.Add(1)
			if block {
				m.Blocks.Add(1)
			}
		}
	}
}

func (m *Miner) close() {
	// Stop the threads and the cards first — they take the lock themselves, so we must not hold it here.
	m.stopWorkers()
	m.stopGPUs()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rx != nil {
		m.rx.Close()
		m.rx = nil
	}
}

// setJob prepares a job (the RandomX epoch for the CPU, the cache for the GPU) and gives it to the devices.
func (m *Miner) setJob(id mh.Lane, j *work.Job) {
	l := m.lanes[id]
	if l == nil {
		return
	}
	if j == nil {
		l.set(nil)
		return
	}
	// The epoch comes with the job, from whoever sent it, and everything below is built for it.
	if !mh.ValidEpoch(j.Epoch) {
		m.opt.Log.Printf("lane %s: a job for epoch %d, which no chain can reach — ignored", id, j.Epoch)
		l.set(nil)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t := newTask(j)
	if id == mh.LaneG {
		if m.epochG == nil || m.epochG.epoch != j.Epoch {
			m.opt.Log.Printf("lane G: preparing epoch %d cache…", j.Epoch)
			m.epochG = newEpochData(j.Epoch, m.opt.Params.DagProfile)
		}
		t.epoch = m.epochG
		l.set(t)
		return
	}
	if m.rx == nil || m.rxEpoch != j.Epoch {
		// A new epoch stops the threads while RandomX is rebuilt, up to a minute. Nothing happened
		// to the jobs before it: a block or a share found for one in the last moment, or still
		// waiting for the answer to the one before it, goes out as after any other change of job.
		l.rest()
		m.stopWorkers()
		if m.rx != nil {
			m.rx.Close()
			m.rx = nil
		}
		mode := "fast (2 GiB dataset)"
		if m.opt.Light {
			mode = "light"
		}
		m.opt.Log.Printf("lane C: preparing RandomX for epoch %d, %s…", j.Epoch, mode)
		start := time.Now()
		rx, err := mh.NewRandomXForMiner(j.Epoch, !m.opt.Light, false, m.opt.LargePages)
		if err != nil {
			m.opt.Log.Printf("lane C: RandomX: %v — CPU mining paused", err)
			return
		}
		m.rx, m.rxEpoch = rx, j.Epoch
		m.opt.Log.Printf("lane C: RandomX ready in %v (large pages: %v), %d threads",
			time.Since(start).Round(time.Millisecond), rx.UsesLargePages(), m.opt.Threads)
		if m.opt.LargePages && !rx.UsesLargePages() && !m.opt.Light {
			if tip := hugepagesTip(rxLargePages + m.opt.Threads); tip != "" {
				m.opt.Log.Printf("lane C: tip — large pages make RandomX up to 2× faster: %s", tip)
			}
		}
		l.set(t)
		m.startWorkers()
		return
	}
	l.set(t)
}

func newEpochData(epoch uint64, profile mh.DagProfile) *epochData {
	p := profile.Params(epoch)
	c := mh.BuildCache(p)
	return &epochData{epoch: epoch, cache: c.Words(), items: uint32(p.DatasetItems()),
		ops: mh.NewRandMath(epoch).OpsRaw(), verify: mh.NewLightVerifierFrom(epoch, c)}
}

func (m *Miner) startWorkers() {
	m.stop = make(chan struct{})
	order := CoreOrder()
	plain := 0
	for i := range m.opt.Threads {
		h, err := mh.NewHasherWithRandomX(m.rx)
		if err != nil {
			m.opt.Log.Printf("thread %d: %v", i, err)
			continue
		}
		if m.rx.UsesLargePages() && !h.UsesLargePages() {
			plain++
		}
		cpu := -1
		if !m.opt.NoAffinity {
			cpu = threadCPU(order, i)
		}
		m.wg.Add(1)
		go m.work(uint64(i), uint64(m.opt.Threads), h, cpu)
	}
	if plain > 0 {
		m.opt.Log.Printf("lane C: %d of %d threads have their scratchpad in ordinary pages — the reserved large pages ran out (%s)",
			plain, m.opt.Threads, hugepagesTip(plain))
	}
}

// threadCPU is the CPU thread i is pinned to: the CPUs in their order, and round again when there
// are more threads than CPUs the miner may use. -1 = none to pin to.
func threadCPU(order []int, i int) int {
	if len(order) == 0 {
		return -1
	}
	return order[i%len(order)]
}

func (m *Miner) stopWorkers() {
	if m.stop == nil {
		return
	}
	close(m.stop)
	m.wg.Wait()
	m.stop = nil
}

// send hands a solution to Run. stop is what ends the device that found it (the threads and the cards
// have one each).
func (m *Miner) send(t *task, nonce uint64, block bool, card int, stop <-chan struct{}) {
	if block && !mh.MeetsTarget(&t.block, &t.job.Target) {
		block = false // a job whose target is already the block's: every solution is one, none is special
	}
	if block {
		select { // a block waits for its turn, it is never dropped
		case m.found <- found{t, nonce, true, card}:
		case <-stop:
		}
		return
	}
	select {
	case m.found <- found{t, nonce, false, card}:
	default: // the queue is full — the share is dropped, the miner does not wait
	}
}

// work hashes the nonces i, i+n, i+2n… of lane C's current job. It checks the job every `batch` hashes
// or every `batchTime`, whichever comes first: at ~1–2 ms per hash per thread the count would do, but
// light RandomX takes ~20 ms a hash, and 256 of those are five seconds on a job that is gone.
//
// The hashing is pipelined (RandomX calculate_hash_first/next): while the hash of nonce n is finishing,
// RandomX is already preparing n+stride. The thread is pinned to a core (cpu ≥ 0).
func (m *Miner) work(start, stride uint64, h *mh.Hasher, cpu int) {
	defer m.wg.Done()
	defer h.Close()
	if cpu >= 0 {
		pin(cpu)
		defer runtime.UnlockOSThread()
	}
	const batch = 256
	const batchTime = 100 * time.Millisecond
	l := m.lanes[mh.LaneC]
	for {
		select {
		case <-m.stop:
			return
		default:
		}
		t := l.job.Load()
		if t == nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		hdr := t.job.PoW
		pipe, err := h.PipeLaneC(&hdr)
		if err != nil {
			m.opt.Log.Printf("hash: %v", err)
			return
		}
		nonce := start + t.base/stride*stride // a multiple of the stride keeps the threads apart
		pipe.Start(nonce)
		var out [32]byte
		for l.job.Load() == t {
			target := t.target(l.tighten.Load())
			began, done := time.Now(), uint64(0)
			for done < batch {
				pipe.Next(nonce+stride, &out) // the hash of `nonce`, starts the next one
				if mh.MeetsTarget(&out, &target) {
					m.send(t, nonce, mh.MeetsTarget(&out, &t.block), -1, m.stop)
				}
				nonce += stride
				done++
				if time.Since(began) >= batchTime {
					break
				}
			}
			m.DeviceHashes[0].Add(done)
			select {
			case <-m.stop:
				return
			default:
			}
		}
	}
}

func (m *Miner) startGPUs() {
	m.gpuStop = make(chan struct{})
	// Buffered by the number of cards: a card sends here at most once and then returns, so no
	// send can block even if Run has already stopped reading.
	m.gpuFatal = make(chan error, len(m.opt.GPUs))
	for i, g := range m.opt.GPUs {
		m.gpuWG.Add(1)
		go m.gpuWork(i, g)
	}
}

func (m *Miner) stopGPUs() {
	if m.gpuStop == nil {
		return
	}
	close(m.gpuStop)
	m.gpuWG.Wait()
	m.gpuStop = nil
}

// gpuEpochRetry is how long a card waits before it tries again an epoch it could not be set up for.
// A card that was short of memory for a moment comes back by itself; one that computes wrong hashes
// fails the check again and stays idle.
var gpuEpochRetry = time.Minute

// gpuMaxConsecFail is how many CUDA errors in a row on one card (with no launch succeeding in
// between) count as a stuck lane G. A single failed launch recovers and the count resets; a sticky
// fault — an illegal address under WDDM, say — makes every later CUDA call fail, and that cannot be
// cleared inside the process: the device would have to be reset process-wide, taking the other cards
// with it. So past this many in a row the miner stops with a non-zero exit and lets a supervisor
// restart it with a clean GPU state, instead of logging the same error every second at 0 H/s while
// lane C mines on and nothing notices. A var so a test can lower it.
var gpuMaxConsecFail = 30

// gpuMaxEpochFail is how many times a card may fail to build an epoch whose dataset fits its memory
// before it is given up on. A card merely too small for an epoch sits it out forever instead (a
// restart would not help); a card that cannot build a dataset it has room for is stuck, and only a
// supervisor restart brings it back.
var gpuMaxEpochFail = 3

// gpuGaveUp records that a card has failed gpuMaxConsecFail times in a row and, at the threshold,
// tells Run to stop the whole miner. It returns true when the caller should give up on the card.
func (m *Miner) gpuGaveUp(dev, n int, err error) bool {
	if n < gpuMaxConsecFail {
		return false
	}
	select {
	case m.gpuFatal <- fmt.Errorf("GPU %d: %d GPU failures in a row (last: %v) — lane G is stuck and cannot recover in-process; exiting so a supervisor can restart the miner", dev, n, err):
	default:
	}
	return true
}

// gpuWork serves one card: on a new epoch it builds the dataset and verifies the card against
// internal/mh, on a new job it uploads the header and searches. The cards split the nonces by their top bits.
func (m *Miner) gpuWork(idx int, g GPU) {
	defer m.gpuWG.Done()
	l := m.lanes[mh.LaneG]
	dev := g.Index() // the device ordinal, for the logs; idx is the position in the selection
	var epoch *epochData
	var cur *task
	var curTighten uint32
	var curTarget [32]byte // what the card compares with: cur's target, tightened
	var nonce uint64
	var consecFail int // CUDA errors in a row (reset by any successful launch)
	var epochFail int  // failures to build an epoch that fits the card, in a row (reset by a success)
	// failed is the epoch the card could not be set up for, and failedAt when.
	var failed *epochData
	var failedAt time.Time
	for {
		select {
		case <-m.gpuStop:
			return
		default:
		}
		if m.cardBad[idx].Load() >= gpuMaxBadShares {
			return // checkCard switched it off and said why
		}
		t := l.job.Load()
		if t == nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if t.epoch != epoch {
			if t.epoch == failed && time.Since(failedAt) < gpuEpochRetry {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			start := time.Now()
			err := g.SetEpoch(t.epoch.cache, t.epoch.items, t.epoch.ops)
			if err == nil {
				err = verifyGPU(g, t.job, t.epoch.verify)
			}
			if err != nil {
				// Two reasons SetEpoch can fail, told apart by whether the epoch's dataset fits the
				// card (its items, plus an eighth for the cache and scratch). If it does not fit, the
				// card is simply too small for this epoch: it sits the epoch out and comes back for one
				// it can hold — a restart would not change that — so it is not given up on, the same as
				// before. If the dataset fits and the build still fails, the card is faulted (the
				// sticky CUDA state no in-process retry clears), and after gpuMaxEpochFail attempts it
				// gives up so a supervisor can restart the miner. A card whose memory is unknown (0) is
				// treated as too small, so an unreadable card is never restart-looped.
				needBytes := uint64(t.epoch.items) * mh.DagItemBytes
				if mem := g.Memory(); mem != 0 && needBytes+needBytes/8 <= mem {
					epochFail++
					m.opt.Log.Printf("GPU %d: %v — epoch %d fits the card (%d/%d MiB) but would not build; attempt %d of %d",
						dev, err, t.epoch.epoch, needBytes>>20, mem>>20, epochFail, gpuMaxEpochFail)
					failed, failedAt, epoch, cur = t.epoch, time.Now(), nil, nil
					if epochFail >= gpuMaxEpochFail {
						select {
						case m.gpuFatal <- fmt.Errorf("GPU %d: epoch %d would not build %d times though its dataset fits the card (last: %v) — lane G is stuck and cannot recover in-process; exiting so a supervisor can restart the miner", dev, t.epoch.epoch, epochFail, err):
						default:
						}
						return
					}
					continue
				}
				// Too small for this epoch (or its memory is unknown): sit it out, do not give up.
				m.opt.Log.Printf("GPU %d: %v — the card does not mine epoch %d; it tries again with another epoch or in %v",
					dev, err, t.epoch.epoch, gpuEpochRetry)
				failed, failedAt, epoch, cur = t.epoch, time.Now(), nil, nil
				continue
			}
			failed = nil
			epochFail = 0
			tpb, blocks, pt := g.Config()
			m.opt.Log.Printf("GPU %d: epoch %d DAG built and verified against the reference in %v (grid %d×%d, %d per thread)",
				dev, t.epoch.epoch, time.Since(start).Round(time.Millisecond), blocks, tpb, pt)
			epoch, cur = t.epoch, nil
		}
		if tighten := l.tighten.Load(); t != cur || tighten != curTighten {
			hdr, target := t.job.PoW, t.target(tighten)
			if err := g.SetJob(&hdr, &target); err != nil {
				consecFail++
				m.opt.Log.Printf("GPU %d: %v", dev, err)
				if m.gpuGaveUp(dev, consecFail, err) {
					return
				}
				time.Sleep(time.Second)
				continue
			}
			if t != cur {
				nonce = uint64(idx)<<56 + t.base // a new target on the same job carries on where it was
			}
			cur, curTighten, curTarget = t, tighten, target
		}
		started := time.Now()
		nonces, hashes, err := g.Search(nonce)
		if err != nil {
			consecFail++
			m.opt.Log.Printf("GPU %d: %v", dev, err)
			if m.gpuGaveUp(dev, consecFail, err) {
				return
			}
			time.Sleep(time.Second)
			continue
		}
		took := time.Since(started)
		if err := checkLaunch(nonce, hashes, nonces, took); err != nil {
			// Nothing from this launch is sent and its hashes are not counted: a card in this
			// state hands back the same stale results over and over, and the pool refuses them all.
			consecFail++
			m.opt.Log.Printf("GPU %d: %v — the launch is discarded", dev, err)
			if m.gpuGaveUp(dev, consecFail, err) {
				return
			}
			time.Sleep(time.Second)
			continue
		}
		consecFail = 0
		if pause := dutyPause(took, m.opt.GPUDuty); pause > 0 {
			select {
			case <-m.gpuStop:
				return
			case <-time.After(pause):
			}
		}
		nonce += hashes
		m.DeviceHashes[1+idx].Add(hashes)
		for _, n := range nonces {
			m.send(cur, n, cardFoundBlock(g, cur, &curTarget, n), idx, m.gpuStop)
		}
	}
}

// cardFoundBlock tells whether a nonce a card found is a block. A card returns nonces, not hashes, and
// Run lets through only a couple of solutions a second unless it is told one is a block — so without
// this a block found among a flood of shares (a pool's easy starting target, in the seconds before
// retune has tightened it) could be among the dropped. The card is asked for the hash of each nonce it
// found: one hash, against the hundreds of thousands of the launch. What it says only decides whether
// the nonce may be dropped; before anything is submitted the nonce is still checked against
// internal/mh (checkCard).
func cardFoundBlock(g GPU, t *task, target *[32]byte, nonce uint64) bool {
	if *target == t.block {
		return true // the card looked for nothing easier than a block
	}
	hdr := t.job.PoW
	hash, err := g.Hash(&hdr, nonce)
	if err != nil {
		return true // the card cannot say; then it is not for the miner to drop it
	}
	return mh.MeetsTarget(&hash, &t.block)
}

// gpuMaxRate is a speed no card reaches on lane G (H/s) — hundreds of times the fastest one today. A
// launch that reports more did not run: its hashes and results are not real.
const gpuMaxRate = 1e9

// checkLaunch rejects the result of a launch that cannot be true: more hashes than the time allows, or
// a found nonce outside the range the launch searched [start, start+hashes) or found twice. That is
// what a card does after it lost its work in the middle (a launch that ran for minutes and was reset
// by the driver, say): every following launch returns at once with the results of an old one. On an
// RX 6800 that showed as 13 935 MH/s and a stream of "duplicate share".
func checkLaunch(start, hashes uint64, nonces []uint64, took time.Duration) error {
	if float64(hashes) > gpuMaxRate*took.Seconds() {
		return fmt.Errorf("the card reports %d hashes in %v, faster than any card can", hashes, took)
	}
	seen := make(map[uint64]bool, len(nonces))
	for _, n := range nonces {
		if n-start >= hashes { // unsigned: also n < start
			return fmt.Errorf("the card returned nonce %#x outside the searched range %#x+%d", n, start, hashes)
		}
		if seen[n] {
			return fmt.Errorf("the card returned nonce %#x twice in one launch", n)
		}
		seen[n] = true
	}
	return nil
}

// dutyPause returns how long the miner should wait after a kernel launch so that it keeps the card busy
// only for the given fraction of the time.
//
// With a duty of 0.2 and a kernel 10 ms long it waits 40 ms — the card is then free for other work 80 %
// of the time. It is the only way to share a card: a kernel cannot be "slowed down", it can only be
// launched less often.
func dutyPause(work time.Duration, duty float64) time.Duration {
	if duty <= 0 || duty >= 1 || work <= 0 {
		return 0
	}
	return time.Duration(float64(work) * (1 - duty) / duty)
}

// verifyGPU compares the card's hash with the reference from internal/mh. A difference of one bit =
// blocks the network will refuse; such a card must not mine.
func verifyGPU(g GPU, j *work.Job, v *mh.Verifier) error {
	h := mh.NewHasher()
	defer h.Close()
	for _, nonce := range []uint64{0, 1, 0xdeadbeefcafe} {
		hdr := j.PoW
		got, err := g.Hash(&hdr, nonce)
		if err != nil {
			return err
		}
		want, err := h.Hash(v, &hdr, nonce, mh.LaneG)
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("GPU hash differs from the reference for nonce %d (GPU %x, reference %x) — driver or build problem", nonce, got[:8], want[:8])
		}
	}
	return nil
}

// gpuMaxBadShares is how many found nonces a card may get wrong before it is switched off. A card
// that computes MachinaHash right never gets one wrong — the kernel is bit-exact with internal/mh — so
// every miss is the hardware: an undervolt or overclock the card does not hold. One RX 6800 on a
// mining tune (~1.25 GHz, ~80 W) passed the 500 test vectors once and failed 50 and 59 of them in two
// other runs, while its twin at stock clocks passed every time.
var gpuMaxBadShares uint32 = 3

// checkCard recomputes, with internal/mh, the hash of a nonce a card found and tells whether it meets
// the job's target; a nonce that does not is not sent. The card is checked at every epoch (verifyGPU),
// but a card that is wrong only now and then passes that and then sends shares the other side
// refuses ("low difficulty share") — and, mining solo, it could hand the node a block that is not
// one. The light verifier costs ~0.1 s per lane G hash; at most ~2 nonces a second per lane come this
// far (lane.allow), so it takes a fraction of one core, and it runs in the lane's submitLoop, where
// it holds up nothing but the nonce it checks. The CPU's nonces need no check: they are already
// hashed by internal/mh.
func (m *Miner) checkCard(f found, h *mh.Hasher) bool {
	if m.cardBad[f.card].Load() >= gpuMaxBadShares {
		return false // switched off; what it found before that is not checked any more
	}
	hdr := f.t.job.PoW
	hash, err := h.Hash(f.t.epoch.verify, &hdr, f.nonce, mh.LaneG)
	dev := m.opt.GPUs[f.card].Index()
	if err != nil {
		m.opt.Log.Printf("GPU %d: could not check a nonce it found (%v) — not sent", dev, err)
		return false
	}
	if mh.MeetsTarget(&hash, &f.t.job.Target) {
		return true
	}
	n := m.cardBad[f.card].Add(1)
	m.opt.Log.Printf("GPU %d: nonce %d does not meet the target by the reference hash — not sent (%d of %d allowed)",
		dev, f.nonce, n, gpuMaxBadShares)
	if n == gpuMaxBadShares {
		m.opt.Log.Printf("GPU %d: switched off — it computes wrong hashes; that is the card, not the miner: "+
			"take back any undervolt or overclock, then restart the miner", dev)
	}
	return false
}

// Benchmark hashes for `d` on a fake job (the target is never met) and returns the hash count per device
// (0 = the CPU, 1… = the GPUs). Without a node — for comparing machines and settings.
func Benchmark(opt Options, d time.Duration) ([]uint64, error) {
	m := New(opt)
	defer m.close()
	if len(opt.GPUs) > 0 {
		m.startGPUs()
	}
	for _, id := range m.Lanes() {
		j := &work.Job{Lane: id} // a zero target — nothing meets it
		j.PoW[0] = 1
		m.setJob(id, j)
	}
	active := func(i int) bool { return (i == 0 && m.rx != nil) || (i > 0 && m.lanes[mh.LaneG] != nil) }
	deadline := time.Now().Add(2 * time.Minute)
	for {
		ready := true
		for i := range m.DeviceHashes {
			if active(i) && m.DeviceHashes[i].Load() == 0 {
				ready = false
			}
		}
		if ready || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	before := make([]uint64, len(m.DeviceHashes))
	for i := range before {
		before[i] = m.DeviceHashes[i].Load()
	}
	time.Sleep(d)
	out := make([]uint64, len(m.DeviceHashes))
	for i := range out {
		out[i] = m.DeviceHashes[i].Load() - before[i]
	}
	return out, nil
}

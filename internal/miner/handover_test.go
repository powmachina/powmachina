package miner

import (
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"testing"
	"time"

	"powmachina/internal/address"
	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/stratum"
	"powmachina/internal/work"
)

// handFeed is a feed the test drives by hand: it gives the miner the jobs the test chooses, when it
// chooses, and records what comes back. answer, when set, decides what Submit says.
type handFeed struct {
	ready  chan struct{} // closed once the miner has handed over its `set`
	set    func(mh.Lane, *work.Job)
	answer func(j *work.Job, nonce uint64) (bool, bool, error)

	mu  sync.Mutex
	got []handed
}

type handed struct {
	job   *work.Job
	nonce uint64
	at    time.Time
}

func newHandFeed() *handFeed { return &handFeed{ready: make(chan struct{})} }

func (f *handFeed) Run(lanes []mh.Lane, set func(mh.Lane, *work.Job), quit <-chan struct{}) error {
	f.set = set
	close(f.ready)
	<-quit
	return nil
}

func (f *handFeed) Submit(j *work.Job, nonce uint64) (bool, bool, error) {
	f.mu.Lock()
	f.got = append(f.got, handed{j, nonce, time.Now()})
	f.mu.Unlock()
	if f.answer != nil {
		return f.answer(j, nonce)
	}
	return true, false, nil
}

// sent returns what was submitted for the job so far.
func (f *handFeed) sent(j *work.Job) []handed {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []handed
	for _, h := range f.got {
		if h.job == j {
			out = append(out, h)
		}
	}
	return out
}

// testJob is a job on a header of its own. easy: every hash meets its target; otherwise none does.
func testJob(lane mh.Lane, id string, easy bool) *work.Job {
	j := &work.Job{ID: id, Lane: lane, Height: 1}
	copy(j.PoW[:], id)
	if easy {
		for i := range j.Target {
			j.Target[i] = 0xff
		}
	}
	return j
}

// A thread on light RandomX (~20 ms a hash) must not finish 256 hashes of a job that is gone before
// it looks for the new one: that was five seconds of every job change. It leaves after a tenth of a
// second of work, so the first hashes it reports are a handful, and the new job has its first
// solution well within a second.
func TestSlowThreadNoticesANewJobSoon(t *testing.T) {
	feed := newHandFeed()
	m := New(Options{Params: chain.RegTest, Threads: 1, Light: true, NoAffinity: true, Log: log.New(io.Discard, "", 0)})
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- m.Run(feed, quit) }()
	defer func() { close(quit); <-done }()
	<-feed.ready

	feed.set(mh.LaneC, testJob(mh.LaneC, "dead", false))
	var first uint64
	for deadline := time.Now().Add(time.Minute); first == 0; first = m.DeviceHashes[0].Load() {
		if time.Now().After(deadline) {
			t.Fatal("the thread never hashed")
		}
		time.Sleep(time.Millisecond)
	}
	if first >= 256 {
		t.Fatalf("the thread reported its first %d hashes at once — it looked up after a full batch, not after 100 ms", first)
	}

	next := testJob(mh.LaneC, "next", true)
	swapped := time.Now()
	feed.set(mh.LaneC, next)
	for deadline := swapped.Add(30 * time.Second); len(feed.sent(next)) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("nothing was found for the new job")
		}
		time.Sleep(time.Millisecond)
	}
	if took := feed.sent(next)[0].at.Sub(swapped); took > 2*time.Second {
		t.Fatalf("the first solution of the new job came after %v", took)
	}
}

// idleMiner is a miner with both lanes and devices that do nothing: lane C's threads are never
// started (no job comes through setJob) and the card sits its epoch out. The test plays the devices
// itself, by handing Run the solutions.
func idleMiner(t *testing.T, feed Feed) (m *Miner, stop func()) {
	t.Helper()
	m = New(Options{Params: chain.RegTest, Threads: 1, Light: true, NoAffinity: true,
		GPUs: []GPU{newPickyGPU(0)}, Log: log.New(io.Discard, "", 0)})
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- m.Run(feed, quit) }()
	return m, func() { close(quit); <-done }
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(time.Millisecond)
	}
}

// A submit waits for the other side's answer, and a pool may take its time. Meanwhile the other lane
// goes on submitting, and what the slow lane finds waits in order — a block ahead of the shares.
func TestSlowSubmitHoldsUpOnlyItsOwnLane(t *testing.T) {
	feed := newHandFeed()
	release := make(chan struct{})
	feed.answer = func(j *work.Job, nonce uint64) (bool, bool, error) {
		if j.Lane == mh.LaneG && nonce == 1 {
			<-release // the first lane G submit hangs
		}
		return true, j.Lane == mh.LaneG && nonce == 4, nil
	}
	m, stop := idleMiner(t, feed)
	defer stop()
	<-feed.ready

	jc, jg := testJob(mh.LaneC, "c", true), testJob(mh.LaneG, "g", true)
	binary.LittleEndian.PutUint32(jg.PoW[72:76], 0x2003ffff) // lane G's job has a block target of its own
	tc := newTask(jc)
	m.lanes[mh.LaneC].set(tc)
	// Lane G's job goes the way a feed gives it, so that its task has an epoch: the card reads it,
	// finds it one it cannot hold and sits it out. A task without an epoch sent the card searching
	// with no dataset at all.
	feed.set(mh.LaneG, jg)
	tg := m.lanes[mh.LaneG].job.Load()

	m.found <- found{tg, 1, false, -1}
	waitUntil(t, "lane G's first solution was not submitted", func() bool { return len(feed.sent(jg)) == 1 })
	m.found <- found{tg, 2, false, -1}
	m.found <- found{tg, 3, false, -1}
	m.found <- found{tg, 4, true, -1}
	m.found <- found{tc, 7, false, -1}
	waitUntil(t, "lane C waited for lane G's submit", func() bool { return len(feed.sent(jc)) == 1 })
	if n := len(feed.sent(jg)); n != 1 {
		t.Fatalf("lane G submitted %d solutions while its first was unanswered — they must go one after the other", n)
	}
	// Run has taken everything it was given (the lane C solution came last), so lane G's three wait.
	close(release)
	waitUntil(t, "lane G did not send the rest", func() bool { return len(feed.sent(jg)) == 4 })
	var order []uint64
	for _, s := range feed.sent(jg) {
		order = append(order, s.nonce)
	}
	if order[1] != 4 || order[2] != 2 || order[3] != 3 {
		t.Fatalf("lane G sent %v — the block (4) goes first, the shares in the order found", order)
	}
	waitUntil(t, "the answers were not counted", func() bool { return m.Accepted.Load() == 5 && m.Blocks.Load() == 1 })
}

// Shares that cannot be sent do not pile up without end; blocks are never among the dropped.
func TestOutboxDropsSharesNotBlocks(t *testing.T) {
	o := outbox{wake: make(chan struct{}, 1)}
	tk := newTask(testJob(mh.LaneC, "c", true))
	for n := range uint64(2 * outboxShares) {
		o.put(found{tk, n, false, -1})
	}
	for n := range uint64(3) {
		o.put(found{tk, 1000 + n, true, -1})
	}
	var blocks, shares int
	for {
		f, ok := o.take()
		if !ok {
			break
		}
		if f.block {
			if shares > 0 || f.nonce != 1000+uint64(blocks) {
				t.Fatalf("block %d came out after %d shares", f.nonce, shares)
			}
			blocks++
		} else {
			if f.nonce != uint64(shares) {
				t.Fatalf("share %d came out in place %d", f.nonce, shares)
			}
			shares++
		}
	}
	if blocks != 3 || shares != outboxShares {
		t.Fatalf("%d blocks and %d shares came out, want 3 and %d", blocks, shares, outboxShares)
	}
}

// A card hands over what it found when its launch ends, and by then the job may have been replaced.
// What it found is sent all the same — the other side decides whether it still counts — and when the
// answer is that it is too late, that is not a rejected share and not a wrong nonce of the card.
func TestSolutionForAReplacedJobIsStillSent(t *testing.T) {
	feed := newHandFeed()
	var refuse sync.Map // jobs the other side calls stale
	feed.answer = func(j *work.Job, nonce uint64) (bool, bool, error) {
		_, stale := refuse.Load(j)
		return !stale, false, nil
	}
	m, stop := idleMiner(t, feed)
	defer stop()
	<-feed.ready
	l := m.lanes[mh.LaneG]
	give := func(id string) (*work.Job, *task) {
		j := testJob(mh.LaneG, id, true)
		feed.set(mh.LaneG, j)
		return j, l.job.Load()
	}

	j1, t1 := give("one")
	j2, t2 := give("two")
	// The card (the first in the selection) ends a launch it began on the job before.
	m.found <- found{t1, 11, false, 0}
	waitUntil(t, "the solution for the job just replaced was dropped", func() bool { return len(feed.sent(j1)) == 1 })
	waitUntil(t, "it was not counted as accepted", func() bool { return m.Accepted.Load() == 1 })

	// The other side has moved past the old job: late, and nothing else.
	refuse.Store(j1, true)
	m.found <- found{t1, 12, false, 0}
	waitUntil(t, "the second late solution was not sent", func() bool { return len(feed.sent(j1)) == 2 })
	waitUntil(t, "the late solution was not counted as stale", func() bool { return m.Stale.Load() == 1 })
	if m.Rejected.Load() != 0 || m.cardBad[0].Load() != 0 {
		t.Fatalf("a late solution counts against the card: %d rejected, %d wrong nonces", m.Rejected.Load(), m.cardBad[0].Load())
	}
	// A refusal for the job the lane is on is a rejected share, as before.
	refuse.Store(j2, true)
	m.found <- found{t2, 13, false, 0}
	waitUntil(t, "a refused share of the current job was not counted", func() bool { return m.Rejected.Load() == 1 })
	if m.Stale.Load() != 1 {
		t.Fatalf("%d stale, want 1", m.Stale.Load())
	}

	// Only the last few tasks are kept: one from long ago is not sent.
	for i := range laneTasks {
		give(fmt.Sprint("later", i))
	}
	j3, t3 := give("last")
	m.found <- found{t1, 14, false, 0}
	m.found <- found{t3, 15, false, 0}
	waitUntil(t, "the current job's solution was not sent", func() bool { return len(feed.sent(j3)) == 1 })
	if n := len(feed.sent(j1)); n != 2 {
		t.Fatalf("a solution for a job %d jobs back was sent", laneTasks+2)
	}

	// No work at all (the connection is gone, the lane is paused): nothing has anywhere to go.
	feed.set(mh.LaneG, nil)
	m.found <- found{t3, 16, false, 0}
	j4, t4 := give("again")
	m.found <- found{t4, 17, false, 0}
	waitUntil(t, "the job after the pause was not served", func() bool { return len(feed.sent(j4)) == 1 })
	if n := len(feed.sent(j3)); n != 1 {
		t.Fatal("a solution for a job from before the pause was sent")
	}
}

// When a lane loses its work — the connection is gone, the lane is paused — what it had found and
// not sent yet is not sent later: over a new connection the server never gave out that job, and with
// none every submit is an error. Both used to be counted as rejected.
func TestWhatWaitedIsNotSentOnceTheWorkIsGone(t *testing.T) {
	feed := newHandFeed()
	release := make(chan struct{})
	feed.answer = func(j *work.Job, nonce uint64) (bool, bool, error) {
		if nonce == 1 {
			<-release // the first submit hangs, the rest queue up behind it
		}
		return true, false, nil
	}
	m, stop := idleMiner(t, feed)
	defer stop()
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	defer free() // a failed test must not leave the sender waiting, or the miner never stops
	<-feed.ready
	l := m.lanes[mh.LaneG]

	old := testJob(mh.LaneG, "old", true)
	binary.LittleEndian.PutUint32(old.PoW[72:76], 0x2003ffff) // a block target of its own
	feed.set(mh.LaneG, old)
	told := l.job.Load()
	m.found <- found{told, 1, false, -1}
	waitUntil(t, "the first solution was not submitted", func() bool { return len(feed.sent(old)) == 1 })
	m.found <- found{told, 2, false, -1}
	m.found <- found{told, 3, true, -1}
	waitUntil(t, "the solutions did not reach the outbox", func() bool {
		l.out.mu.Lock()
		defer l.out.mu.Unlock()
		return len(l.out.items) == 2
	})

	// The connection is lost.
	feed.set(mh.LaneG, nil)
	l.out.mu.Lock()
	left := len(l.out.items)
	l.out.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d solutions still wait after the lane lost its work", left)
	}
	// One that Run let through a moment before and queues only now is not sent either.
	l.out.put(found{told, 4, true, -1})

	next := testJob(mh.LaneG, "next", true)
	feed.set(mh.LaneG, next)
	free()
	m.found <- found{l.job.Load(), 5, false, -1}
	waitUntil(t, "the new job's solution was not sent", func() bool { return len(feed.sent(next)) == 1 })
	waitUntil(t, "the answers were not counted", func() bool { return m.Accepted.Load() == 2 })
	if got := feed.sent(old); len(got) != 1 {
		t.Fatalf("%d solutions of the job from before the outage were sent, want only the one already on its way", len(got))
	}
	if m.Rejected.Load() != 0 {
		t.Fatalf("%d rejected", m.Rejected.Load())
	}
}

// A new RandomX epoch stops lane C for as long as the rebuild takes, and that is all it does: the
// connection and the jobs are what they were. What the lane found for the last job of the old epoch
// and had not sent yet — a block among it — is sent, not thrown away with the old RandomX.
func TestWhatWaitedIsSentAcrossANewEpoch(t *testing.T) {
	feed := newHandFeed()
	release := make(chan struct{})
	feed.answer = func(j *work.Job, nonce uint64) (bool, bool, error) {
		if nonce == 1 {
			<-release // the first submit hangs, the rest queue up behind it
		}
		return true, nonce == 3, nil
	}
	m, stop := idleMiner(t, feed)
	defer stop()
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	defer free()
	<-feed.ready
	l := m.lanes[mh.LaneC]

	old := testJob(mh.LaneC, "old", false) // no hash meets it: the thread finds nothing by itself
	binary.LittleEndian.PutUint32(old.PoW[72:76], 0x2003ffff)
	feed.set(mh.LaneC, old)
	told := l.job.Load()
	if told == nil {
		t.Fatal("lane C did not take the job")
	}
	m.found <- found{told, 1, false, -1}
	waitUntil(t, "the first solution was not submitted", func() bool { return len(feed.sent(old)) == 1 })
	m.found <- found{told, 2, false, -1}
	m.found <- found{told, 3, true, -1}
	waitUntil(t, "the solutions did not reach the outbox", func() bool {
		l.out.mu.Lock()
		defer l.out.mu.Unlock()
		return len(l.out.items) == 2
	})

	next := testJob(mh.LaneC, "next", false)
	next.Epoch = 1
	feed.set(mh.LaneC, next) // returns once RandomX of epoch 1 is there
	if tk := l.job.Load(); tk == nil || tk.job != next {
		t.Fatal("the job of the new epoch was not taken")
	}
	free()
	waitUntil(t, "what waited was not sent after the new epoch", func() bool { return len(feed.sent(old)) == 3 })
	waitUntil(t, "the answers were not counted", func() bool { return m.Accepted.Load() == 3 })
	if m.Blocks.Load() != 1 || m.Rejected.Load() != 0 || m.Stale.Load() != 0 {
		t.Fatalf("blocks %d, rejected %d, stale %d — want the one block and nothing lost",
			m.Blocks.Load(), m.Rejected.Load(), m.Stale.Load())
	}
}

// A share that finds the outbox full is not sent, and it is counted: the other side has not answered
// for a quarter of a minute, and the numbers the miner prints have to show what that cost.
func TestAShareDroppedAtAFullOutboxIsCounted(t *testing.T) {
	feed := newHandFeed()
	release := make(chan struct{})
	feed.answer = func(j *work.Job, nonce uint64) (bool, bool, error) {
		if nonce == 1 {
			<-release // the first submit hangs
		}
		return true, false, nil
	}
	m, stop := idleMiner(t, feed)
	defer stop()
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	defer free()
	<-feed.ready
	l := m.lanes[mh.LaneG]

	first := testJob(mh.LaneG, "first", true)
	binary.LittleEndian.PutUint32(first.PoW[72:76], 0x2003ffff) // a block target of its own
	feed.set(mh.LaneG, first)
	t1 := l.job.Load()
	m.found <- found{t1, 1, false, -1}
	waitUntil(t, "the first solution was not submitted", func() bool { return len(feed.sent(first)) == 1 })
	// The outbox fills up behind it (by hand: through Run it would take the pace's sixteen seconds).
	for n := range uint64(outboxShares) {
		if !l.out.put(found{t1, 100 + n, false, -1}) {
			t.Fatalf("share %d did not fit an outbox of %d", n, outboxShares)
		}
	}
	// The first solution of a new job passes the pace, and finds no room.
	second := testJob(mh.LaneG, "second", true)
	binary.LittleEndian.PutUint32(second.PoW[72:76], 0x2003ffff)
	feed.set(mh.LaneG, second)
	t2 := l.job.Load()
	m.found <- found{t2, 2, false, -1}
	waitUntil(t, "the share that did not fit was not counted", func() bool { return m.Dropped.Load() == 1 })
	// A block is not dropped and not counted.
	m.found <- found{t2, 3, true, -1}
	free()
	waitUntil(t, "the block was not sent", func() bool { return len(feed.sent(second)) == 1 })
	waitUntil(t, "what waited was not sent", func() bool { return m.Accepted.Load() == outboxShares+2 })
	if got := feed.sent(second); got[0].nonce != 3 {
		t.Fatalf("nonce %d of the second job was sent, want the block (3)", got[0].nonce)
	}
	if m.Dropped.Load() != 1 || m.Rejected.Load() != 0 {
		t.Fatalf("%d dropped, %d rejected — want 1 and 0", m.Dropped.Load(), m.Rejected.Load())
	}
}

// A late solution does not pass for the first of a new job: it takes its turn in the lane's pace.
func TestLateSolutionsKeepToThePace(t *testing.T) {
	l := &lane{id: mh.LaneC}
	old, cur := newTask(testJob(mh.LaneC, "old", true)), newTask(testJob(mh.LaneC, "cur", true))
	l.set(old)
	l.set(cur)
	passed := 0
	for range 50 {
		if l.allow(old) {
			passed++
		}
		if l.allow(cur) {
			passed++
		}
	}
	if passed > 6 { // the first of the current task and the burst of four, give or take a tick of the clock
		t.Fatalf("%d of 100 solutions passed at once by taking turns between two tasks", passed)
	}
}

// zeroHashNode is the stratum backend with a PoW every nonce meets.
type zeroHashNode struct{ stratumNode }

func (f *zeroHashNode) PoWHash(*chain.Header) ([32]byte, error) { return [32]byte{}, nil }

func (f *zeroHashNode) newTip() {
	f.mu.Lock()
	f.height++
	f.tip[0]++
	f.mu.Unlock()
}

// Over stratum the server keeps the last jobs of a lane, and a solution for one of them counts as a
// share after the tip has moved on. Only a job older than those is stale.
func TestStratumTakesASolutionForAReplacedJob(t *testing.T) {
	node := &zeroHashNode{stratumNode{tip: chain.RegtestGenesis().ID()}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	quiet := log.New(io.Discard, "", 0)
	srv := stratum.NewServer(node, stratum.ServerOptions{Log: quiet})
	go srv.Serve(ln)
	defer srv.Close()
	k := make([]byte, 32)
	addr, _ := address.Encode(chain.RegTest.Bech32HRP, chain.ScriptVersionBasic, k)
	c := &stratum.Client{URL: ln.Addr().String(), Login: addr + ".late", Agent: "test", Log: quiet}
	jobs := make(chan *work.Job, 64)
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- c.Run([]mh.Lane{mh.LaneC}, func(_ mh.Lane, j *work.Job) {
			if j != nil {
				jobs <- j
			}
		}, quit)
	}()
	defer func() { close(quit); <-done }()
	next := func() *work.Job {
		select {
		case j := <-jobs:
			return j
		case <-time.After(20 * time.Second):
			t.Fatal("no job from the server")
			return nil
		}
	}

	first := next()
	node.newTip()
	srv.TipChanged()
	second := next()
	if second.ID == first.ID {
		t.Fatal("the new tip brought no new job")
	}
	if ok, block, err := c.Submit(first, 1); err != nil || !ok || block {
		t.Fatalf("a solution for the job just replaced: accepted %v, block %v, %v", ok, block, err)
	}
	// Eight more jobs push the first one out of what the server keeps.
	for range 8 {
		node.newTip()
		srv.TipChanged()
		next()
	}
	if ok, _, err := c.Submit(first, 2); err != nil || ok {
		t.Fatalf("a solution for a job nine jobs back: accepted %v, %v", ok, err)
	}
	st := srv.Stats()
	if len(st) != 1 || st[0].Accepted != 1 {
		t.Fatalf("the server's statistics: %+v", st)
	}
}

// shareNode is a solo node that takes every share, calls every one a block too, and refuses the
// block: the tip has moved on.
type shareNode struct {
	shakyNode
	shares int
}

func (n *shareNode) SubmitShare(*chain.Share) (bool, error) { n.shares++; return true, nil }

// Solo, a job whose block the node has answered for goes on sending its shares: a share counts for
// 8 blocks after its parent, whatever became of the block. And a share the node took is an accepted
// one even when the block it also is came too late.
func TestSoloSharesOutliveTheirJobsBlock(t *testing.T) {
	n := &shareNode{shakyNode: shakyNode{refuse: true}}
	f, _ := soloFeed(t, &n.shakyNode)
	f.Src = n
	tpl, _ := n.Template("C")
	tpl.TakesShares = true
	j, err := work.BuildShares(tpl, f.Payout, chain.MaxShareWeight, chain.RegTest)
	if err != nil {
		t.Fatal(err)
	}
	if !j.Shares {
		t.Fatal("the job carries no shares")
	}
	for nonce := range uint64(3) {
		ok, block, err := f.Submit(j, nonce)
		if err != nil || !ok || block {
			t.Fatalf("share %d: accepted %v, block %v, %v — the node took it", nonce, ok, block, err)
		}
	}
	if n.shares != 3 {
		t.Fatalf("%d shares reached the node, want 3", n.shares)
	}
	if n.calls != 1 {
		t.Fatalf("the refused block was sent %d times, want once", n.calls)
	}
}

package miner

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"sync"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/nodeclient"
	"powmachina/internal/work"
)

// shakyNode is fakeNode behind a connection that fails: `drop` submits get no answer and never
// arrive, `lose` submits arrive and their answer is lost, `refuse` makes the node itself say no.
type shakyNode struct {
	fakeNode
	drop, lose int
	refuse     bool
	calls      int
}

var errNoAnswer = errors.New("node 127.0.0.1:27697 is not reachable: i/o timeout")

func (n *shakyNode) SubmitBlock(b *chain.Block) error {
	n.calls++
	switch {
	case n.drop > 0:
		n.drop--
		return errNoAnswer
	case n.refuse:
		return fmt.Errorf("%w: the block does not extend the tip", nodeclient.ErrRPC)
	}
	if err := n.fakeNode.SubmitBlock(b); err != nil {
		// The node answers, and its answer is a refusal.
		return fmt.Errorf("%w: %v", nodeclient.ErrRPC, err)
	}
	if n.lose > 0 {
		n.lose--
		return errNoAnswer
	}
	return nil
}

func soloFeed(t *testing.T, n *shakyNode) (*NodeFeed, *work.Job) {
	t.Helper()
	n.tip = chain.RegtestGenesis().ID()
	f := &NodeFeed{Src: n, Payout: make([]byte, 32), Params: chain.RegTest,
		Retry: time.Millisecond, Log: log.New(io.Discard, "", 0)}
	tpl, _ := n.Template("C")
	j, err := work.Build(tpl, f.Payout, chain.RegTest)
	if err != nil {
		t.Fatal(err)
	}
	return f, j
}

// A block found solo is the whole reward. A submit that got no answer — a timeout, a node that was
// restarting — is sent again and not written off.
func TestBlockIsSentAgainWhenTheNodeDoesNotAnswer(t *testing.T) {
	n := &shakyNode{drop: 2}
	f, j := soloFeed(t, n)

	ok, block, err := f.Submit(j, 1)
	if err != nil || !ok || !block {
		t.Fatalf("accepted %v, block %v, err %v", ok, block, err)
	}
	if len(n.got) != 1 || n.got[0].Header.Nonce != 1 {
		t.Fatalf("the node has %d blocks", len(n.got))
	}
	if n.calls != 3 {
		t.Fatalf("the block was sent %d times, two sends were to fail", n.calls)
	}
}

// When the node stays silent for all the attempts, the job is not closed: the next nonce found for
// it is a block too, and it has to go out. It used to be counted as accepted without being sent.
func TestJobStaysOpenWhenItsBlockWasNotDelivered(t *testing.T) {
	n := &shakyNode{drop: 1 + submitRetries}
	f, j := soloFeed(t, n)

	if ok, block, err := f.Submit(j, 1); err == nil || ok || block {
		t.Fatalf("a block that was never delivered: accepted %v, block %v, err %v", ok, block, err)
	}
	if len(n.got) != 0 {
		t.Fatal("the node has a block it was never sent")
	}
	// The node is back. The second nonce of the same job is sent and taken.
	ok, block, err := f.Submit(j, 2)
	if err != nil || !ok || !block {
		t.Fatalf("the next nonce of the job: accepted %v, block %v, err %v", ok, block, err)
	}
	if len(n.got) != 1 || n.got[0].Header.Nonce != 2 {
		t.Fatalf("the node has %d blocks", len(n.got))
	}
	// Now the job is settled and a third nonce is not sent.
	before := n.calls
	if ok, block, _ := f.Submit(j, 3); !ok || block || n.calls != before {
		t.Fatalf("a nonce for a job the node already took a block of: accepted %v, block %v, sent %v", ok, block, n.calls != before)
	}
}

// A submit whose answer was lost did arrive. The second copy is refused as one the node has, and
// the block is still ours: the node's tip says so.
func TestBlockWhoseAnswerWasLostIsStillCounted(t *testing.T) {
	n := &shakyNode{lose: 1}
	f, j := soloFeed(t, n)

	ok, block, err := f.Submit(j, 1)
	if err != nil || !ok || !block {
		t.Fatalf("accepted %v, block %v, err %v", ok, block, err)
	}
	if len(n.got) != 1 {
		t.Fatalf("the node has %d blocks", len(n.got))
	}
}

// A refusal is an answer. The block is not sent again and neither are further nonces of that job —
// and they are not counted as accepted.
func TestBlockTheNodeRefusedIsNotSentAgain(t *testing.T) {
	n := &shakyNode{refuse: true}
	f, j := soloFeed(t, n)

	if ok, block, err := f.Submit(j, 1); err != nil || ok || block {
		t.Fatalf("a refused block: accepted %v, block %v, err %v", ok, block, err)
	}
	if ok, _, err := f.Submit(j, 2); err != nil || ok {
		t.Fatalf("a nonce of a refused job: accepted %v, err %v", ok, err)
	}
	if n.calls != 1 {
		t.Fatalf("the node was asked %d times", n.calls)
	}
}

// headerAheadNode has a new tip whose body has not been applied: it says so instead of a template.
type headerAheadNode struct {
	fakeNode
	ahead bool
}

func (n *headerAheadNode) Template(lane string) (*nodeclient.Template, error) {
	n.mu.Lock()
	ahead := n.ahead
	n.mu.Unlock()
	if ahead {
		return nil, fmt.Errorf("%w: %v", nodeclient.ErrRPC, work.ErrTipNotApplied)
	}
	return n.fakeNode.Template(lane)
}

// While the new tip's body is on its way, the lane keeps its job instead of going idle.
func TestTipWithoutItsBodyKeepsTheJob(t *testing.T) {
	n := &headerAheadNode{}
	n.tip = chain.RegtestGenesis().ID()
	f := &NodeFeed{Src: n, Payout: make([]byte, 32), Params: chain.RegTest,
		Poll: 5 * time.Millisecond, Log: log.New(io.Discard, "", 0)}
	var mu sync.Mutex
	var jobs, idle int
	quit := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.Run([]mh.Lane{mh.LaneC}, func(_ mh.Lane, j *work.Job) {
			mu.Lock()
			defer mu.Unlock()
			if j == nil {
				idle++
			} else {
				jobs++
			}
		}, quit)
	}()
	wait := func(cond func() bool) bool {
		for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
			mu.Lock()
			ok := cond()
			mu.Unlock()
			if ok {
				return true
			}
		}
		return false
	}
	if !wait(func() bool { return jobs == 1 }) {
		t.Fatal("no first job")
	}
	n.mu.Lock()
	n.tip, n.height, n.ahead = [32]byte{1}, 1, true
	n.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	n.mu.Lock()
	n.ahead = false
	n.mu.Unlock()
	if !wait(func() bool { return jobs == 2 }) {
		t.Fatal("no job once the tip was applied")
	}
	close(quit)
	<-done
	if idle != 0 {
		t.Fatalf("the lane went idle %d times while the tip's body was coming", idle)
	}
}

// belowTipNode has a new tip whose body has not been applied, and hands out work on the block below
// it, the way a node from v1.0.3 does for gettemplate with below_tip.
type belowTipNode struct {
	fakeNode
	below *[32]byte // the applied block while the tip's body is missing; nil = the tip is applied
}

func (n *belowTipNode) Template(lane string) (*nodeclient.Template, error) {
	t, err := n.fakeNode.Template(lane)
	n.mu.Lock()
	defer n.mu.Unlock()
	if err == nil && n.below != nil {
		t.PrevBlock, t.Height = hex.EncodeToString(n.below[:]), n.height
	}
	return t, err
}

// A job on the block below the tip is used at once, kept while it is still the block below (not
// rebuilt at every poll), and replaced as soon as the tip is applied — not at the next refresh.
func TestJobBelowTheTipIsReplacedOnceTheTipIsApplied(t *testing.T) {
	n := &belowTipNode{}
	genesis := chain.RegtestGenesis().ID()
	n.tip = genesis
	f := &NodeFeed{Src: n, Payout: make([]byte, 32), Params: chain.RegTest,
		Poll: 5 * time.Millisecond, Log: log.New(io.Discard, "", 0)}
	var mu sync.Mutex
	var prevs []string
	idle := 0
	quit := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.Run([]mh.Lane{mh.LaneC}, func(_ mh.Lane, j *work.Job) {
			mu.Lock()
			defer mu.Unlock()
			if j == nil {
				idle++
				return
			}
			prevs = append(prevs, hex.EncodeToString(j.Header.PrevBlock[:]))
		}, quit)
	}()
	jobs := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(prevs)
	}
	wait := func(want int) bool {
		for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
			if jobs() >= want {
				return true
			}
		}
		return false
	}
	if !wait(1) {
		t.Fatal("no first job")
	}

	// A new tip arrives as a header; the node offers work on the block below it (the genesis).
	n.mu.Lock()
	n.tip, n.height, n.below = [32]byte{1}, 1, &genesis
	n.mu.Unlock()
	if !wait(2) {
		t.Fatal("no job while the tip's body was coming")
	}
	time.Sleep(60 * time.Millisecond) // a dozen polls
	if got := jobs(); got != 2 {
		t.Fatalf("%d jobs: the job below the tip was rebuilt at every poll", got)
	}

	// The body comes: the next poll moves onto the tip, long before the 20 s refresh.
	n.mu.Lock()
	n.below = nil
	n.mu.Unlock()
	if !wait(3) {
		t.Fatal("the job stayed below the tip after the tip was applied")
	}
	close(quit)
	<-done
	tip := [32]byte{1}
	mu.Lock()
	defer mu.Unlock()
	if prevs[1] != hex.EncodeToString(genesis[:]) || prevs[2] != hex.EncodeToString(tip[:]) {
		t.Fatalf("jobs built on %q", prevs)
	}
	if idle != 0 {
		t.Fatalf("the lane went idle %d times", idle)
	}
}

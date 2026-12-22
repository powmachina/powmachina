package stratum

import (
	"sync"
	"time"

	"powmachina/internal/mh"
	"powmachina/internal/work"
)

// templateAge is how old a template may be for a device that needs a job outside a round: one that
// just logged in, or one vardiff retargeted. The devices with a job hold one up to refreshEvery old,
// so these few seconds of transactions and shares are nothing they would not have missed anyway.
const templateAge = 5 * time.Second

// templates keeps one template a lane for every connection. Building one takes the node's state lock,
// selects the transactions and settles the shares, and the result is the same for everybody: what
// differs between devices — the coinbase's extranonce, the payout, the weight — is put on top of it
// (work.Prepared.BuildShares).
//
// A template is handed out only while its parent is the block the node has applied, and only if it
// was built late enough for the caller (`since`): a round of new jobs passes its own start, so it
// always carries the mempool and the shares of that moment, as it did when each connection had its
// own template built.
type templates struct {
	b     Backend
	mu    sync.Mutex
	lanes map[mh.Lane]*laneTemplate
}

type laneTemplate struct {
	last   *build
	flight *build
}

// build is one template being built, or built once done is closed.
type build struct {
	began time.Time
	done  chan struct{}
	t     *work.Prepared
	err   error
}

// get returns the lane's template, built at `since` or later. Callers that come while one is being
// built wait for it instead of asking the node for another. Errors are not kept: a caller gets one
// only from a build that began after it asked, so a node that has just applied the tip is asked again.
func (c *templates) get(lane mh.Lane, since time.Time) (*work.Prepared, error) {
	asked := time.Now()
	if since.After(asked) {
		since = asked
	}
	for {
		tip := c.b.TipID()
		fits := func(b *build) bool { return b.err == nil && b.t.PrevBlock == tip && !b.began.Before(since) }
		c.mu.Lock()
		l := c.lanes[lane]
		if l == nil {
			l = &laneTemplate{}
			c.lanes[lane] = l
		}
		if l.last != nil && fits(l.last) {
			t := l.last.t
			c.mu.Unlock()
			return t, nil
		}
		b := l.flight
		if b == nil {
			b = &build{began: time.Now(), done: make(chan struct{})}
			l.flight = b
			c.mu.Unlock()
			c.build(lane, b)
			c.mu.Lock()
			l.flight, l.last = nil, nil
			if b.err == nil {
				l.last = b
			}
			c.mu.Unlock()
			close(b.done)
			return b.t, b.err
		}
		c.mu.Unlock()
		<-b.done
		tip = c.b.TipID()
		if fits(b) || !b.began.Before(asked) {
			return b.t, b.err
		}
	}
}

func (c *templates) build(lane mh.Lane, b *build) {
	t, err := c.b.WorkTemplate(lane)
	if err == nil {
		b.t, err = work.Prepare(t, c.b.Params())
	}
	b.err = err
}

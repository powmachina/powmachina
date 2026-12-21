package stratum

import (
	"bufio"
	"encoding/json"
	"io"
	"log"
	"net"
	"sync"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/work"
)

// gatedNode is cheapNode whose templates can be held up — the node applying a block under
// applyMu, with every template waiting for it.
type gatedNode struct {
	*cheapNode
	mu   sync.Mutex
	gate chan struct{} // nil: templates go through; otherwise they wait until it is closed
}

func (g *gatedNode) WorkTemplate(lane mh.Lane) (*work.Template, error) {
	g.mu.Lock()
	gate := g.gate
	g.mu.Unlock()
	if gate != nil {
		<-gate
	}
	return g.cheapNode.WorkTemplate(lane)
}

func (g *gatedNode) hold() {
	g.mu.Lock()
	g.gate = make(chan struct{})
	g.mu.Unlock()
}

// release lets the templates through; it does nothing when they are not held.
func (g *gatedNode) release() {
	g.mu.Lock()
	if g.gate != nil {
		close(g.gate)
		g.gate = nil
	}
	g.mu.Unlock()
}

// wireMiner is the far end of a served connection: it sends requests and reads every line.
type wireMiner struct {
	t     *testing.T
	conn  net.Conn
	lines chan map[string]json.RawMessage
	id    uint64
}

func serveMiner(t *testing.T, b Backend, opts ...ServerOptions) (*Server, *wireMiner) {
	t.Helper()
	opt := ServerOptions{}
	if len(opts) > 0 {
		opt = opts[0]
	}
	opt.Log = log.New(io.Discard, "", 0)
	s := NewServer(b, opt)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(s.Close)
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	m := &wireMiner{t: t, conn: conn, lines: make(chan map[string]json.RawMessage, 1024)}
	go func() {
		r := bufio.NewReader(conn)
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				close(m.lines)
				return
			}
			var msg map[string]json.RawMessage
			if json.Unmarshal(line, &msg) == nil {
				m.lines <- msg
			}
		}
	}()
	return s, m
}

func (m *wireMiner) send(method string, params any) uint64 {
	m.t.Helper()
	m.id++
	id := m.id
	raw, _ := json.Marshal(params)
	if err := json.NewEncoder(m.conn).Encode(Request{ID: &id, Method: method, Params: raw}); err != nil {
		m.t.Fatal(err)
	}
	return id
}

// next is the next line within a deadline; "" method for a reply.
func (m *wireMiner) next(within time.Duration) (method string, id uint64, msg map[string]json.RawMessage, ok bool) {
	select {
	case msg, open := <-m.lines:
		if !open {
			return "", 0, nil, false
		}
		_ = json.Unmarshal(msg["method"], &method)
		_ = json.Unmarshal(msg["id"], &id)
		return method, id, msg, true
	case <-time.After(within):
		return "", 0, nil, false
	}
}

// The login is answered, and a request after it too, while the node cannot build a template: the
// jobs follow when it can. The read loop used to build the jobs itself, and a miner's requests
// stood behind a block being applied.
func TestLoginDoesNotWaitForTemplates(t *testing.T) {
	node := &gatedNode{cheapNode: &cheapNode{fakeNode: &fakeNode{tip: chain.RegtestGenesis().ID()}, good: map[uint64]bool{}}}
	node.hold()
	_, m := serveMiner(t, node)
	t.Cleanup(node.release) // before the server's Close, which waits for the pusher

	login := m.send("login", LoginParams{Login: testAddr(9) + ".rig", Lanes: []string{"C", "G"}})
	keep := m.send("keepalived", struct{}{})
	for _, want := range []uint64{login, keep} {
		method, id, _, ok := m.next(3 * time.Second)
		if !ok || method != "" || id != want {
			t.Fatalf("waiting for reply %d with the templates held: got %q id %d ok %v", want, method, id, ok)
		}
	}
	node.release()
	jobs := map[string]bool{}
	for len(jobs) < 2 {
		method, _, msg, ok := m.next(3 * time.Second)
		if !ok {
			t.Fatalf("the jobs did not come after the templates were released (%v)", jobs)
		}
		if method == "job" {
			var p JobParams
			_ = json.Unmarshal(msg["params"], &p)
			jobs[p.Lane] = true
		}
	}
}

// A submit is answered while the job its retarget asks for is still waiting for a template: the
// reply goes first, the new job after it.
func TestSubmitReplyGoesBeforeTheRetargetJob(t *testing.T) {
	good := map[uint64]bool{}
	for n := uint64(1); n <= 25; n++ {
		good[n] = true
	}
	node := &gatedNode{cheapNode: &cheapNode{fakeNode: &fakeNode{tip: chain.RegtestGenesis().ID()}, good: good}}
	_, m := serveMiner(t, node)
	m.send("login", LoginParams{Login: testAddr(9) + ".rig", Lanes: []string{"G"}})
	var jobID string
	for jobID == "" {
		method, _, msg, ok := m.next(3 * time.Second)
		if !ok {
			t.Fatal("no first job")
		}
		if method == "job" {
			var p JobParams
			_ = json.Unmarshal(msg["params"], &p)
			jobID = p.JobID
		}
	}
	// Vardiff retargets after 20 shares; from then on every template waits.
	node.hold()
	defer node.release()
	for n := uint64(1); n <= 20; n++ {
		id := m.send("submit", SubmitParams{JobID: jobID, Nonce: FormatNonce(n)})
		for {
			method, got, msg, ok := m.next(3 * time.Second)
			if !ok {
				t.Fatalf("submit %d: no reply while the template is held", n)
			}
			if method == "" && got == id {
				if string(msg["error"]) != "" && string(msg["error"]) != "null" {
					t.Fatalf("submit %d: %s", n, msg["error"])
				}
				break
			}
		}
	}
	node.release()
	for {
		method, _, _, ok := m.next(3 * time.Second)
		if !ok {
			t.Fatal("the retargeted job never came")
		}
		if method == "job" {
			return
		}
	}
}

// A queued job is replaced by a newer one of its lane, which goes to the end: it never overtakes
// a reply or a pause that was queued before it, and the other lane's job stays.
func TestQueuedJobNewestWins(t *testing.T) {
	near, far := net.Pipe()
	defer near.Close()
	defer far.Close()
	c := newSconn(NewServer(&fakeNode{}, ServerOptions{}), near, "127.0.0.1")
	c.writing = true // nothing drains: the queue is looked at as it is
	c.enqueue("job-G-1", int(mh.LaneG))
	c.enqueue("job-C-1", int(mh.LaneC))
	c.enqueue("reply", -1)
	c.enqueue("pause-G", -1)
	c.enqueue("job-G-2", int(mh.LaneG))
	var got []any
	for _, q := range c.queue {
		got = append(got, q.v)
	}
	want := []any{"job-C-1", "reply", "pause-G", "job-G-2"}
	if len(got) != len(want) {
		t.Fatalf("queue %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("queue %v, want %v", got, want)
		}
	}
}

// A device that does not read is cut off once its queue is full, instead of growing it forever.
func TestQueueOfADeviceThatDoesNotReadIsBounded(t *testing.T) {
	near, far := net.Pipe()
	defer far.Close()
	c := newSconn(NewServer(&fakeNode{}, ServerOptions{}), near, "127.0.0.1")
	c.writing = true
	for i := range maxQueued + 1 {
		c.enqueue(i, -1)
	}
	c.qmu.Lock()
	dead, n := c.dead, len(c.queue)
	c.qmu.Unlock()
	if !dead || n != 0 {
		t.Fatalf("dead %v with %d queued after %d messages", dead, n, maxQueued+1)
	}
	if _, err := near.Write([]byte("x")); err == nil {
		t.Fatal("the connection is still open")
	}
}

// Every submit is timed for the node's /metrics, from the request read to the reply.
func TestSubmitIsTimed(t *testing.T) {
	node := &cheapNode{fakeNode: &fakeNode{tip: chain.RegtestGenesis().ID()}, good: map[uint64]bool{}}
	var mu sync.Mutex
	var took []time.Duration
	_, m := serveMiner(t, node, ServerOptions{OnSubmit: func(d time.Duration) {
		mu.Lock()
		took = append(took, d)
		mu.Unlock()
	}})
	m.send("login", LoginParams{Login: testAddr(9) + ".rig", Lanes: []string{"G"}})
	m.send("submit", SubmitParams{JobID: "nope", Nonce: FormatNonce(1)})
	id := m.send("submit", SubmitParams{JobID: "nope", Nonce: FormatNonce(2)})
	for {
		method, got, _, ok := m.next(3 * time.Second)
		if !ok {
			t.Fatal("no reply")
		}
		if method == "" && got == id {
			break
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(took) != 2 {
		t.Fatalf("%d submits timed, want 2", len(took))
	}
}

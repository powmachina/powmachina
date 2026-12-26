package stratum

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"powmachina/internal/address"
	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/work"
)

func quiet() *log.Logger { return log.New(io.Discard, "", 0) }

func newCheapNode(good ...uint64) *cheapNode {
	n := &cheapNode{fakeNode: &fakeNode{tip: chain.RegtestGenesis().ID(), takesShares: true, noBlock: true}, good: map[uint64]bool{}}
	for _, g := range good {
		n.good[g] = true
	}
	return n
}

// fakeListener hands out the connections and errors put into it.
type fakeListener struct {
	next   chan any
	closed chan struct{}
	once   sync.Once
}

func newFakeListener() *fakeListener {
	return &fakeListener{next: make(chan any, 64), closed: make(chan struct{})}
}

func (l *fakeListener) Accept() (net.Conn, error) {
	select {
	case v := <-l.next:
		if err, ok := v.(error); ok {
			return nil, err
		}
		return v.(net.Conn), nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *fakeListener) Close() error   { l.once.Do(func() { close(l.closed) }); return nil }
func (l *fakeListener) Addr() net.Addr { return &net.TCPAddr{} }

// farm is a server whose clients come from any address the test likes.
type farm struct {
	t  *testing.T
	s  *Server
	ln *fakeListener
}

func newFarm(t *testing.T, b Backend, opt ServerOptions) *farm {
	if opt.Log == nil {
		opt.Log = quiet()
	}
	f := &farm{t, NewServer(b, opt), newFakeListener()}
	return f
}

func (f *farm) serve() *farm {
	go f.s.Serve(f.ln)
	f.t.Cleanup(f.s.Close)
	return f
}

type client struct {
	*wireMiner
	job string
}

// connect opens a connection from `ip`; login also logs it in and waits for its job.
func (f *farm) connect(ip string) *client {
	f.t.Helper()
	near, far := net.Pipe()
	f.t.Cleanup(func() { far.Close() })
	m := &wireMiner{t: f.t, conn: far, lines: make(chan map[string]json.RawMessage, 4096)}
	go func() {
		d := json.NewDecoder(far)
		for {
			var msg map[string]json.RawMessage
			if d.Decode(&msg) != nil {
				close(m.lines)
				return
			}
			m.lines <- msg
		}
	}()
	f.ln.next <- &proxiedConn{Conn: near, remote: &net.TCPAddr{IP: net.ParseIP(ip), Port: 1}}
	return &client{wireMiner: m}
}

func (f *farm) login(ip string) *client {
	f.t.Helper()
	c := f.connect(ip)
	c.send("login", LoginParams{Login: testAddr(9) + ".rig", Lanes: []string{"G"}})
	for c.job == "" {
		method, _, msg, ok := c.next(5 * time.Second)
		if !ok {
			f.t.Fatalf("no job for a device from %s", ip)
		}
		if method == "job" {
			var p JobParams
			_ = json.Unmarshal(msg["params"], &p)
			c.job = p.JobID
		}
	}
	return c
}

// submit sends a share and returns the error code of the reply, 0 for an accepted one, -1 when the
// connection is closed.
func (c *client) submit(nonce uint64) int {
	c.t.Helper()
	id := c.id + 1
	raw, _ := json.Marshal(SubmitParams{JobID: c.job, Nonce: FormatNonce(nonce)})
	c.id = id
	if json.NewEncoder(c.conn).Encode(Request{ID: &id, Method: "submit", Params: raw}) != nil {
		return -1
	}
	for {
		_, got, msg, ok := c.next(5 * time.Second)
		if !ok {
			return -1
		}
		if msg["id"] != nil && got == id {
			var e *Error
			_ = json.Unmarshal(msg["error"], &e)
			if e != nil {
				return e.Code
			}
			return 0
		}
	}
}

func (c *client) isClosed(within time.Duration) bool {
	end := time.After(within)
	for {
		select {
		case _, open := <-c.lines:
			if !open {
				return true
			}
		case <-end:
			return false
		}
	}
}

func (f *farm) waitConns(n int) {
	f.t.Helper()
	for end := time.Now().Add(5 * time.Second); len(f.s.all()) != n; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			f.t.Fatalf("%d connections, want %d", len(f.s.all()), n)
		}
	}
}

func TestSourceIsAnIPv4AddressOrAnIPv6Slash64(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"192.0.2.1", "192.0.2.1", true},
		{"192.0.2.1", "192.0.2.2", false},
		{"::ffff:192.0.2.1", "192.0.2.1", true},
		{"2001:db8:1:2::1", "2001:db8:1:2:ffff::9", true},
		{"2001:db8:1:2::1", "2001:db8:1:3::1", false},
		{"pipe", "other", false},
	} {
		if got := sourceKey(c.a) == sourceKey(c.b); got != c.same {
			t.Errorf("%s and %s: the same source %v, want %v", c.a, c.b, got, c.same)
		}
	}
}

func TestLimitCountsAWholeSlash64(t *testing.T) {
	f := newFarm(t, newCheapNode(), ServerOptions{MaxPerIP: 2}).serve()
	f.login("2001:db8::1")
	f.login("2001:db8::2")
	if c := f.connect("2001:db8::3"); !c.isClosed(5 * time.Second) {
		t.Fatal("a third connection from the same /64 was taken")
	}
	f.login("2001:db8:0:1::1")
}

// A connection that never logs in is closed at the deadline whatever else it sends.
func TestLoginDeadlineIsAbsolute(t *testing.T) {
	f := newFarm(t, newCheapNode(), ServerOptions{})
	f.s.loginTimeout = 300 * time.Millisecond
	f.serve()
	rig := f.login("192.0.2.1")
	c := f.connect("192.0.2.2")
	began := time.Now()
	for time.Since(began) < 5*time.Second {
		if _, err := io.WriteString(c.conn, `{"id":1,"method":"keepalived"}`+"\n"); err != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if el := time.Since(began); el >= 5*time.Second {
		t.Fatal("a connection without a login was kept alive by its messages")
	}
	if rig.isClosed(10 * time.Millisecond) {
		t.Fatal("the deadline of the login closed a device that had logged in")
	}
}

// A full server makes room for a new device: the oldest connection without an accepted share goes, from
// the source that holds the most.
func TestFullServerEvictsFromTheMostCrowdedSource(t *testing.T) {
	f := newFarm(t, newCheapNode(7), ServerOptions{MaxConns: 5}).serve()
	alone := f.login("192.0.2.1")
	miner := f.login("203.0.113.5")
	if code := miner.submit(7); code != 0 {
		t.Fatalf("the miner's share: %d", code)
	}
	var crowd []*client
	for range 3 {
		crowd = append(crowd, f.login("203.0.113.5"))
	}
	f.waitConns(5)

	newcomer := f.login("198.51.100.1")
	if !crowd[0].isClosed(5 * time.Second) {
		t.Fatal("the oldest connection of the most crowded source was not closed")
	}
	for i, c := range []*client{alone, miner, crowd[1], crowd[2], newcomer} {
		if c.isClosed(20 * time.Millisecond) {
			t.Fatalf("connection %d was closed", i)
		}
	}
	f.waitConns(5)
	// The crowded source itself gets no room at the others' expense.
	if c := f.connect("203.0.113.5"); !c.isClosed(5 * time.Second) {
		t.Fatal("a source with the most connections took another's place")
	}
}

func TestFullServerKeepsDevicesWithAcceptedWork(t *testing.T) {
	f := newFarm(t, newCheapNode(7), ServerOptions{MaxConns: 3}).serve()
	var rigs []*client
	for range 3 {
		c := f.login("203.0.113.5")
		if code := c.submit(7); code != 0 {
			t.Fatalf("share: %d", code)
		}
		rigs = append(rigs, c)
	}
	if c := f.connect("198.51.100.1"); !c.isClosed(5 * time.Second) {
		t.Fatal("the new connection was taken over the limit")
	}
	for i, c := range rigs {
		if c.isClosed(20 * time.Millisecond) {
			t.Fatalf("device %d with accepted work was closed", i)
		}
	}
}

// Every kind of invalid message counts towards the disconnect at once, not only when a share follows.
func TestBadAttestationsDisconnect(t *testing.T) {
	f := newFarm(t, newCheapNode(), ServerOptions{}).serve()
	c := f.login("192.0.2.1")
	msg := fmt.Sprintf(`{"id":2,"method":"attestation","params":{"height":1,"block":"%s","signature":"%s"}}`+"\n",
		strings.Repeat("11", 32), strings.Repeat("22", 64))
	n := 0
	for ; n < 1000; n++ {
		if _, err := io.WriteString(c.conn, msg); err != nil {
			break
		}
	}
	if n > maxInvalid+1 {
		t.Fatalf("still connected after %d bad attestations", n)
	}
}

// A signature by a key that has no seat in the quorum counts like one that does not verify: the
// server asks only keys with a seat, so nobody answering it sends one. A refusal a reorganisation
// can cause is not counted.
func TestAttestationWithoutASeatIsInvalid(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	node := newCheapNode()
	s := NewServer(node, ServerOptions{Log: quiet()})
	near, far := net.Pipe()
	defer near.Close()
	defer far.Close()
	c := newSconn(s, near, "192.0.2.1")
	block := [32]byte{0xab}
	a := chain.Sign(priv, chain.Genesis(node.Params()).ID(), 5, block)
	c.finKey = &a.Key
	raw, _ := json.Marshal(AttestationParams{Height: 5, Block: hex.EncodeToString(block[:]),
		Signature: hex.EncodeToString(a.Signature)})

	if e := c.attestation(raw); e != nil || c.invalid != 0 || len(node.atts) != 1 {
		t.Fatalf("a signature the node takes: %+v, %d invalid, %d taken", e, c.invalid, len(node.atts))
	}
	node.attErr = errors.New("not the block of that height on this node's chain")
	if e := c.attestation(raw); e == nil || c.invalid != 0 {
		t.Fatalf("a signature of a block the chain left: %+v, %d invalid", e, c.invalid)
	}
	node.attErr = fmt.Errorf("refused: %w", chain.ErrUnknownSigner)
	for n := 1; n <= 3; n++ {
		if e := c.attestation(raw); e == nil || e.Code != ErrCodeInvalid || c.invalid != n {
			t.Fatalf("signature %d by a key without a seat: %+v, %d invalid", n, e, c.invalid)
		}
	}
}

// Connecting again is not a fresh start for a source that sent invalid shares.
func TestInvalidSharesOutliveTheConnection(t *testing.T) {
	node := newCheapNode(7)
	node.takesShares, node.noBlock = false, false // the target is the network's floor: a hash can miss it
	f := newFarm(t, node, ServerOptions{}).serve()
	bad := f.login("192.0.2.1")
	n := uint64(100)
	for sc := f.s.all()[0]; bad.submit(n) != -1; n++ {
		sc.setTokens(shareBurst)
		if n > 1000 {
			t.Fatal("never disconnected")
		}
	}
	f.waitConns(0)

	again := f.login("192.0.2.1")
	again.submit(100)
	if !again.isClosed(5 * time.Second) {
		t.Fatal("a source with 50 invalid shares behind it got a fresh allowance by connecting again")
	}
	f.waitConns(0)

	// Another device behind the same address: a stale share is not an invalid one, and its first
	// accepted share clears what it inherited.
	honest := f.login("192.0.2.1")
	sc := f.s.all()[0]
	job := honest.job
	honest.job = "gone"
	if code := honest.submit(1); code != ErrCodeStale {
		t.Fatalf("a stale share: %d", code)
	}
	honest.job = job
	sc.setTokens(shareBurst)
	if code := honest.submit(7); code != 0 {
		t.Fatalf("an honest share: %d", code)
	}
	for n := uint64(200); n < 210; n++ {
		sc.setTokens(shareBurst)
		if code := honest.submit(n); code != ErrCodeLowDiff {
			t.Fatalf("an invalid share after an accepted one: %d", code)
		}
	}
	if honest.isClosed(20 * time.Millisecond) {
		t.Fatal("an honest device was closed for the invalid shares of another")
	}
	// A source nobody has seen starts clean.
	f.login("192.0.2.9")
	for _, c := range f.s.all() {
		c.mu.Lock()
		if c.ip == "192.0.2.9" && (c.inherited != 0 || c.tokens != shareBurst) {
			t.Errorf("a new source inherits %d invalid shares and %v tokens", c.inherited, c.tokens)
		}
		c.mu.Unlock()
	}
}

func (c *sconn) setTokens(n float64) {
	c.mu.Lock()
	c.tokens = n
	c.mu.Unlock()
}

// The share allowance a closed connection used up is not there again for the next one, and it
// comes back at the pace of the limit.
func TestShareAllowanceOutlivesTheConnection(t *testing.T) {
	s := NewServer(newCheapNode(), ServerOptions{Log: quiet()})
	near, far := net.Pipe()
	defer near.Close()
	defer far.Close()
	first := newSconn(s, near, "192.0.2.1")
	first.tokens = 0
	s.remember(first)
	next := newSconn(s, near, "192.0.2.1")
	s.inherit(next)
	// The source owes the whole burst: the next connection has no share to send until it has earned
	// one. Were it given one, connecting again for every share would have every share checked.
	if next.tokens < 0 || next.tokens >= 1 {
		t.Fatalf("the next connection of a source in debt starts with %v shares", next.tokens)
	}
	next.loggedIn = true
	share := json.RawMessage(`{"job_id":"none","nonce":"0000000000000001"}`)
	if _, e := next.submit(share); e == nil || e.Code != ErrCodeRateLimit {
		t.Fatalf("the first share of a connection of a source in debt: %+v", e)
	}
	// It earns one at the pace of the limit, and that one gets as far as the job it names.
	next.tokensAt = next.tokensAt.Add(-time.Second)
	if _, e := next.submit(share); e == nil || e.Code != ErrCodeStale {
		t.Fatalf("a share after the wait: %+v", e)
	}
	// A source that owes less than the burst keeps what is left of it.
	s.records[next.source] = record{debt: shareBurst - 10, debtAt: time.Now()}
	part := newSconn(s, near, "192.0.2.1")
	if s.inherit(part); part.tokens < 10 || part.tokens > 11 {
		t.Fatalf("a source that owes %v starts with %v shares", shareBurst-10, part.tokens)
	}
	delete(s.records, next.source)
	// An idle connection of the same source owes nothing.
	s.remember(next)
	r := s.records[next.source]
	if r.debt > shareBurst {
		t.Fatalf("the source owes %v after one burst", r.debt)
	}
	if r = r.now(time.Now().Add(sourceMemory)); r.debt != 0 || r.invalid != 0 {
		t.Fatalf("still remembered after %v: %+v", sourceMemory, r)
	}
	s.records[next.source] = record{debtAt: time.Now().Add(-time.Hour), debt: 1}
	if s.forget(); len(s.records) != 0 {
		t.Fatal("an empty record was kept")
	}
}

// A connection that sends more messages than any device does is read more slowly, not closed.
func TestMessagesArePaced(t *testing.T) {
	f := newFarm(t, newCheapNode(), ServerOptions{}).serve()
	c := f.login("192.0.2.1")
	const extra = 25
	began := time.Now()
	go func() {
		for range int(messageBurst) + extra {
			if _, err := io.WriteString(c.conn, `{"id":5,"method":"keepalived"}`+"\n"); err != nil {
				return
			}
		}
	}()
	for n := 0; n < int(messageBurst)+extra; {
		_, id, _, ok := c.next(5 * time.Second)
		if !ok {
			t.Fatalf("closed after %d messages", n)
		}
		if id == 5 {
			n++
		}
	}
	if el := time.Since(began); el < 300*time.Millisecond {
		t.Fatalf("%d messages past the burst took %v", extra, el)
	}
}

// Vardiff that eases the target with no template in between stays within 32 bytes.
func TestTargetStaysWithin32Bytes(t *testing.T) {
	node := newCheapNode()
	c, _ := loggedIn(t, node)
	node.mu.Lock()
	node.notApplied = true
	node.mu.Unlock()
	st := c.lanes[mh.LaneG]
	for range 200 {
		st.since, st.shares = time.Now().Add(-10*time.Minute), 1
		c.vardiffLocked(st)
		c.pushJob(mh.LaneG)
	}
	if st.target.Cmp(maxTarget) > 0 {
		t.Fatalf("the target has %d bits", st.target.BitLen())
	}
	if got := clampTarget(new(big.Int).Lsh(maxTarget, 9), big.NewInt(1), nil); got.Cmp(maxTarget) != 0 {
		t.Fatalf("clampTarget lets %d bits through", got.BitLen())
	}
}

// What a device calls itself cannot write lines of the node's log or drive its terminal.
func TestDeviceNamesAreMadeSafe(t *testing.T) {
	var buf bytes.Buffer
	s := NewServer(newCheapNode(), ServerOptions{Log: log.New(&buf, "", 0)})
	near, far := net.Pipe()
	defer near.Close()
	defer far.Close()
	const evil = "x\nBLOCK FOUND\x1b[2J"
	c := newSconn(s, near, "192.0.2.1")
	raw, _ := json.Marshal(LoginParams{Login: testAddr(9) + "." + evil, Agent: evil, Lanes: []string{"G"}})
	if e := c.login(raw); e != nil {
		t.Fatal(e)
	}
	_, prog, _ := address.Decode(chain.RegTest.Bech32HRP, testAddr(3))
	s.opt.Payout = prog
	fixed := newSconn(s, near, "192.0.2.1")
	raw, _ = json.Marshal(LoginParams{Login: evil, Lanes: []string{"G"}})
	if e := fixed.login(raw); e != nil {
		t.Fatal(e)
	}
	for _, v := range []string{c.stat().Worker, c.stat().Agent, fixed.stat().Address, fixed.stat().Worker} {
		if strings.ContainsAny(v, "\n\x1b") || !strings.Contains(v, "BLOCK FOUND") {
			t.Errorf("a name came out as %q", v)
		}
	}
	for in, want := range map[string]string{"rig-1": "rig-1", "môj stroj": "môj stroj",
		strings.Repeat("a", 40): strings.Repeat("a", 32), strings.Repeat("a", 31) + "ž": strings.Repeat("a", 31)} {
		if got := clientText(in, 32); got != want {
			t.Errorf("%q came out as %q, want %q", in, got, want)
		}
	}
}

// An error of the listener that passes does not end the server.
func TestAcceptErrorIsNotTheEnd(t *testing.T) {
	emfile := &net.OpError{Op: "accept", Err: os.NewSyscallError("accept4", syscall.EMFILE)}
	f := newFarm(t, newCheapNode(), ServerOptions{})
	f.ln.next <- emfile
	f.ln.next <- emfile
	f.serve()
	f.login("192.0.2.1")

	ln := newFakeListener()
	pl := NewProxyListener(ln, []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")})
	ln.next <- emfile
	near, far := net.Pipe()
	defer far.Close()
	ln.next <- near
	if _, err := pl.Accept(); !errors.Is(err, syscall.EMFILE) {
		t.Fatalf("the first accept: %v", err)
	}
	if c, err := pl.Accept(); err != nil || c == nil {
		t.Fatalf("the accept after an error: %v", err)
	}
	ln.Close()
	if _, err := pl.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("a closed listener: %v", err)
	}
}

func TestHashrateIsOfTheLastMinutes(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	w := workWindow{since: start}
	w.add(start.Add(time.Second), 6000)
	if got := w.rate(start.Add(2 * time.Second)); got != 100 {
		t.Fatalf("a lucky first share shows %v H/s, want it over a minute at least", got)
	}
	for s := 15; s <= 3600; s += 15 {
		w.add(start.Add(time.Duration(s)*time.Second), 1500)
	}
	if got := w.rate(start.Add(time.Hour)); got < 90 || got > 110 {
		t.Fatalf("a steady 100 H/s shows as %v", got)
	}
	if got := w.rate(start.Add(time.Hour + 11*time.Minute)); got != 0 {
		t.Fatalf("a device that stopped 11 minutes ago shows %v H/s", got)
	}
}

// countingNode counts the templates asked for and can move its tip.
type countingNode struct {
	*cheapNode
	mu    sync.Mutex
	asked int
	slow  time.Duration
	err   error
}

func (n *countingNode) WorkTemplate(l mh.Lane) (*work.Template, error) {
	n.mu.Lock()
	n.asked++
	slow, err := n.slow, n.err
	n.mu.Unlock()
	time.Sleep(slow)
	if err != nil {
		return nil, err
	}
	return n.cheapNode.WorkTemplate(l)
}

func (n *countingNode) count() int { n.mu.Lock(); defer n.mu.Unlock(); return n.asked }

func (n *countingNode) moveTip(id byte) {
	n.fakeNode.mu.Lock()
	n.tip = [32]byte{id}
	n.height++
	n.fakeNode.mu.Unlock()
}

// One template a lane serves every device on a tip, and a new tip is served at once with one more;
// no device is left on the old block, and no two devices hash the same header.
func TestOneTemplateServesEveryDevice(t *testing.T) {
	node := &countingNode{cheapNode: newCheapNode(), slow: 5 * time.Millisecond}
	f := newFarm(t, node, ServerOptions{MaxPerIP: 100}).serve()
	const devices = 40
	var rigs []*client
	for range devices {
		rigs = append(rigs, f.login("192.0.2.1"))
	}
	before := node.count()
	if before > 5 {
		t.Fatalf("%d logins took %d templates", devices, before)
	}
	node.moveTip(9)
	f.s.TipChanged()
	seen := map[string]bool{}
	for i, r := range rigs {
		for {
			method, _, msg, ok := r.next(5 * time.Second)
			if !ok {
				t.Fatalf("device %d got no job on the new tip", i)
			}
			if method != "job" {
				continue
			}
			var p JobParams
			_ = json.Unmarshal(msg["params"], &p)
			j, err := JobFrom(&p)
			if err != nil {
				t.Fatal(err)
			}
			if j.PoW[4] == 9 && j.Height == 2 { // the parent's id follows the 4 B version
				if seen[p.Header] {
					t.Fatal("two devices have the same header")
				}
				seen[p.Header] = true
				break
			}
		}
	}
	if got := node.count() - before; got > 2 {
		t.Fatalf("a new tip took %d templates for %d devices", got, devices)
	}
}

// A template is made again for a round, for a new tip and once it is a few seconds old — and an
// answer from before the question is not taken: a node that refuses while it applies a block is
// asked again.
func TestTemplateIsNotKeptTooLong(t *testing.T) {
	node := &countingNode{cheapNode: newCheapNode()}
	s := NewServer(node, ServerOptions{Log: quiet()})
	get := func(since time.Time, want int, what string) {
		t.Helper()
		if _, err := s.templates.get(mh.LaneG, since); err != nil {
			t.Fatal(err)
		}
		if got := node.count(); got != want {
			t.Fatalf("%s: %d templates asked for, want %d", what, got, want)
		}
	}
	get(time.Now(), 1, "the first")
	get(time.Now().Add(-templateAge), 1, "a moment later")
	get(time.Now(), 2, "a new round")
	node.moveTip(3)
	get(time.Now().Add(-templateAge), 3, "a new tip")

	// A failing build in flight: whoever joins it asks again.
	node.moveTip(4)
	node.mu.Lock()
	node.slow, node.err = 200*time.Millisecond, work.ErrTipNotApplied
	node.mu.Unlock()
	first := make(chan error, 1)
	go func() { _, err := s.templates.get(mh.LaneG, time.Now()); first <- err }()
	for node.count() < 4 {
		time.Sleep(time.Millisecond)
	}
	node.mu.Lock()
	node.slow, node.err = 0, nil
	node.mu.Unlock()
	if _, err := s.templates.get(mh.LaneG, time.Now()); err != nil {
		t.Fatalf("a caller got the error of a build from before it asked: %v", err)
	}
	if err := <-first; !errors.Is(err, work.ErrTipNotApplied) {
		t.Fatalf("the first caller: %v", err)
	}
}

// settledNode's templates settle 3,000 shares.
type settledNode struct {
	*cheapNode
	settlement string
}

func (n *settledNode) WorkTemplate(l mh.Lane) (*work.Template, error) {
	t, err := n.cheapNode.WorkTemplate(l)
	if err == nil {
		t.Settlement = n.settlement
	}
	return t, err
}

// The devices' jobs hold one copy of the block between them: with 3,000 shares to settle a
// connection used to hold 1.3 MiB of them.
func TestJobsShareTheBlock(t *testing.T) {
	var shares []*chain.Share
	for i := range 3000 {
		s := &chain.Share{Header: chain.Header{Version: 1, Bits: chain.RegtestTargetBits, Nonce: uint64(i)},
			BodyRoot: [32]byte{byte(i), byte(i >> 8 & 1)}, Commit: chain.ShareCommit{Payout: [32]byte{byte(i), byte(i >> 8 & 1)}}}
		s.Header.MerkleRoot = chain.ShareRoot(s.BodyRoot, &s.Commit)
		shares = append(shares, s)
	}
	st, err := chain.NewSettlement(shares, 1)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(&settledNode{newCheapNode(), hex.EncodeToString(st.Serialize())}, ServerOptions{Log: quiet()})
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before := heap()
	const devices, rounds = 32, 8
	var conns []*sconn
	for i := range devices {
		near, far := net.Pipe()
		defer near.Close()
		defer far.Close()
		go io.Copy(io.Discard, far)
		c := newSconn(s, near, "192.0.2.1")
		raw, _ := json.Marshal(LoginParams{Login: testAddr(byte(i)), Lanes: []string{"C", "G"}})
		if e := c.login(raw); e != nil {
			t.Fatal(e)
		}
		conns = append(conns, c)
	}
	began := time.Now()
	for range rounds {
		since := time.Now()
		for _, c := range conns {
			c.pushJobsSince(since)
		}
	}
	took := time.Since(began) / (devices * rounds * 2)
	used := heap() - before
	runtime.KeepAlive(conns)
	t.Logf("%d devices with %d jobs each: %d kB a device, %v a job", devices, 2*rounds, used/devices/1024, took)
	if used/devices > 256<<10 {
		t.Fatalf("%d kB a device", used/devices/1024)
	}
}

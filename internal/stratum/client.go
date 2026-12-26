package stratum

import (
	"bufio"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"powmachina/internal/finkey"
	"powmachina/internal/mh"
	"powmachina/internal/safetext"
	"powmachina/internal/work"
)

// Client is the miner's stratum client — it implements miner.Feed. On an outage it reconnects.
type Client struct {
	URL   string // stratum+tcp://host:port or stratum+ssl://host:port (or host:port)
	Login string // address[.worker]
	Pass  string
	Agent string
	Log   *log.Logger
	// Finality is the miner's own finality key (nil = the server's): the blocks the miner finds carry
	// it, and the miner signs when the server says the key has a seat (`attest`). The signer never
	// signs two blocks at one height, whatever the server asks.
	Finality *finkey.Signer

	// healthySession is how long a connection must last to count as real work and start the
	// reconnect wait over (zero = the default, one minute). A field only so a test can shorten it.
	healthySession time.Duration

	mu      sync.Mutex
	conn    net.Conn
	enc     *json.Encoder
	nextID  uint64
	pending map[uint64]chan *Response
}

// maxServerText is how much of a text the server wrote the client keeps: the name of the network,
// the reason for a pause or for refusing a share. They are a few words; the cap is for a server
// that sends a few kilobytes instead.
const maxServerText = 200

// fromServer makes a text the server wrote fit to print. The miner shows these texts on a terminal
// and writes them to its log, and the server — or whoever sits on the wire of a connection without
// TLS — chooses every byte of them.
func fromServer(s string) string { return safetext.Line(s, maxServerText) }

func (c *Client) logf(format string, a ...any) {
	if c.Log != nil {
		c.Log.Printf(format, a...)
	}
}

func (c *Client) dial() (net.Conn, error) {
	u := c.URL
	useTLS := false
	switch {
	case strings.HasPrefix(u, "stratum+ssl://"), strings.HasPrefix(u, "stratum+tls://"):
		useTLS, u = true, u[strings.Index(u, "://")+3:]
	case strings.HasPrefix(u, "stratum+tcp://"):
		u = u[len("stratum+tcp://"):]
	}
	d := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	if useTLS {
		host, _, _ := net.SplitHostPort(u)
		return tls.DialWithDialer(d, "tcp", u, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
	}
	return d.Dial("tcp", u)
}

// Run implements miner.Feed: it connects, logs in and hands the jobs from the server to the miner.
func (c *Client) Run(lanes []mh.Lane, set func(mh.Lane, *work.Job), quit <-chan struct{}) error {
	backoff := time.Second
	// A session that stayed up this long was real work, not a server that takes the login and drops;
	// only such a session starts the waiting over. The back-off is for a server that cannot be used,
	// not for the sum of the outages of a process that runs for weeks — but a login alone is not
	// enough to forget it, or a server that accepts the login and hangs up is dialled once a second.
	healthySession := c.healthySession
	if healthySession == 0 {
		healthySession = time.Minute
	}
	for {
		start := time.Now()
		err := c.session(lanes, set, quit, func() {})
		for _, l := range lanes {
			set(l, nil)
		}
		select {
		case <-quit:
			return nil
		default:
		}
		var se *Error
		if errors.As(err, &se) && se.Code == ErrCodeBadLogin {
			return fmt.Errorf("stratum login rejected: %s", se.Message)
		}
		if time.Since(start) >= healthySession {
			backoff = time.Second
		}
		// The error can quote what the server sent, a line that would not parse for one.
		c.logf("stratum: %s — reconnecting in %v", safetext.Line(fmt.Sprint(err), 2*maxServerText), backoff)
		select {
		case <-quit:
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// session is one connection, from the dial to its end. loggedIn is called once the server took the login.
func (c *Client) session(lanes []mh.Lane, set func(mh.Lane, *work.Job), quit <-chan struct{}, loggedIn func()) error {
	conn, err := c.dial()
	if err != nil {
		return err
	}
	defer conn.Close()
	done := make(chan struct{})
	// The blocks the server asks the finality key to sign are signed by one worker, in the order
	// they were asked for. It is waited for before the session returns, so that nothing of this
	// connection signs or sends once the next one is up.
	var asks chan AttestParams
	if c.Finality != nil {
		asks = make(chan AttestParams, maxAttestQueue)
		signed := make(chan struct{})
		go func() {
			defer close(signed)
			for p := range asks {
				select {
				case <-done:
					continue // the connection is gone, what still waited is not signed
				default:
				}
				c.attest(p)
			}
		}()
		defer func() {
			close(asks)
			<-signed
		}()
	}
	c.mu.Lock()
	c.conn, c.enc, c.pending = conn, json.NewEncoder(conn), map[uint64]chan *Response{}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		for _, ch := range c.pending {
			close(ch)
		}
		c.conn, c.enc, c.pending = nil, nil, nil
		c.mu.Unlock()
	}()
	defer close(done)
	go func() {
		select {
		case <-quit:
			conn.Close()
		case <-done:
		}
	}()

	ls := make([]string, len(lanes))
	for i, l := range lanes {
		ls[i] = l.String()
	}
	lp := LoginParams{Login: c.Login, Pass: c.Pass, Agent: c.Agent, Lanes: ls}
	if c.Finality != nil {
		lp.FinalityKey = hex.EncodeToString(c.Finality.Pub[:])
	}
	if _, err := c.send("login", lp); err != nil {
		return err
	}
	r := bufio.NewReaderSize(conn, MaxLine)
	var in bool
	var heights attestHeights
	keep := time.NewTicker(60 * time.Second)
	defer keep.Stop()
	go func() {
		for {
			select {
			case <-done:
				return
			case <-keep.C:
				_, _ = c.send("keepalived", struct{}{})
			}
		}
	}()
	for {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Minute))
		line, err := r.ReadSlice('\n')
		if err != nil {
			return err
		}
		var msg struct {
			ID     *uint64         `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  *Error          `json:"error"`
		}
		if err := json.Unmarshal(line, &msg); err != nil {
			return fmt.Errorf("bad message from server: %w", err)
		}
		if msg.Error != nil {
			msg.Error.Message = fromServer(msg.Error.Message)
		}
		if msg.Method == "" && msg.ID != nil {
			resp := &Response{ID: *msg.ID, Result: msg.Result, Error: msg.Error}
			c.deliver(resp)
			if !in {
				if resp.Error != nil {
					return resp.Error
				}
				var res LoginResult
				_ = json.Unmarshal(resp.Result, &res)
				c.logf("stratum: connected to %s (%s)", c.URL, fromServer(res.Network))
				if res.Notice != "" {
					c.logf("UPDATE: %s", fromServer(res.Notice))
				}
				in = true
				loggedIn()
			}
			continue
		}
		switch msg.Method {
		case "job":
			var p JobParams
			if err := json.Unmarshal(msg.Params, &p); err != nil {
				return err
			}
			j, err := JobFrom(&p)
			if err != nil {
				return err
			}
			heights.job(j.Height)
			set(j.Lane, j)
		case "attest":
			var p AttestParams
			if asks == nil || json.Unmarshal(msg.Params, &p) != nil {
				continue
			}
			sign, why := heights.ask(p.Height, in)
			if sign {
				select {
				case asks <- p:
					heights.queued(p.Height)
				default:
					why = "too many blocks are waiting to be signed"
				}
			}
			if why != "" {
				c.logf("finality: not signing height %d: %s", p.Height, why)
			}
		case "pause":
			var p PauseParams
			if err := json.Unmarshal(msg.Params, &p); err == nil {
				if l, ok := ParseLane(p.Lane); ok {
					set(l, nil)
					c.logf("lane %s: paused by server: %s", l, fromServer(p.Reason))
				}
			}
		}
	}
}

func (c *Client) send(method string, params any) (chan *Response, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.enc == nil {
		return nil, errors.New("not connected")
	}
	c.nextID++
	id := c.nextID
	ch := make(chan *Response, 1)
	c.pending[id] = ch
	_ = c.conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
	if err := c.enc.Encode(Request{ID: &id, Method: method, Params: raw}); err != nil {
		delete(c.pending, id)
		return nil, err
	}
	return ch, nil
}

func (c *Client) deliver(r *Response) {
	c.mu.Lock()
	ch := c.pending[r.ID]
	delete(c.pending, r.ID)
	c.mu.Unlock()
	if ch != nil {
		ch <- r
	}
}

// maxAttestQueue is how many blocks wait for the finality key at most. A server asks for one a block,
// and the key signs in milliseconds; the room is for a server slow to take the signatures.
const maxAttestQueue = 16

// attestHeights is what one connection has told the client about heights: the highest height of a job
// it sent and the highest height it had the key asked to sign.
//
// The key signs one block a height and nothing below the last height it signed (finkey.Signer), so
// a height far above the chain signed once would make it refuse every real one. A server asks for
// the block at the finality depth below its tip, and the job it sends is for the block after the
// tip: an honest request is always below the height of a job. One above every job the connection
// has sent is therefore not signed, and before the first job none is.
//
// The height of a job is the server's word too. How far ahead a job may be believed is the key's own
// limit, counted from the clock and from what it signed before (finkey.Signer.SetPace).
type attestHeights struct {
	haveJob   bool
	top       uint64 // the highest height of a job
	haveAsked bool
	asked     uint64 // the highest height handed to the signing worker
	refused   uint64 // the last height refused, which the log already has (with logged)
	logged    bool
}

func (a *attestHeights) job(height uint64) {
	if !a.haveJob || height > a.top {
		a.haveJob, a.top = true, height
	}
}

// ask tells whether a request to sign `height` goes to the key. why is what to log when it does
// not; it is empty for a request that is only a repeat — a height already handed over, or one below
// it, which the server asked for before — and for a refusal already logged for that height.
func (a *attestHeights) ask(height uint64, loggedIn bool) (sign bool, why string) {
	switch {
	case !loggedIn:
		why = "the server asked before it took the login"
	case !a.haveJob:
		why = "the server has sent no job yet"
	case height > a.top:
		why = fmt.Sprintf("it is above the height of every job the server sent (%d)", a.top)
	case a.haveAsked && height <= a.asked:
		return false, ""
	default:
		return true, ""
	}
	if a.logged && a.refused == height {
		return false, ""
	}
	a.logged, a.refused = true, height
	return false, why
}

func (a *attestHeights) queued(height uint64) { a.haveAsked, a.asked = true, height }

// attest signs the block the server named and sends the signature back. A server that asks for a
// second block at a height the key already signed is told nothing: the signer refuses, and the log
// says so — an honest server never asks for that.
func (c *Client) attest(p AttestParams) {
	if c.Finality == nil {
		return
	}
	raw, err := hex.DecodeString(p.Block)
	if err != nil || len(raw) != 32 {
		return
	}
	var id [32]byte
	copy(id[:], raw)
	a, err := c.Finality.Sign(p.Height, id)
	if err != nil {
		c.logf("finality: not signing height %d (%x…): %v", p.Height, id[:6], err)
		return
	}
	ch, err := c.send("attestation", AttestationParams{Height: a.Height, Block: p.Block, Signature: hex.EncodeToString(a.Signature)})
	if err != nil {
		return
	}
	select {
	case r, ok := <-ch:
		if !ok {
			return
		}
		if r.Error != nil {
			c.logf("finality: the server refused the signature of height %d: %s", p.Height, r.Error.Message)
			return
		}
		c.logf("finality: signed height %d (%x…)", p.Height, id[:6])
	case <-time.After(30 * time.Second):
	}
}

// ReportHashrate tells the server how fast a lane is hashing. Nothing waits for the answer: a server
// that does not know the method says so, and the miner mines on.
func (c *Client) ReportHashrate(lane mh.Lane, hps float64) {
	_, _ = c.send("hashrate", HashrateParams{Lane: lane.String(), Hashrate: hps})
}

// Submit implements miner.Feed.
func (c *Client) Submit(j *work.Job, nonce uint64) (bool, bool, error) {
	ch, err := c.send("submit", SubmitParams{JobID: j.ID, Nonce: FormatNonce(nonce)})
	if err != nil {
		return false, false, err
	}
	select {
	case r, ok := <-ch:
		if !ok {
			return false, false, errors.New("connection closed")
		}
		if r.Error != nil {
			if r.Error.Code != ErrCodeStale && r.Error.Code != ErrCodeRateLimit {
				c.logf("lane %s: share rejected: %s", j.Lane, r.Error.Message)
			}
			return false, false, nil
		}
		var res SubmitResult
		_ = json.Unmarshal(r.Result, &res)
		if res.Block {
			c.logf("BLOCK FOUND: lane %s, height %d", j.Lane, j.Height)
		}
		return true, res.Block, nil
	case <-time.After(30 * time.Second):
		return false, false, errors.New("submit timed out")
	}
}

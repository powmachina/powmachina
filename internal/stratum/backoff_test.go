package stratum

import (
	"bufio"
	"log"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"powmachina/internal/mh"
	"powmachina/internal/work"
)

// A server that takes the login and then drops the connection at once is not a working server:
// the reconnect wait has to grow, or the client dials it about once a second for ever. A login
// alone does not count as a session that worked.
func TestReconnectWaitDoesNotResetOnLoginAlone(t *testing.T) {
	var id atomic.Uint64
	addr := scriptedServer(t, func(c net.Conn, r *bufio.Reader) {
		// Take the login and hang up at once — far shorter than a healthy session.
		n := id.Add(1)
		sendLine(c, Response{ID: n, Result: []byte(`{"network":"regtest"}`)})
	})
	var buf logBuf
	c := &Client{URL: addr, Login: "x", Log: log.New(&buf, "", 0)}
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- c.Run([]mh.Lane{mh.LaneC}, func(mh.Lane, *work.Job) {}, quit) }()

	// The wait must climb past the first step even though every connection logs in.
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(buf.String(), "reconnecting in 2s") {
		if time.Now().After(deadline) {
			t.Fatalf("the wait did not grow after login-and-drop:\n%s", buf.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(quit)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A session that lasts past healthySession is real work: the next reconnect starts over from the
// shortest wait, so a long-running miner does not inherit the back-off of an old blip.
func TestReconnectWaitResetsAfterAHealthySession(t *testing.T) {
	var id atomic.Uint64
	addr := scriptedServer(t, func(c net.Conn, r *bufio.Reader) {
		n := id.Add(1)
		sendLine(c, Response{ID: n, Result: []byte(`{"network":"regtest"}`)})
		time.Sleep(250 * time.Millisecond) // hold the connection open past healthySession, then drop
	})
	var buf logBuf
	c := &Client{URL: addr, Login: "x", Log: log.New(&buf, "", 0), healthySession: 150 * time.Millisecond}
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- c.Run([]mh.Lane{mh.LaneC}, func(mh.Lane, *work.Job) {}, quit) }()

	deadline := time.Now().Add(20 * time.Second)
	for strings.Count(buf.String(), "reconnecting in") < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("the client did not reconnect three times:\n%s", buf.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(quit)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Every session lasted longer than healthySession, so every reconnect is the shortest one.
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "reconnecting in") && !strings.HasSuffix(line, "reconnecting in 1s") {
			t.Fatalf("a reconnect after a healthy session waits longer than the first one: %q", line)
		}
	}
}

// A server that cannot be reached is still asked less and less often.
func TestReconnectWaitGrowsWithoutALogin(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // nothing listens here any more
	var buf logBuf
	c := &Client{URL: addr, Login: "x", Log: log.New(&buf, "", 0)}
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- c.Run([]mh.Lane{mh.LaneC}, func(mh.Lane, *work.Job) {}, quit) }()
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(buf.String(), "reconnecting in 2s") {
		if time.Now().After(deadline) {
			t.Fatalf("the wait did not grow:\n%s", buf.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(quit)
	<-done
}

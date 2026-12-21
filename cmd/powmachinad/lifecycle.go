package main

import (
	"context"
	"errors"
	"net/http"
	"time"

	"powmachina/internal/p2p"
)

// errNodeClosing is returned by functions that have no business starting because the node is shutting down.
var errNodeClosing = errors.New("the node is shutting down")

// Tracking goroutines and connections so `Close` knows what to wait for.
//
// The reason is concrete: after `Close` the connection goroutines kept running and writing
// into closed storage and into a freed epoch cache. In CI that produced `pebble: closed` and
// `assignment to entry in nil map` — under load during shutdown that is a normal state, not a
// theoretical one. Waiting for the maintenance loops was enough, for the connection goroutines
// it was not: those are created for every incoming and outgoing connection.
//
// `Add` has to come **before** `go` and under the same lock `Close` closes `n.closing` under —
// otherwise a goroutine registers only after `Wait` has finished.

// goTracked starts `fn` as a goroutine that `Close` will wait for. It returns false when the
// node is already closing — then `fn` does not run at all and the caller has to clean up.
func (n *Node) goTracked(fn func()) bool {
	n.mu.Lock()
	select {
	case <-n.closing:
		n.mu.Unlock()
		return false
	default:
	}
	n.loops.Add(1)
	n.mu.Unlock()

	go func() {
		defer n.loops.Done()
		fn()
	}()
	return true
}

// addLive registers an open connection. It returns false when the node is closing — then the
// connection must not be served, because it would write into closed storage.
func (n *Node) addLive(c *p2p.Conn) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	select {
	case <-n.closing:
		return false
	default:
	}
	n.live[c] = struct{}{}
	return true
}

func (n *Node) removeLive(c *p2p.Conn) {
	n.mu.Lock()
	delete(n.live, c)
	n.mu.Unlock()
}

// stopOnClose registers a server Close stops, and waits for, before it closes anything else. A
// node that is already closing stops it right away.
func (n *Node) stopOnClose(stop func()) {
	n.stopMu.Lock()
	if n.serversStopped {
		n.stopMu.Unlock()
		stop()
		return
	}
	n.stopFirst = append(n.stopFirst, stop)
	n.stopMu.Unlock()
}

// stopServers stops the registered servers, the last registered first. Each stop returns only
// once the server's goroutines have.
func (n *Node) stopServers() {
	n.stopMu.Lock()
	stops := n.stopFirst
	n.stopFirst, n.serversStopped = nil, true
	n.stopMu.Unlock()
	for i := len(stops) - 1; i >= 0; i-- {
		stops[i]()
	}
}

// shutdownHTTP stops an HTTP server and waits for the requests in progress, a few seconds at
// most; after that the connections are cut. The handlers read the store, so they have to be done
// before it closes.
func shutdownHTTP(srv *http.Server) func() {
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			_ = srv.Close()
		}
	}
}

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"sync"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/stratum"
)

// A node with a busy stratum server shuts down without touching its closed store.
//
// On 2026-12-21 `docker compose stop` of a mainnet stratum node ended in "panic: pebble: closed":
// the stratum server's watch loop went on building templates (WorkTemplate → CreditPayouts → the
// store) after Node.Close had closed the store. Here the tip is kicked all the time, a miner is
// logged in so every kick builds templates, and other goroutines ask for templates straight
// through Close: Close stops the server first and waits for it, and a template asked for after
// the store is closed is an error.
func TestCloseWithBusyStratumDoesNotTouchClosedStore(t *testing.T) {
	for round := range 3 {
		node, _, err := OpenNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := node.MineBlocks(3); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := stratum.NewServer(node, stratum.ServerOptions{Payout: make([]byte, chain.PubkeyBytes),
			Log: log.New(io.Discard, "", 0)})
		node.SetStratum(srv)
		go func() { _ = srv.Serve(ln) }()

		// A miner on both lanes, reading whatever it is sent.
		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		id := uint64(1)
		params, _ := json.Marshal(stratum.LoginParams{Login: "rig", Lanes: []string{"C", "G"}})
		if err := json.NewEncoder(conn).Encode(stratum.Request{ID: &id, Method: "login", Params: params}); err != nil {
			t.Fatal(err)
		}
		gotJob := make(chan struct{}, 1)
		go func() {
			r := bufio.NewReader(conn)
			for {
				line, err := r.ReadBytes('\n')
				if err != nil {
					return
				}
				var m struct{ Method string }
				if json.Unmarshal(line, &m) == nil && m.Method == "job" {
					select {
					case gotJob <- struct{}{}:
					default:
					}
				}
			}
		}()
		select {
		case <-gotJob:
		case <-time.After(10 * time.Second):
			t.Fatal("the miner got no job")
		}

		stop := make(chan struct{})
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					srv.TipChanged()
					_, err := node.WorkTemplate(mh.Lanes[round%2])
					if err != nil && !errors.Is(err, errNodeClosing) && !errors.Is(err, errEpochsClosed) {
						// Before the store closes a template may fail for its own reasons; after,
						// only as "closing".
						node.applyMu.RLock()
						closed := node.storeClosed
						node.applyMu.RUnlock()
						if closed {
							t.Errorf("a template after the store closed: %v", err)
							return
						}
					}
				}
			}()
		}
		time.Sleep(200 * time.Millisecond)

		done := make(chan struct{})
		go func() {
			node.Close()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("Close did not finish")
		}
		// The templates go on being asked for after Close: every one is an error now.
		time.Sleep(50 * time.Millisecond)
		if _, err := node.WorkTemplate(mh.LaneG); !errors.Is(err, errNodeClosing) {
			t.Fatalf("a template after Close: %v, want errNodeClosing", err)
		}
		close(stop)
		wg.Wait()
		conn.Close()
		srv.Close() // again: idempotent, and it returns at once
	}
}

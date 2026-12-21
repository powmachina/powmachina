package main

import (
	"net"
	"os"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/p2p"
)

// The wait for a missing body, the warning about it and the park it ends in are visible in /metrics:
// on launch day they were only in the log, one node at a time.
func TestMetricsFollowAMissingBody(t *testing.T) {
	src := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer src.Close()
	if err := src.MineBlocks(3); err != nil {
		t.Fatal(err)
	}
	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()
	feedBranch(t, node, src, 1, 2)
	headerOnly(t, node, src, 3, 3)
	fakeConn(t, node, "198.51.100.1", 1) // somebody to ask — a node with no peers parks nothing

	now := time.Now()
	scrape := func(at time.Time) map[string]float64 { return parseMetrics(t, node.metrics(at)) }
	if v := scrape(now)["powm_body_wait_seconds"]; v != 0 {
		t.Fatalf("body wait before the driver ran: %v", v)
	}
	node.SyncBodiesOnce(now)
	vals := scrape(now.Add(5 * time.Second))
	if vals["powm_body_wait_seconds"] != 5 || vals["powm_body_stall_warnings_total"] != 0 || vals["powm_blocks_parked_total"] != 0 {
		t.Fatalf("after 5 s: wait %v, warnings %v, parked %v", vals["powm_body_wait_seconds"],
			vals["powm_body_stall_warnings_total"], vals["powm_blocks_parked_total"])
	}

	node.SyncBodiesOnce(now.Add(bodyStallWarn + time.Second))
	if v := scrape(now.Add(bodyStallWarn + time.Second))["powm_body_stall_warnings_total"]; v != 1 {
		t.Fatalf("stall warnings after %v: %v, want 1", bodyStallWarn+time.Second, v)
	}

	at := now.Add(bodyParkAfter + time.Second)
	node.SyncBodiesOnce(at)
	vals = scrape(at)
	if vals["powm_blocks_parked_total"] != 1 || vals["powm_body_wait_seconds"] != 0 {
		t.Fatalf("after the park: parked %v, wait %v", vals["powm_blocks_parked_total"], vals["powm_body_wait_seconds"])
	}
}

// timeoutConn is a connection whose every write runs into its deadline at once.
type timeoutConn struct{ net.Conn }

func (timeoutConn) Write([]byte) (int, error) { return 0, os.ErrDeadlineExceeded }

// A send that runs into the write deadline is counted: it is a peer that hangs up because it did not
// read, the failure the launch day's slow nodes caused.
func TestSendTimeoutsAreCounted(t *testing.T) {
	near, far := net.Pipe()
	defer far.Close()
	conn := p2p.NewConn(timeoutConn{near}, chain.RegTest.Magic)
	before := sendTimeouts.Load()
	sendAsync(conn, &p2p.Message{Command: p2p.CmdPing, Payload: make([]byte, p2p.PingPayloadSize)})
	deadline := time.Now().Add(5 * time.Second)
	for sendTimeouts.Load() == before {
		if time.Now().After(deadline) {
			t.Fatal("a send past its deadline was not counted")
		}
		time.Sleep(time.Millisecond)
	}
	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()
	if got := parseMetrics(t, node.metrics(time.Now()))["powm_peer_write_timeouts_total"]; got < 1 {
		t.Fatalf("powm_peer_write_timeouts_total = %v", got)
	}
}

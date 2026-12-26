package main

import (
	"net"
	"strings"
	"testing"

	"powmachina/internal/chain"
	"powmachina/internal/miner"
	"powmachina/internal/nodeclient"
)

// A first solo start usually meets a node without its RPC. The error then has to say how the
// node is started, with the port of the network the miner was started for.
func TestUnreachableNodeSaysHowToStartOne(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	_, err = nodeclient.New("http://"+addr, "").Network()
	if err == nil {
		t.Fatal("a closed port answered")
	}
	hint := nodeHint(err, chain.TestNet)
	if !strings.Contains(hint, "powmachinad -testnet -rpc 127.0.0.1:17697") {
		t.Fatalf("the hint for testnet: %q", hint)
	}
	if hint := nodeHint(err, chain.MainNet); !strings.Contains(hint, "powmachinad -rpc 127.0.0.1:7697") {
		t.Fatalf("the hint for mainnet: %q", hint)
	}

	// A node that answered and said something else is not a node that is missing.
	if hint := nodeHint(&net.OpError{Op: "read"}, chain.TestNet); hint != "" {
		t.Fatalf("a hint for an error that is not a refused connection: %q", hint)
	}
}

// A finality key of the miner's own over a connection without TLS is said once at the start; with
// TLS, or without a key of its own, there is nothing to say.
func TestPlainPoolWithAFinalityKeyIsWarnedAbout(t *testing.T) {
	for _, pool := range []string{"stratum+tcp://pool.example:7699", "pool.example:7699"} {
		if w := plainPoolWarning(pool, true); !strings.Contains(w, "not encrypted") || strings.Contains(w, "\n") {
			t.Errorf("%s with a key: %q — want one line that says the connection is not encrypted", pool, w)
		}
		if w := plainPoolWarning(pool, false); w != "" {
			t.Errorf("%s without a key: %q", pool, w)
		}
	}
	for _, pool := range []string{"stratum+ssl://pool.example:7699", "stratum+tls://pool.example:7699"} {
		if w := plainPoolWarning(pool, true); w != "" {
			t.Errorf("%s with a key: %q", pool, w)
		}
	}
}

// The status lines keep the beginning scripts read, and add what was late and what was never sent.
func TestTallyKeepsItsBeginning(t *testing.T) {
	m := miner.New(miner.Options{Threads: -1})
	m.Accepted.Store(7)
	m.Rejected.Store(2)
	m.Blocks.Store(1)
	m.Stale.Store(3)
	if got, want := tally(m), "accepted 7, rejected 2, blocks 1, stale 3"; got != want {
		t.Fatalf("the tally is %q, want %q", got, want)
	}
	m.Dropped.Store(4)
	if got, want := tally(m), "accepted 7, rejected 2, blocks 1, stale 3, dropped 4"; got != want {
		t.Fatalf("the tally with dropped shares is %q, want %q", got, want)
	}
}

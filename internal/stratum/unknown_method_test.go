package stratum

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"powmachina/internal/chain"
)

// An unknown method is answered with a fixed string, never the method name the client sent,
// so a client that does not read cannot pin MaxLine of heap per queued reply. Before a login an
// unknown method also ends the connection — there is no reason to send anything but a login first.
func TestUnknownMethodDoesNotEchoAndClosesBeforeLogin(t *testing.T) {
	node := &cheapNode{fakeNode: &fakeNode{tip: chain.RegtestGenesis().ID()}, good: map[uint64]bool{}}
	_, m := serveMiner(t, node)

	long := strings.Repeat("A", MaxLine/2)
	m.send(long, struct{}{})

	method, _, msg, ok := m.next(3 * time.Second)
	if !ok {
		t.Fatal("no reply to the unknown method")
	}
	if method != "" {
		t.Fatalf("expected a reply, got a request for %q", method)
	}
	var e Error
	if err := json.Unmarshal(msg["error"], &e); err != nil {
		t.Fatalf("the reply carried no error: %s", msg["error"])
	}
	if strings.Contains(e.Message, "A") {
		t.Fatalf("the reply echoed the method name back (%d bytes)", len(e.Message))
	}
	// Pre-login the connection is closed: the read side reaches EOF.
	if _, _, _, ok := m.next(3 * time.Second); ok {
		t.Fatal("the connection stayed open after an unknown method before login")
	}
}

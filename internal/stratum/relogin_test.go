package stratum

import (
	"encoding/json"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
)

// A connection logs in once. A second login is refused and ends the connection; the pusher, which
// may still owe a lane of the first login its job, is not touched by it.
func TestSecondLoginIsRefused(t *testing.T) {
	node := &gatedNode{cheapNode: &cheapNode{fakeNode: &fakeNode{tip: chain.RegtestGenesis().ID()}, good: map[uint64]bool{}}}
	node.hold()
	_, m := serveMiner(t, node)
	t.Cleanup(node.release)
	first := m.send("login", LoginParams{Login: testAddr(9) + ".rig", Lanes: []string{"C", "G"}})
	second := m.send("login", LoginParams{Login: testAddr(9) + ".rig", Lanes: []string{"C"}})
	for _, want := range []struct {
		id      uint64
		refused bool
	}{{first, false}, {second, true}} {
		_, id, msg, ok := m.next(5 * time.Second)
		if !ok || id != want.id {
			t.Fatalf("no reply to login %d (got %d, %v)", want.id, id, ok)
		}
		var e *Error
		_ = json.Unmarshal(msg["error"], &e)
		if (e != nil) != want.refused {
			t.Fatalf("login %d: error %s", want.id, msg["error"])
		}
		if want.refused {
			node.release() // the pusher goes on with the first login's lanes
		}
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case _, open := <-m.lines:
			if !open {
				return
			}
		case <-deadline:
			t.Fatal("the connection stays open after a second login")
		}
	}
}

// A job for a lane the connection does not have is no job, not a crash of the node.
func TestNoJobForAForeignLane(t *testing.T) {
	node := &cheapNode{fakeNode: &fakeNode{tip: chain.RegtestGenesis().ID()}, good: map[uint64]bool{}}
	c, _ := loggedIn(t, node) // lane G only
	c.pushJob(mh.LaneC)
}

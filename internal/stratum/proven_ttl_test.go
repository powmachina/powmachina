package stratum

import (
	"testing"
	"time"
)

// A connection whose work was accepted keeps its place only while the work is recent. Once a
// full server's places are all held by connections that proved once and then went quiet past
// provenTTL, a newcomer is admitted again rather than refused for ever.
func TestStaleProvenWorkStopsHoldingAPlace(t *testing.T) {
	f := newFarm(t, newCheapNode(7), ServerOptions{MaxConns: 3}).serve()
	for range 3 {
		c := f.login("203.0.113.5")
		if code := c.submit(7); code != 0 {
			t.Fatalf("share: %d", code)
		}
	}
	// While the work is fresh a newcomer is refused — that behaviour still protects a
	// device that keeps proving.
	if c := f.connect("198.51.100.1"); !c.isClosed(5 * time.Second) {
		t.Fatal("a newcomer was admitted while every place held fresh accepted work")
	}

	// Age every place's accepted work past provenTTL: now it no longer holds the place.
	stale := time.Now().Add(-provenTTL - time.Minute).UnixNano()
	for _, sc := range f.s.all() {
		sc.provenAt.Store(stale)
	}
	if c := f.connect("198.51.100.2"); c.isClosed(5 * time.Second) {
		t.Fatal("a newcomer was refused though every place held only stale accepted work")
	}
}

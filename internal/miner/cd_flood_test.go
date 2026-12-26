package miner

import (
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
)

// The replacement for TestCardBlocksSurviveAFloodOfShares once a header's blocks after the first keep
// to the pace: every hash is a share, one in 64 a block, and the block of a launch that lies
// behind more shares than the pace lets through is still submitted.
func TestCardBlockSurvivesAFloodOfShares(t *testing.T) {
	if raceEnabled {
		t.Skip("the fake card hashes with the reference code")
	}
	const bits = 0x2003ffff // one hash in 64 is a block
	block, err := chain.CompactToTarget(bits)
	if err != nil {
		t.Fatal(err)
	}
	feed := newHandFeed()
	m := New(Options{Params: chain.RegTest, Threads: -1, GPUs: []GPU{&fakeGPU{}}, Log: log.New(io.Discard, "", 0)})
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- m.Run(feed, quit) }()
	defer func() { close(quit); <-done }()
	<-feed.ready
	v := mh.NewLightVerifier(0, mh.TestProfile)
	h := mh.NewHasher()
	defer h.Close()
	proved := 0
	for try := 0; try < 40 && proved < 3; try++ {
		j := testJob(mh.LaneG, fmt.Sprintf("flood%d", try), true)
		binary.LittleEndian.PutUint32(j.PoW[72:76], bits)
		before := m.DeviceHashes[1].Load()
		feed.set(mh.LaneG, j)
		first := m.lanes[mh.LaneG].job.Load().base
		// the first block of the task, by the reference, within its first three launches
		at := -1
		for i := 0; i < 192 && at < 0; i++ {
			hdr := j.PoW
			out, err := h.Hash(v, &hdr, first+uint64(i), mh.LaneG)
			if err != nil {
				t.Fatal(err)
			}
			if mh.MeetsTarget(&out, &block) {
				at = i
			}
		}
		if at < 8 {
			continue // none, or one the pace lets through anyway
		}
		for deadline := time.Now().Add(time.Minute); m.DeviceHashes[1].Load() < before+64*4; {
			if time.Now().After(deadline) {
				t.Fatal("the card never finished its launches")
			}
			time.Sleep(10 * time.Millisecond)
		}
		ok := false
		for deadline := time.Now().Add(10 * time.Second); !ok && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			for _, s := range feed.sent(j) {
				ok = ok || s.nonce == first+uint64(at)
			}
		}
		if !ok {
			t.Fatalf("job %d: the block at nonce +%d, behind %d shares, was never submitted (%d submits)", try, at, at, len(feed.sent(j)))
		}
		proved++
	}
	if proved < 3 {
		t.Fatalf("only %d jobs had a block behind the pace", proved)
	}
}

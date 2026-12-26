package stratum

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"log"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/finkey"
	"powmachina/internal/mh"
	"powmachina/internal/work"
)

// A server may ask the miner's finality key to sign only below the height of a job it has sent, and
// only once it took the login. The key never signs below the last height it signed, so one request
// for the last height there is — signed, and written to the record on disk — used to make the key
// refuse every block of the real chain from then on. What is asked for honestly is signed in the
// order asked, and a height asked for twice is signed once.
func TestAttestIsSignedOnlyBelowTheHeightOfAJob(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	gid := chain.RegtestGenesis().ID()
	record := filepath.Join(t.TempDir(), "finality.signed")
	signer := finkey.New(priv, gid, record)

	job := func(c net.Conn, height uint64) {
		sendLine(c, map[string]any{"method": "job", "params": JobParams{JobID: "G", Lane: "G", Height: height,
			Header: strings.Repeat("00", mh.HeaderBytes), Target: strings.Repeat("00", 32)}})
	}
	attest := func(c net.Conn, height uint64) {
		sendLine(c, map[string]any{"method": "attest", "params": AttestParams{Height: height, Block: strings.Repeat("ab", 32)}})
	}
	got := make(chan uint64, 64)
	addr := scriptedServer(t, func(c net.Conn, r *bufio.Reader) {
		// The signatures that arrive; each is answered only after the next requests went out.
		go func() {
			for {
				line, err := r.ReadBytes('\n')
				if err != nil {
					return
				}
				var req Request
				if json.Unmarshal(line, &req) != nil || req.ID == nil || req.Method != "attestation" {
					continue
				}
				var p AttestationParams
				_ = json.Unmarshal(req.Params, &p)
				got <- p.Height
				time.Sleep(20 * time.Millisecond)
				sendLine(c, Response{ID: *req.ID, Result: json.RawMessage(`{}`)})
			}
		}()
		// Before the login is answered nothing is signed, whatever the jobs say.
		job(c, 3)
		attest(c, 2)
		sendLine(c, map[string]any{"id": 1, "result": LoginResult{ID: "s", Network: "regtest"}})
		job(c, 10)
		// Above every job: the last height there is, twice, and the one just past the job.
		attest(c, math.MaxUint64)
		attest(c, math.MaxUint64)
		attest(c, 11)
		// What an honest server asks, one height after the other, and two of them again.
		for _, h := range []uint64{4, 5, 6, 7, 6, 7} {
			attest(c, h)
		}
		// A new tip, and its height may be asked for.
		job(c, 12)
		attest(c, 11)
		time.Sleep(10 * time.Second)
	})

	buf := &logBuf{}
	cl := &Client{URL: addr, Login: "x", Log: log.New(buf, "", 0), Finality: signer}
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- cl.Run([]mh.Lane{mh.LaneG}, func(mh.Lane, *work.Job) {}, quit) }()
	defer func() { close(quit); <-done }()

	for _, want := range []uint64{4, 5, 6, 7, 11} {
		select {
		case h := <-got:
			if h != want {
				t.Fatalf("the miner signed height %d, want %d next\n%s", h, want, buf.String())
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("no signature of height %d arrived\n%s", want, buf.String())
		}
	}
	select {
	case h := <-got:
		t.Fatalf("the miner signed height %d as well", h)
	case <-time.After(300 * time.Millisecond):
	}

	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	var rec struct {
		Height uint64 `json:"height"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Height != 11 {
		t.Fatalf("the record of the last signed height is %s (%v), want height 11", raw, err)
	}
	// The key still signs the next block of the chain.
	if _, err := signer.Sign(12, [32]byte{1}); err != nil {
		t.Fatalf("the key refuses the next height: %v", err)
	}

	text := buf.String()
	for want, times := range map[string]int{
		"not signing height 2: the server asked before it took the login":       1,
		"not signing height 18446744073709551615: it is above the height":       1,
		"not signing height 11: it is above the height of every job the server": 1,
	} {
		if n := strings.Count(text, want); n != times {
			t.Errorf("the log has %q %d times, want %d:\n%s", want, n, times, text)
		}
	}
	if strings.Contains(text, "the key already signed") {
		t.Errorf("a request reached the key out of order or twice:\n%s", text)
	}
}

// The height of a job is what the server says it is. A server that sends a job far above the chain
// and asks for a height below it gets no signature: the key holds to what the clock allows the
// chain, and goes on signing the real one.
func TestAttestBelowAJobFarAboveTheChainIsNotSigned(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	record := filepath.Join(t.TempDir(), "finality.signed")
	signer := finkey.New(priv, chain.RegtestGenesis().ID(), record)
	// A chain an hour old: 120 blocks by its target, 240 at most, and the margin.
	signer.SetPace(time.Now().Add(-time.Hour), 30*time.Second, nil)
	top := uint64(finkey.PaceFactor*120 + finkey.PaceMargin)

	got := make(chan uint64, 8)
	addr := scriptedServer(t, func(c net.Conn, r *bufio.Reader) {
		go func() {
			for {
				line, err := r.ReadBytes('\n')
				if err != nil {
					return
				}
				var req Request
				if json.Unmarshal(line, &req) != nil || req.ID == nil || req.Method != "attestation" {
					continue
				}
				var p AttestationParams
				_ = json.Unmarshal(req.Params, &p)
				got <- p.Height
				sendLine(c, Response{ID: *req.ID, Result: json.RawMessage(`{}`)})
			}
		}()
		sendLine(c, map[string]any{"id": 1, "result": LoginResult{ID: "s", Network: "regtest"}})
		sendLine(c, map[string]any{"method": "job", "params": JobParams{JobID: "G", Lane: "G", Height: 1 << 40,
			Header: strings.Repeat("00", mh.HeaderBytes), Target: strings.Repeat("00", 32)}})
		for _, h := range []uint64{100, top + 10, 1<<40 - 1} {
			sendLine(c, map[string]any{"method": "attest", "params": AttestParams{Height: h, Block: strings.Repeat("ab", 32)}})
		}
		time.Sleep(10 * time.Second)
	})

	buf := &logBuf{}
	cl := &Client{URL: addr, Login: "x", Log: log.New(buf, "", 0), Finality: signer}
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- cl.Run([]mh.Lane{mh.LaneG}, func(mh.Lane, *work.Job) {}, quit) }()
	defer func() { close(quit); <-done }()

	select {
	case h := <-got:
		if h != 100 {
			t.Fatalf("the miner signed height %d, want 100\n%s", h, buf.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("no signature of height 100 arrived\n%s", buf.String())
	}
	deadline := time.Now().Add(10 * time.Second)
	for strings.Count(buf.String(), "further than the chain can have come") < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("the two heights above the limit were not refused:\n%s", buf.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case h := <-got:
		t.Fatalf("the miner signed height %d as well", h)
	default:
	}
	// The key was not moved: the next block of the chain is still signed.
	if _, err := signer.Sign(101, [32]byte{1}); err != nil {
		t.Fatalf("the key refuses the next height: %v", err)
	}
}

// The rule by itself: nothing before the first job, nothing above the highest job, a repeat is
// dropped without a word and the same refusal is logged once.
func TestAttestHeights(t *testing.T) {
	var a attestHeights
	if sign, why := a.ask(1, true); sign || why == "" {
		t.Fatal("a request before the first job was not refused")
	}
	a.job(9)
	a.job(7) // a job for a lower height does not lower the limit
	if sign, _ := a.ask(9, true); !sign {
		t.Fatal("the height of a job may be asked for")
	}
	a.queued(9)
	if sign, why := a.ask(9, true); sign || why != "" {
		t.Fatalf("a repeat: sign %v, log %q — want neither", sign, why)
	}
	if sign, why := a.ask(10, true); sign || why == "" {
		t.Fatal("a height above every job was not refused")
	}
	if sign, why := a.ask(10, true); sign || why != "" {
		t.Fatalf("the same refusal again: sign %v, log %q — want neither", sign, why)
	}
}

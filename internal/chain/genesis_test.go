package chain

import (
	"encoding/hex"
	"testing"
	"time"

	"powmachina/internal/mh"
)

// The genesis is the root of trust. If its ID changed, a node with another binary would silently
// run on a different network — and it would only show up as peers not understanding each other.
// Hence a golden test.
func TestGenesisIDsAreFixed(t *testing.T) {
	want := map[string]string{
		"testnet": "7b583e3469af40fa9aff8f3f1d7f5986be9c6f97781c1ab77b81db96a2e97128",
		// The regtest genesis depends on RegtestTargetBits (the bits are part of the header). A
		// datadir made with different bits is refused as "a datadir from another network", which
		// is exactly what this test protects.
		"regtest": "03c4ab1dc7087a26131c1ca472f2eefa33f7d95f03233c9d5b8489122c48c2fc",
	}
	got := map[string]string{
		"testnet": hex.EncodeToString(idOf(TestnetGenesis())),
		"regtest": hex.EncodeToString(idOf(RegtestGenesis())),
	}
	for name, w := range want {
		t.Logf("%s genesis = %s", name, got[name])
		if w != "" && got[name] != w {
			t.Fatalf("%s genesis %s, expected %s", name, got[name], w)
		}
	}
	if got["testnet"] == got["regtest"] {
		t.Fatal("testnet and regtest have the same genesis")
	}
	if TestNet.Magic == RegTest.Magic || TestNet.Magic == MainNet.Magic {
		t.Fatal("the networks' magic numbers overlap")
	}
}

func idOf(h *Header) []byte {
	id := h.ID()
	return id[:]
}

// Genesis(params) has to return what the network really uses.
func TestGenesisForNetwork(t *testing.T) {
	if got := Genesis(TestNet); got == nil || got.ID() != TestnetGenesis().ID() {
		t.Fatal("Genesis(TestNet) did not return the testnet genesis")
	}
	if got := Genesis(RegTest); got == nil || got.ID() != RegtestGenesis().ID() {
		t.Fatal("Genesis(RegTest) did not return the regtest genesis")
	}
	if got := Genesis(MainNet); got == nil || got.ID() != MainnetGenesis().ID() {
		t.Fatal("Genesis(MainNet) did not return the mainnet genesis")
	}
}

// The mainnet root is pinned: the ID every binary has to print, the launch time and the floor in
// the header. A change here is a different network.
func TestMainnetGenesisIsPinned(t *testing.T) {
	g := MainnetGenesis()
	if id := g.ID(); hex.EncodeToString(id[:]) != "bfcc83e3c12946b4869f0ec3ce6f5c18a7ec80fca7d3acfa1704982929d486c3" {
		t.Fatalf("the mainnet genesis ID is %x", id)
	}
	if got := time.Unix(int64(g.Time), 0).UTC(); !got.Equal(time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("the mainnet genesis time is %s", got)
	}
	if g.Bits != MaxTargetBits || g.Height != 0 || g.Nonce != 0 || g.Lane != mh.LaneC {
		t.Fatalf("the mainnet genesis header %+v", g)
	}
	if MainnetGenesis().ID() == TestnetGenesis().ID() {
		t.Fatal("mainnet and testnet share a root")
	}
}

// Every lane of mainnet starts from its own seed: a zero would fall back to the floor, and the
// launch would open at 65,536 hashes a block. A seed has to be at least as hard as the floor.
func TestMainnetHasLaneSeeds(t *testing.T) {
	floor, err := Work(MaxTargetBits)
	if err != nil {
		t.Fatal(err)
	}
	for lane, b := range MainNet.GenesisLaneBits {
		if b == 0 {
			t.Fatalf("lane %d has no seed difficulty", lane)
		}
		w, err := Work(b)
		if err != nil || w.Cmp(floor) < 0 {
			t.Fatalf("lane %d seed %08x is easier than the floor (%v)", lane, b, err)
		}
	}
}

// Testnet runs on the mainnet parameters — that is its whole point. Regtest does not.
func TestTestnetUsesMainnetParams(t *testing.T) {
	if TestNet.PowLimitBits != MainNet.PowLimitBits {
		t.Fatalf("testnet PowLimit %08x, mainnet %08x", TestNet.PowLimitBits, MainNet.PowLimitBits)
	}
	if TestNet.DagProfile != (mh.DagProfile{}) {
		t.Fatalf("testnet has its own DAG profile %+v, expected the mainnet one", TestNet.DagProfile)
	}
	if TestnetGenesis().Bits != MainNet.PowLimitBits {
		t.Fatalf("the testnet genesis has bits %08x", TestnetGenesis().Bits)
	}
}

package store

import (
	"path/filepath"
	"testing"

	"powmachina/internal/chain"
)

// chainOnGenesis builds blocks following the regtest genesis. Nothing is validated —
// the storage is being tested, not consensus.
func chainOnGenesis(n int) []*chain.Block {
	params := chain.RegTest
	g := chain.RegtestGenesis()
	prev := g.ID()
	blocks := make([]*chain.Block, 0, n)
	for i := range n {
		h := uint64(i + 1)
		var extra [32]byte
		extra[0] = byte(h)
		key := make([]byte, 32)
		key[0] = byte(h % 7)
		b := &chain.Block{
			Header: &chain.Header{
				Version: 1, PrevBlock: prev, Bits: chain.RegtestTargetBits,
				Height: uint32(h), Time: g.Time + uint32(h)*120, Lane: 1,
			},
			Txs: []*chain.Tx{chain.BuildCoinbase(h, nil, extra, params)},
		}
		b.Txs[0].Outputs = append(b.Txs[0].Outputs, chain.TxOut{Value: 1, Script: key})
		b.Seal()
		prev = b.Header.ID()
		blocks = append(blocks, b)
	}
	return blocks
}

// A node that mines blocks or receives them whole never goes through PutHeader — it goes through
// PutBlock + ApplyBlockDirect. If that path did not move the verified-headers mark, it would stay
// at the genesis and Restore would report height 0 after a restart: the node would throw away a
// chain it has in full on disk and start syncing from scratch.
//
// Only a restart shows it — hence a node that mines 25 blocks and comes back up.
func TestRestoreAfterMiningPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "chain")
	g := chain.RegtestGenesis()
	blocks := chainOnGenesis(25)

	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.InitGenesis(g); err != nil {
		t.Fatal(err)
	}
	for _, b := range blocks {
		if err := s.PutBlock(b); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ApplyBlockDirect(b); err != nil {
			t.Fatalf("block %d: %v", b.Header.Height, err)
		}
	}
	// The header mark must not lag behind the applied tip — that is the invariant.
	ht, err := s.HeaderTip()
	if err != nil {
		t.Fatalf("headerTip: %v", err)
	}
	tip, err := s.Tip()
	if err != nil {
		t.Fatalf("tip: %v", err)
	}
	if ht.Height < tip.Height {
		t.Fatalf("headerTip is at height %d, the tip at %d — Restore turns that into a resync",
			ht.Height, tip.Height)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	hc := chain.NewHeaderChain(chain.RegTest, g, nil)
	height, err := s2.Restore(hc)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if height != 25 {
		t.Fatalf("the restore ended at height %d, there are 25 on disk", height)
	}
	if _, h, _ := hc.Tip(); h != 25 {
		t.Fatalf("HeaderChain is at height %d, the storage at 25 — the node would run with two different tips", h)
	}
}

// A datadir with the header mark at the genesis and the applied tip high up. Restore has to
// recover from it rather than throw it away — otherwise such a node would resync from scratch.
func TestRestoreRecoversStaleHeaderTip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "chain")
	g := chain.RegtestGenesis()
	blocks := chainOnGenesis(10)

	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.InitGenesis(g); err != nil {
		t.Fatal(err)
	}
	for _, b := range blocks {
		if err := s.PutBlock(b); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ApplyBlockDirect(b); err != nil {
			t.Fatal(err)
		}
	}
	// Put the header mark back at the genesis.
	gid := g.ID()
	if err := s.db.Set(keyHeaderTip, encodeTip(Tip{ID: gid, Height: 0}), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	height, err := s2.Restore(chain.NewHeaderChain(chain.RegTest, g, nil))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if height != 10 {
		t.Fatalf("the restore ended at height %d, there are 10 on disk", height)
	}
}

// The time a header was accepted at outlives a restart: MESS defends a branch for as long as the
// node has held it, and a restart must make that neither longer nor shorter. A header stored without
// a time — a datadir from before it was kept — comes back with none.
func TestRestoreKeepsWhenHeadersWereAccepted(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "chain")
	g := chain.RegtestGenesis()
	blocks := chainOnGenesis(30)
	accepted := func(h uint32) int64 { return int64(g.Time) + 1_000_000 + int64(h)*7 }

	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.InitGenesis(g); err != nil {
		t.Fatal(err)
	}
	// The node as it ran: the chain decides the time, the storage keeps it.
	hc := chain.NewHeaderChain(chain.RegTest, g, nil)
	var branch []BranchEntry
	for _, b := range blocks {
		h := b.Header
		if h.Height <= 10 { // stored by a binary that kept no time
			if err := hc.LoadHeader(h); err != nil {
				t.Fatal(err)
			}
			if err := s.PutHeader(h); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := hc.LoadHeaderSeen(h, accepted(h.Height)); err != nil {
				t.Fatal(err)
			}
			seen, ok := hc.SeenAt(h.ID())
			if !ok {
				t.Fatalf("height %d: the chain has no time", h.Height)
			}
			if err := s.PutHeaderSeen(h, seen); err != nil {
				t.Fatal(err)
			}
		}
		branch = append(branch, BranchEntry{Height: uint64(h.Height), ID: h.ID()})
	}
	if err := s.SetActiveBranch(branch); err != nil {
		t.Fatal(err)
	}
	// Storing the header again, or its body, does not move the time or take it away.
	if err := s.PutHeader(blocks[19].Header); err != nil {
		t.Fatal(err)
	}
	if err := s.PutBlock(blocks[20]); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	for restart := 1; restart <= 2; restart++ {
		s2, err := Open(dir)
		if err != nil {
			t.Fatalf("restart %d: %v", restart, err)
		}
		hc2 := chain.NewHeaderChain(chain.RegTest, g, nil)
		if height, err := s2.Restore(hc2); err != nil || height != 30 {
			t.Fatalf("restart %d: the restore ended at height %d: %v", restart, height, err)
		}
		for _, b := range blocks {
			h := b.Header
			seen, ok := hc2.SeenAt(h.ID())
			switch {
			case h.Height <= 10 && ok:
				t.Fatalf("restart %d, height %d: a time nobody stored came back (%d)", restart, h.Height, seen)
			case h.Height > 10 && (!ok || seen != accepted(h.Height)):
				t.Fatalf("restart %d, height %d: accepted at %d, restored as %d (%v)",
					restart, h.Height, accepted(h.Height), seen, ok)
			}
		}
		if err := s2.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// The times live beside the headers, not in them: a binary from before they were kept opens the
// directory and reads every header as it always did. That is what makes going back a version safe.
func TestAcceptedTimesLeaveTheHeaderRecordsAlone(t *testing.T) {
	if schemaVersion != 2 {
		t.Fatalf("the schema version is %d: an older binary refuses the directory", schemaVersion)
	}
	g := chain.RegtestGenesis()
	blocks := chainOnGenesis(5)
	s, err := OpenMem()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.InitGenesis(g); err != nil {
		t.Fatal(err)
	}
	var branch []BranchEntry
	for _, b := range blocks {
		if err := s.PutHeaderSeen(b.Header, 1_800_000_000); err != nil {
			t.Fatal(err)
		}
		branch = append(branch, BranchEntry{Height: uint64(b.Header.Height), ID: b.Header.ID()})
	}
	if err := s.SetActiveBranch(branch); err != nil {
		t.Fatal(err)
	}
	// The restore of a binary that knows nothing of the times: the index, the header, LoadHeader.
	hc := chain.NewHeaderChain(chain.RegTest, g, nil)
	for _, b := range blocks {
		id, err := s.BlockIDAt(uint64(b.Header.Height))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := s.get(keyWithID(prefixHeader, id))
		if err != nil {
			t.Fatal(err)
		}
		if want := b.Header.Serialize(); string(raw) != string(want[:]) {
			t.Fatalf("height %d: the header record is %d bytes, not the header alone", b.Header.Height, len(raw))
		}
		hdr, err := s.Header(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := hc.LoadHeader(hdr); err != nil {
			t.Fatal(err)
		}
	}
	if _, h, _ := hc.Tip(); h != 5 {
		t.Fatalf("the chain is at height %d", h)
	}
	// A record that is not eight bytes is no time at all.
	id := blocks[0].Header.ID()
	if err := s.db.Set(keyWithID(prefixSeen, id), []byte{1, 2, 3}, nil); err != nil {
		t.Fatal(err)
	}
	if seen, ok := s.Seen(id); ok {
		t.Fatalf("a damaged record is read as the time %d", seen)
	}
}

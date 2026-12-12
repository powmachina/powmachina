package store

import (
	"powmachina/internal/chain"
	"testing"
)

func TestRestoreProgressPreservesState(t *testing.T) {
	s, err := OpenMem()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	g := chain.RegtestGenesis()
	if err := s.InitGenesis(g); err != nil {
		t.Fatal(err)
	}
	var branch []BranchEntry
	for _, b := range chainOnGenesis(2050) {
		if err := s.PutHeader(b.Header); err != nil {
			t.Fatal(err)
		}
		branch = append(branch, BranchEntry{Height: uint64(b.Header.Height), ID: b.Header.ID()})
	}
	if err := s.SetActiveBranch(branch); err != nil {
		t.Fatal(err)
	}
	var calls [][2]uint64
	hc := chain.NewHeaderChain(chain.RegTest, g, nil)
	h, err := s.RestoreWithProgress(hc, func(done, total uint64) { calls = append(calls, [2]uint64{done, total}) })
	if err != nil || h != 2050 {
		t.Fatalf("restore: height %d err %v", h, err)
	}
	want := [][2]uint64{{0, 2050}, {1024, 2050}, {2048, 2050}, {2050, 2050}}
	if len(calls) != len(want) {
		t.Fatalf("callbacks: %v", calls)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Fatalf("progress: %v", calls)
		}
	}
	original := chain.NewHeaderChain(chain.RegTest, g, nil)
	if _, err := s.Restore(original); err != nil {
		t.Fatal(err)
	}
	_, _, id1 := hc.Tip()
	_, _, id2 := original.Tip()
	if id1 != id2 || hc.Work().Cmp(original.Work()) != 0 {
		t.Fatal("progress altered restored state")
	}
	tip, err := s.Tip()
	if err != nil || tip.Height != 0 {
		t.Fatal("headers were reported/applied as block bodies")
	}
}

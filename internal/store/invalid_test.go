package store

import (
	"testing"
)

// The mark on an invalid block has to survive closing the storage and the body has to disappear —
// otherwise the node hands it out to peers on request and would be spreading an invalid block.
func TestMarkInvalidPersistsAndDropsBody(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	blocks := testChain(3)
	if err := s.PutBlock(blocks[2]); err != nil {
		t.Fatal(err)
	}
	id := blocks[2].Header.ID()
	if !s.HasBody(id) {
		t.Fatal("setup: the body was not stored")
	}

	if err := s.MarkInvalid(id); err != nil {
		t.Fatal(err)
	}
	if !s.IsInvalid(id) {
		t.Fatal("the block is not marked")
	}
	if s.HasBody(id) {
		t.Fatal("the invalid block's body stayed in the storage")
	}
	ids, err := s.InvalidIDs()
	if err != nil || len(ids) != 1 || ids[0] != id {
		t.Fatalf("the list of marked blocks: %d (%v)", len(ids), err)
	}
	s.Close()

	again, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if !again.IsInvalid(id) {
		t.Fatal("the mark did not survive closing the storage")
	}
	// The header stays — the node refuses the header by it without downloading the body.
	if _, err := again.Header(id); err != nil {
		t.Fatalf("the header should not have been deleted: %v", err)
	}
}

// Clean storage has nothing marked and the list is empty, not an error.
func TestInvalidIDsEmpty(t *testing.T) {
	s, err := OpenMem()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ids, err := s.InvalidIDs()
	if err != nil || len(ids) != 0 {
		t.Fatalf("expected an empty list, got %d (%v)", len(ids), err)
	}
}

// Marks made under one set of rules do not outlive it: the same fingerprint keeps them across a
// restart, another one drops them — once, and the new marks stay.
func TestReconsiderInvalidDropsMarksOfOtherRules(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	blocks := testChain(4)
	oldRules, newRules := []byte{1}, []byte{2}

	// A datadir from before the fingerprint was kept: its marks go once.
	if err := s.MarkInvalid(blocks[2].Header.ID()); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ReconsiderInvalid(oldRules); err != nil || n != 1 {
		t.Fatalf("a datadir without a fingerprint: dropped %d (%v), want 1", n, err)
	}

	for _, b := range blocks[2:4] {
		if err := s.MarkInvalid(b.Header.ID()); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	// The same rules after a restart: the marks stay.
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.ReconsiderInvalid(oldRules); err != nil || n != 0 {
		t.Fatalf("the same rules: dropped %d (%v), want 0", n, err)
	}
	if ids, _ := s.InvalidIDs(); len(ids) != 2 {
		t.Fatalf("%d marks after a restart under the same rules, want 2", len(ids))
	}
	s.Close()

	// Other rules: the marks go, and the headers stay.
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n, err := s.ReconsiderInvalid(newRules); err != nil || n != 2 {
		t.Fatalf("other rules: dropped %d (%v), want 2", n, err)
	}
	if ids, _ := s.InvalidIDs(); len(ids) != 0 || s.IsInvalid(blocks[2].Header.ID()) {
		t.Fatalf("%d marks left under other rules", len(ids))
	}
	// What is marked from now on is marked under the new rules.
	if err := s.MarkInvalid(blocks[3].Header.ID()); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ReconsiderInvalid(newRules); err != nil || n != 0 {
		t.Fatalf("the new rules again: dropped %d (%v), want 0", n, err)
	}
	if n, err := s.ClearInvalid(); err != nil || n != 1 {
		t.Fatalf("ClearInvalid dropped %d (%v), want 1", n, err)
	}
	if n, err := s.ReconsiderInvalid(newRules); err != nil || n != 0 {
		t.Fatalf("ClearInvalid touched the fingerprint: dropped %d (%v)", n, err)
	}
}

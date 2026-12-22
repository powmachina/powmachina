package chain

import (
	"crypto/ed25519"
	"errors"
	"testing"
)

// A key caught signing twice is caught once: what else it signs is neither filed nor another proof.
func TestACaughtKeyMakesOneProof(t *testing.T) {
	a := finalityKey(1)
	q := quorumsOf(window{}.mined(1, 400, a))(100)
	f := NewFinalityState([32]byte{})
	proofs := 0
	for i := range 20 {
		ev, err := f.Add(Sign(a, [32]byte{}, 100, blockID(byte(i+1))), q)
		if ev != nil {
			proofs++
		}
		if i > 1 && !errors.Is(err, ErrDuplicateAttestation) {
			t.Fatalf("signature %d of a caught key: %v", i+1, err)
		}
	}
	if proofs != 1 || !f.IsCaught(pubOf(a)) || len(f.seen) != 2 {
		t.Fatalf("%d proofs, caught %v, %d signatures kept", proofs, f.IsCaught(pubOf(a)), len(f.seen))
	}
}

// While finality stands still the attested heights pile up; an attestation looks at its own and at
// the newest ones, and still finalizes.
func TestUpdateNewestLooksAtAFewHeights(t *testing.T) {
	a, b := finalityKey(1), finalityKey(2)
	w := window{}
	for h := uint64(1); h <= 1200; h++ {
		w = w.mined(h, h, []ed25519.PrivateKey{a, b}[h/2%2])
	}
	quorums := quorumsOf(w)
	f := NewFinalityState([32]byte{})
	id := func(h uint64) [32]byte { return [32]byte{byte(h), byte(h >> 8), 7} }
	lookup := func(h uint64) ([32]byte, bool) { return id(h), true }
	for h := uint64(100); h < 1100; h++ { // one of two keys: not enough
		if _, err := f.Add(Sign(a, [32]byte{}, h, id(h)), quorums(h)); err != nil {
			t.Fatal(err)
		}
	}
	asked := 0
	count := func(h uint64) *Quorum { asked++; return quorums(h) }
	f.UpdateNewest(1190, 1099, 4, lookup, count, nil)
	if _, _, ok := f.Finalized(); ok || asked > 5 {
		t.Fatalf("final %v, %d quorums asked for", ok, asked)
	}
	// The missing signature arrives for an old height.
	if _, err := f.Add(Sign(b, [32]byte{}, 500, id(500)), quorums(500)); err != nil {
		t.Fatal(err)
	}
	asked = 0
	f.UpdateNewest(1190, 500, 4, lookup, count, nil)
	if h, _, ok := f.Finalized(); !ok || h != 500 || asked > 5 {
		t.Fatalf("final %d (%v), %d quorums asked for", h, ok, asked)
	}
}

// One heavy share does not beat the margin between siblings by itself.
func TestAHeavyShareIsNotAMajority(t *testing.T) {
	p := NewSharePool(100)
	for w := uint8(0); w <= MaxShareWeight; w++ {
		s := &Share{Header: Header{Height: 5, PrevBlock: [32]byte{w + 1}}, Commit: ShareCommit{Weight: w}}
		p.Add(s, [32]byte{})
		if got := p.Votes([32]byte{w + 1}); got != min(uint64(1)<<w, MaxVoteUnits) || got > SiblingVoteMargin/4 {
			t.Fatalf("a share of weight %d votes with %d", w, got)
		}
	}
	p.Expire(5 + ShareExpiry)
	if len(p.votes) != 0 {
		t.Fatalf("%d vote counts left after the shares expired", len(p.votes))
	}
}

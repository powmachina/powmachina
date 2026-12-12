package chain

import (
	"errors"
	"math/big"
	"testing"

	"powmachina/internal/mh"
)

type countingHasher struct{ n *int }

func (c countingHasher) PoWHash(*Header) ([32]byte, error) { *c.n++; return [32]byte{0xaa}, nil }

func TestSharePool(t *testing.T) {
	_, hs, share := settleChain(t)
	tip := uint64(hs[len(hs)-1].Height)
	p := NewSharePool(3)
	a, b, c, d := share(1, 1, mh.LaneC, 1), share(3, 1, mh.LaneG, 2), share(7, 2, mh.LaneC, 3), share(8, 2, mh.LaneG, 4)
	for _, s := range []*Share{a, b, c} {
		if !p.Add(s, [32]byte{byte(s.Header.Nonce)}) {
			t.Fatalf("share %d was not taken", s.Header.Nonce)
		}
	}
	if p.Add(a, [32]byte{}) || p.Add(d, [32]byte{}) {
		t.Fatal("a duplicate or a share over the cap was taken")
	}

	// The cache answers what it has and asks for the rest.
	calls := 0
	h := p.PoWHash(countingHasher{&calls})
	if got, _ := h.PoWHash(&b.Header); got != ([32]byte{2}) || calls != 0 {
		t.Fatalf("a pooled share's hash: %x after %d calls", got[:1], calls)
	}
	if got, _ := h.PoWHash(&d.Header); got != ([32]byte{0xaa}) || calls != 1 {
		t.Fatal("a share the pool does not have was not computed")
	}

	// The oldest first; what is off the branch or settled stays out.
	all := p.Candidates(func([32]byte) bool { return true }, nil, 10)
	if len(all) != 3 || all[0] != c || all[2] != a {
		t.Fatal("the candidates are not oldest first")
	}
	if got := p.Candidates(func(prev [32]byte) bool { return prev != b.Header.PrevBlock },
		func(id [32]byte) bool { return id == a.ID() }, 10); len(got) != 1 || got[0] != c {
		t.Fatalf("%d candidates off the branch and settled filtered out, expected only the third", len(got))
	}
	if got := p.Candidates(func([32]byte) bool { return true }, nil, 2); len(got) != 2 || got[0] != c {
		t.Fatal("the cap did not keep the oldest")
	}

	// c builds 7 below the next block: still in. One block later it is 8 below the next: still in,
	// it is the deepest a block may include. One more and it leaves.
	if p.Expire(tip) != 0 || p.Expire(tip+1) != 0 || p.Expire(tip+2) != 1 || p.Has(c.ID()) {
		t.Fatal("the expiry is not the inclusion depth")
	}
	if _, err := NewSettlement([]*Share{c}, tip+3); !errors.Is(err, ErrShareDepth) {
		t.Fatal("the expired share could still be encoded")
	}
}

// WorkWhere is the stratum server's estimate summed by payout and lane: a share stands for
// 2^256 / (its share target + 1) hashes, whatever its weight, and a parent off the branch is left out.
func TestSharePoolWork(t *testing.T) {
	_, _, share := settleChain(t)
	p := NewSharePool(10)
	a, b, c := share(1, 1, mh.LaneC, 1), share(3, 1, mh.LaneG, 2), share(2, 2, mh.LaneG, 3)
	b.Commit.Weight = 3
	for _, s := range []*Share{a, b, c} {
		p.Add(s, [32]byte{byte(s.Header.Nonce)})
	}
	expected := func(s *Share) *big.Int {
		tgt, err := ShareTarget(s.Header.Bits, s.Commit.Weight)
		if err != nil {
			t.Fatal(err)
		}
		bound := new(big.Int).Add(new(big.Int).SetBytes(tgt[:]), big.NewInt(1))
		return new(big.Int).Quo(new(big.Int).Lsh(big.NewInt(1), 256), bound)
	}
	w := p.WorkWhere(nil)
	one, two := w[a.Commit.Payout], w[c.Commit.Payout]
	if one.Shares != 2 || one.Work[mh.LaneC].Cmp(expected(a)) != 0 || one.Work[mh.LaneG].Cmp(expected(b)) != 0 {
		t.Fatalf("payout 1: %+v", one)
	}
	if two.Shares != 1 || two.Work[mh.LaneC] != nil || two.Work[mh.LaneG].Cmp(expected(c)) != 0 {
		t.Fatalf("payout 2: %+v", two)
	}
	if a.Header.Bits == b.Header.Bits {
		if want := new(big.Int).Lsh(expected(a), uint(b.Commit.Weight-a.Commit.Weight)); expected(b).Cmp(want) != 0 {
			t.Fatalf("a weight %d share is not 2^%d times the work of a weight %d one", b.Commit.Weight,
				b.Commit.Weight-a.Commit.Weight, a.Commit.Weight)
		}
	}
	off := p.WorkWhere(func(prev [32]byte) bool { return prev != c.Header.PrevBlock })
	if _, ok := off[c.Commit.Payout]; ok {
		t.Fatal("a share off the branch was counted")
	}
}

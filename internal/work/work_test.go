package work

import (
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
)

func template(height uint64) *Template {
	return &Template{Height: height, Lane: "G", Bits: fmt.Sprintf("%08x", chain.RegtestTargetBits),
		PrevBlock: strings.Repeat("00", 32), MinTime: 1_700_000_001, CreditRoot: strings.Repeat("00", 32)}
}

// A header carries its height in 32 bits. A template with a height past that would be cut short in
// the header and its epoch would be one nothing can be built for, so no job is made of it.
func TestTemplateWithAHeightThatDoesNotFitAHeaderIsRefused(t *testing.T) {
	payout := make([]byte, 32)

	j, err := Build(template(1<<32-1), payout, chain.RegTest)
	if err != nil {
		t.Fatalf("the last height a header can carry: %v", err)
	}
	if uint64(j.Header.Height) != j.Height || !mh.ValidEpoch(j.Epoch) {
		t.Fatalf("height %d in the job, %d in its header, epoch %d", j.Height, j.Header.Height, j.Epoch)
	}

	for _, height := range []uint64{1 << 32, (1<<42 - 256) * mh.EpochBlocks, 1<<64 - 1} {
		if j, err := Build(template(height), payout, chain.RegTest); err == nil {
			t.Fatalf("height %d gave a job with header height %d and epoch %d", height, j.Header.Height, j.Epoch)
		}
	}
}

// The header carries the version the node asked for: that is where the fork signal bits come
// from. A node that does not send one gets the base version, as before.
func TestJobCarriesTheVersionFromTheTemplate(t *testing.T) {
	payout := make([]byte, 32)

	old := template(10)
	j, err := Build(old, payout, chain.RegTest)
	if err != nil {
		t.Fatal(err)
	}
	if j.Header.Version != chain.VersionBase {
		t.Fatalf("no version in the template: header version %#x, expected %#x", j.Header.Version, chain.VersionBase)
	}

	signalling := template(10)
	signalling.Version = chain.VersionBase | 1<<20
	j, err = Build(signalling, payout, chain.RegTest)
	if err != nil {
		t.Fatal(err)
	}
	if j.Header.Version != signalling.Version {
		t.Fatalf("header version %#x, the template asked for %#x", j.Header.Version, signalling.Version)
	}
	// The version is part of what is hashed, so the PoW input has to carry it too.
	if got := uint32(j.PoW[0]) | uint32(j.PoW[1])<<8 | uint32(j.PoW[2])<<16 | uint32(j.PoW[3])<<24; got != signalling.Version {
		t.Fatalf("the PoW input carries version %#x, expected %#x", got, signalling.Version)
	}
}

// The payout and the finality key are under the PoW: the block a job makes carries them in its
// share commitment and its root commits to them.
func TestJobCommitsToThePayoutAndTheKey(t *testing.T) {
	payout := make([]byte, 32)
	payout[0] = 7
	tpl := template(5)
	key := [32]byte{9}
	tpl.FinalityKey = hex.EncodeToString(key[:])
	j, err := Build(tpl, payout, chain.RegTest)
	if err != nil {
		t.Fatal(err)
	}
	b := j.Block(1)
	if err := b.CheckRoot(); err != nil {
		t.Fatalf("the job's block: %v", err)
	}
	if b.Share.Payout[0] != 7 || b.Share.FinalityKey != key {
		t.Fatal("the commitment does not carry the payout and the key")
	}
	if _, err := Build(template(5), payout[:20], chain.RegTest); err == nil {
		t.Fatal("a payout that is not a 32 B program was taken")
	}
}

// The jobs of one template share its decoded transactions and settlement, and each still makes a
// block of its own: another coinbase, a root that commits to it, the same body at every call.
func TestJobsOfATemplateShareItsBody(t *testing.T) {
	tpl := template(5)
	tpl.TakesShares = true
	tx := &chain.Tx{Version: 1, Inputs: []chain.TxIn{{PrevTxID: [32]byte{1}}},
		Outputs: []chain.TxOut{{Value: 1, Script: make([]byte, 32)}}}
	tpl.Txs = []string{hex.EncodeToString(tx.Serialize())}
	var shares []*chain.Share
	for i := range 40 {
		s := &chain.Share{BodyRoot: [32]byte{3}, Commit: chain.ShareCommit{Payout: [32]byte{byte(i % 4), 1}}}
		s.Header = chain.Header{Version: 1, Height: 4, Bits: chain.RegtestTargetBits, Time: 1_700_000_000, Nonce: uint64(i)}
		s.Header.MerkleRoot = chain.ShareRoot(s.BodyRoot, &s.Commit)
		shares = append(shares, s)
	}
	st, err := chain.NewSettlement(shares, 5)
	if err != nil {
		t.Fatal(err)
	}
	tpl.Settlement = hex.EncodeToString(st.Serialize())
	tpl.Payouts = []Payout{{Value: 7, Script: strings.Repeat("05", 32)}}

	p, err := Prepare(tpl, chain.RegTest)
	if err != nil {
		t.Fatal(err)
	}
	var blocks []*chain.Block
	for i := range 2 {
		payout := make([]byte, 32)
		payout[0] = byte(i)
		j, err := p.BuildShares(payout, 1, "")
		if err != nil {
			t.Fatal(err)
		}
		b := j.Block(9)
		if err := b.CheckRoot(); err != nil {
			t.Fatalf("job %d: %v", i, err)
		}
		if len(b.Txs) != 2 || len(b.Settlement.Shares) != 40 || j.Block(9).Txs[0].TxID() != b.Txs[0].TxID() {
			t.Fatalf("job %d: %d transactions, %d shares, or a coinbase that changes", i, len(b.Txs), len(b.Settlement.Shares))
		}
		if j.Coinbase().TxID() != b.Txs[0].TxID() || len(b.Txs[0].Outputs) != 3 {
			t.Fatalf("job %d: the coinbase has %d outputs, want the dev fee, a payout and the commitment", i, len(b.Txs[0].Outputs))
		}
		blocks = append(blocks, b)
	}
	if blocks[0].Txs[1] != blocks[1].Txs[1] || &blocks[0].Settlement.Shares[0] != &blocks[1].Settlement.Shares[0] {
		t.Fatal("each job has its own copy of the template's body")
	}
	if blocks[0].Txs[0].TxID() == blocks[1].Txs[0].TxID() {
		t.Fatal("two jobs have the same coinbase")
	}
}

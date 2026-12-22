package rpc

import (
	"encoding/hex"
	"testing"

	"powmachina/internal/chain"
	"powmachina/internal/store"
)

// rewardNode has one block, and knows what it paid when paid is set.
type rewardNode struct {
	fakeBackend
	b    *chain.Block
	paid *BlockReward
}

func (n *rewardNode) Block([32]byte) (*chain.Block, bool)           { return n.b, true }
func (n *rewardNode) HeaderAt(uint64) ([32]byte, bool)              { return n.b.Header.ID(), true }
func (n *rewardNode) BlockReward(*chain.Block) (*BlockReward, bool) { return n.paid, n.paid != nil }
func (n *rewardNode) addrOf(p [32]byte) string                      { a, _ := n.AddressOf(0, p[:]); return a }
func (n *rewardNode) Tx([32]byte) (*chain.Tx, *chain.Block, uint32, error) {
	return n.b.Txs[0], n.b, 0, nil
}

func TestGetBlockTellsWhereTheRewardWent(t *testing.T) {
	finder, other := [32]byte{1}, [32]byte{2}
	var shares []*chain.Share
	for i, p := range [][32]byte{finder, other} {
		s := &chain.Share{Header: chain.Header{Version: 1, Height: 3666, Bits: chain.RegtestTargetBits, Nonce: uint64(i)},
			BodyRoot: p, Commit: chain.ShareCommit{Payout: p, Weight: 3}}
		s.Header.MerkleRoot = chain.ShareRoot(s.BodyRoot, &s.Commit)
		shares = append(shares, s)
	}
	st, err := chain.NewSettlement(shares, 3667)
	if err != nil {
		t.Fatal(err)
	}
	n := &rewardNode{b: &chain.Block{Header: &chain.Header{Version: 1, Height: 3667}, Settlement: *st,
		Share: chain.ShareCommit{Payout: finder, Weight: 1}}}
	n.height = 3667
	n.b.Txs = []*chain.Tx{chain.BuildCoinbase(3667, []chain.TxOut{{Value: 5, Script: other[:]}}, [32]byte{}, chain.RegTest)}
	srv := NewServer(n, "")

	type answer struct {
		Result struct {
			Reward struct {
				Subsidy       int64  `json:"subsidy_cogs"`
				DevFee        int64  `json:"dev_fee_cogs"`
				DevFeeAddress string `json:"dev_fee_address"`
				Pot           *int64 `json:"pot_cogs"`
				Divisor       int64  `json:"pot_divisor"`
				Closer        struct {
					Shares int    `json:"shares"`
					Units  uint64 `json:"units"`
					Credit *int64 `json:"credit_cogs"`
				} `json:"closer"`
			} `json:"reward"`
			Settlement struct {
				Units  uint64 `json:"units"`
				Miners []struct {
					Address string `json:"address"`
					Units   uint64 `json:"units"`
					Credit  *int64 `json:"credit_cogs"`
				} `json:"miners"`
			} `json:"settlement"`
			VOut []struct {
				Address string `json:"address"`
				DevFee  bool   `json:"dev_fee"`
			} `json:"vout"`
		} `json:"result"`
	}
	var a answer
	callJSON(t, srv, "getblock", map[string]any{"height": 3667}, &a)
	r := a.Result.Reward
	// The mainnet's block 3667: 1.834 POWM, 0.0917 of it the dev fee.
	if r.Subsidy != 183_400_000 || r.DevFee != 9_170_000 {
		t.Errorf("subsidy %d, dev fee %d", r.Subsidy, r.DevFee)
	}
	p := chain.RegTest
	devFee, _ := n.AddressOf(0, p.DevFeeScriptAt(3667))
	if r.DevFeeAddress != devFee || r.Closer.Shares != 2 || r.Closer.Units != 10 {
		t.Errorf("the reward: %+v", r)
	}
	if r.Pot != nil || r.Closer.Credit != nil || a.Result.Settlement.Miners[0].Credit != nil {
		t.Error("numbers the node does not know")
	}

	n.paid = &BlockReward{Pot: 480_000, Price: 10, Units: 18, Paid: 180, Credits: map[[32]byte]int64{finder: 100, other: 80}}
	a = answer{}
	callJSON(t, srv, "getblock", map[string]any{"height": 3667}, &a)
	r = a.Result.Reward
	if r.Pot == nil || *r.Pot != 480_000 || r.Divisor != 48000 || r.Closer.Credit == nil || *r.Closer.Credit != 100 {
		t.Errorf("the reward: %+v", r)
	}
	// The settlement stays the body's shares: pools and explorers read it as such.
	if s := a.Result.Settlement; s.Units != 16 || len(s.Miners) != 2 {
		t.Errorf("the settlement: %+v", s)
	}
	for _, m := range a.Result.Settlement.Miners {
		want := map[string]int64{n.addrOf(finder): 100, n.addrOf(other): 80}[m.Address]
		if m.Units != 8 || m.Credit == nil || *m.Credit != want {
			t.Errorf("miner %s: %+v", m.Address, m)
		}
	}

	a = answer{}
	id := n.b.Txs[0].TxID()
	callJSON(t, srv, "getrawtransaction", map[string]any{"txid": hex.EncodeToString(id[:])}, &a)
	if v := a.Result.VOut; len(v) != 2 || !v[0].DevFee || v[0].Address != devFee || v[1].DevFee {
		t.Errorf("the outputs: %+v", v)
	}
}

// pagedNode is an address with two movements a block from height 100 down to 1.
type pagedNode struct{ fakeBackend }

func (n *pagedNode) Address(_ string, before uint64, limit int) (store.AddrSummary, []store.AddrEntry, error) {
	var out []store.AddrEntry
	if before == 0 {
		before = 101
	}
	for h := before - 1; h > 0 && len(out) < limit; h-- {
		for _, in := range []bool{true, false} {
			out = append(out, store.AddrEntry{Height: h, TxID: [32]byte{byte(h)}, Received: in, Value: 1})
		}
	}
	return store.AddrSummary{TxCount: 100}, out, nil
}

// Paging by next_before walks the whole history, though a page has fewer rows than its limit.
func TestGetAddressPagesToTheEnd(t *testing.T) {
	srv := NewServer(&pagedNode{}, "")
	seen, before := 0, uint64(0)
	for range 20 {
		var res struct {
			Result struct {
				Txs        []struct{} `json:"txs"`
				NextBefore *uint64    `json:"next_before"`
			} `json:"result"`
		}
		callJSON(t, srv, "getaddress", map[string]any{"address": "x", "limit": 20, "before": before}, &res)
		seen += len(res.Result.Txs)
		if res.Result.NextBefore == nil {
			t.Fatal("no next_before")
		}
		if before = *res.Result.NextBefore; before == 0 {
			break
		}
	}
	if seen != 100 || before != 0 {
		t.Fatalf("%d transactions of 100 found, next_before %d", seen, before)
	}
}

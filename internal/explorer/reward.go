package explorer

import "sort"

// BlockReward is where a block's reward went (getblock's reward). The subsidy and the dev fee come
// with every block; the pot, the price and the credits only when the node knows them exactly — a
// pointer tells "not known" from zero.
type BlockReward struct {
	SubsidyCogs   int64  `json:"subsidy_cogs"`
	DevFeeCogs    int64  `json:"dev_fee_cogs"`
	DevFeeAddress string `json:"dev_fee_address"`
	FeesCogs      int64  `json:"fees_cogs"`
	ReturnedCogs  int64  `json:"returned_cogs"`
	PotCogs       *int64 `json:"pot_cogs"`
	PotDivisor    int64  `json:"pot_divisor"`
	PriceCogs     int64  `json:"price_cogs"`
	Units         uint64 `json:"units"`
	PaidCogs      int64  `json:"paid_cogs"`
	// Closer is the closer's part in all: its settled shares and the block itself.
	Closer struct {
		Shares     int    `json:"shares"`
		Units      uint64 `json:"units"`
		CreditCogs *int64 `json:"credit_cogs"`
	} `json:"closer"`
}

// DevFeePermille is the dev fee's part of the subsidy.
func (r *BlockReward) DevFeePermille() int64 {
	if r.SubsidyCogs == 0 {
		return 0
	}
	return r.DevFeeCogs * 1000 / r.SubsidyCogs
}

// ToPotCogs is what the block brought into the pot.
func (r *BlockReward) ToPotCogs() int64 {
	return r.SubsidyCogs - r.DevFeeCogs + r.FeesCogs + r.ReturnedCogs
}

// credited is everybody a block credited: the miners of the shares it settles and, marked, the one
// who found it, whose block is one more share.
func credited(b Block) ShareTally {
	var t ShareTally
	if b.Settlement != nil {
		t = *b.Settlement
	}
	if b.Payout == "" {
		return t
	}
	t = withOwnShare(t, b.Payout, b.ShareWeight)
	for i := range t.Miners {
		m := &t.Miners[i]
		if m.Address != b.Payout {
			continue
		}
		m.Closer = true
		if r := b.Reward; r != nil && r.Closer.Shares > 0 {
			if r.Closer.Shares > m.Shares {
				t.MinerCount-- // it was counted before, below the end of the node's list
			}
			m.Shares, m.Units, m.CreditCogs = r.Closer.Shares, r.Closer.Units, r.Closer.CreditCogs
		}
	}
	sortMiners(t.Miners)
	return t
}

func sortMiners(m []MinerShare) {
	sort.Slice(m, func(i, j int) bool {
		if m[i].Units != m[j].Units {
			return m[i].Units > m[j].Units
		}
		return m[i].Address < m[j].Address
	})
}

// HasCredits says whether the node told what the miners were credited.
func (t ShareTally) HasCredits() bool {
	return len(t.Miners) > 0 && t.Miners[0].CreditCogs != nil
}

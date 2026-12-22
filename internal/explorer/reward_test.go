package explorer

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Block 3667 of the mainnet, cut down to three miners: the closer has 1,000 units in the settlement
// and 2 for the block itself.
func rewardBlock() map[string]any {
	return map[string]any{
		"id": strings.Repeat("b", 64), "height": 3667, "lane": "C", "time": time.Now().Unix(),
		"bits": "2000ffff", "txs": []string{strings.Repeat("f", 64)}, "payout": "rpowm1qfinder", "share_weight": 1,
		"settlement": map[string]any{"shares": 30, "units": 4911, "miner_count": 3, "miners": []any{
			map[string]any{"address": "rpowm1qbig", "shares": 20, "units": 3000, "credit_cogs": 164_877_000},
			map[string]any{"address": "rpowm1qfinder", "shares": 5, "units": 1000, "credit_cogs": 55_068_918},
			map[string]any{"address": "rpowm1qsmall", "shares": 5, "units": 911, "credit_cogs": 50_067_649},
		}},
		"reward": map[string]any{
			"subsidy_cogs": 183_400_000, "dev_fee_cogs": 9_170_000, "dev_fee_address": "rpowm1qthedevfee",
			"fees_cogs": 1234, "returned_cogs": 0, "pot_cogs": 2_638_032_000, "pot_divisor": 48000,
			"price_cogs": 54_959, "units": 4913, "paid_cogs": 270_013_567,
			"closer": map[string]any{"shares": 6, "units": 1002, "credit_cogs": 55_068_918},
		},
	}
}

func rows(body string) map[string]string {
	out := map[string]string{}
	for _, tr := range regexp.MustCompile(`(?s)<tr>.*?</tr>`).FindAllString(body, -1) {
		if m := regexp.MustCompile(`/address/([a-z0-9]+)"`).FindStringSubmatch(tr); m != nil {
			out[m[1]] = strings.Join(strings.Fields(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(tr, " ")), " ")
		}
	}
	return out
}

// The block page accounts for the whole reward: the subsidy, the dev fee and whose it is, the pot
// and the price, and every miner's credit — the finder's too, with the block as one more share.
func TestBlockPageExplainsTheReward(t *testing.T) {
	node := fakeNode(t, map[string]any{"getblock": rewardBlock()})
	defer node.Close()
	body := get(t, newTestServer(t, node), "/explorer/block/3667").Body.String()
	for _, want := range []string{"pays no bonus", "1.83400000 POWM", "0.09170000 POWM", "5.0% of the subsidy",
		`/address/rpowm1qthedevfee`, "· dev fee", "1.74231234 POWM", "26.38032000 POWM", "0.00054959 POWM", "the pot / 48000",
		"2.70013567 POWM", "4913 units at that price", "31 shares, 4913 units, 3 miners"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page is missing %q", want)
		}
	}
	got := rows(body)
	if r := got["rpowm1qfinder"]; !strings.Contains(r, "found this block 6 1002 20.3% 0.55068918") {
		t.Errorf("the finder's row: %q", r)
	}
	if r := got["rpowm1qbig"]; !strings.Contains(r, "20 3000 61.0% 1.64877000") || strings.Contains(r, "found") {
		t.Errorf("another miner's row: %q", r)
	}
}

// A finder below the end of the node's list, or without a settled share, still has its row, and
// the number of miners stays right.
func TestFinderIsAlwaysListed(t *testing.T) {
	list := &ShareTally{Shares: 9, Units: 90, MinerCount: 3, Miners: []MinerShare{{Address: "a", Shares: 5, Units: 60}}}
	b := Block{Payout: "f", ShareWeight: 1, Settlement: list, Reward: &BlockReward{}}
	b.Reward.Closer.Shares, b.Reward.Closer.Units = 3, 12
	got := credited(b)
	if got.MinerCount != 3 || got.Units != 92 || got.Shares != 10 || len(got.Miners) != 2 || got.Miners[1].Units != 12 || !got.Miners[1].Closer {
		t.Errorf("a finder the list left out: %+v", got)
	}
	b.Reward.Closer.Shares, b.Reward.Closer.Units = 1, 2
	if got = credited(b); got.MinerCount != 4 || got.Miners[1].Units != 2 {
		t.Errorf("a finder with no other share: %+v", got)
	}
	if len(list.Miners) != 1 || list.Units != 90 {
		t.Error("the node's list was changed")
	}
}

// Without the exact numbers the page shows what is certain and no credits.
func TestBlockPageWithoutThePot(t *testing.T) {
	b := rewardBlock()
	b["reward"] = map[string]any{"subsidy_cogs": 183_400_000, "dev_fee_cogs": 9_170_000,
		"dev_fee_address": "rpowm1qthedevfee", "closer": map[string]any{"shares": 6, "units": 1002}}
	for _, m := range b["settlement"].(map[string]any)["miners"].([]any) {
		delete(m.(map[string]any), "credit_cogs")
	}
	node := fakeNode(t, map[string]any{"getblock": b})
	defer node.Close()
	body := get(t, newTestServer(t, node), "/explorer/block/3667").Body.String()
	for _, want := range []string{"1.83400000 POWM", "· dev fee", "31 shares, 4913 units"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page is missing %q", want)
		}
	}
	for _, no := range []string{">Credit<", "price per unit", "0.00000000"} {
		if strings.Contains(body, no) {
			t.Errorf("the page shows %q", no)
		}
	}
	// A node from before the reward was told.
	delete(b, "reward")
	old := fakeNode(t, map[string]any{"getblock": b})
	defer old.Close()
	if body := get(t, newTestServer(t, old), "/explorer/block/3667").Body.String(); strings.Contains(body, "<h2>Reward</h2>") ||
		!strings.Contains(body, "31 shares, 4913 units") {
		t.Error("the page of an older node")
	}
}

// The dev fee is named where its address is an output, as the node marks it.
func TestDevFeeOutputIsNamed(t *testing.T) {
	var tx map[string]any
	_ = json.Unmarshal([]byte(`{"txid":"`+strings.Repeat("f", 64)+`","block":"`+strings.Repeat("b", 64)+`","height":24,"lane":"C",
		"coinbase":true,"vin":[{"coinbase":true}],"vout":[{"n":0,"value_cogs":9170000,"address":"rpowm1qthedevfee","dev_fee":true},
		{"n":1,"value_cogs":5000000,"address":"rpowm1qminer"}]}`), &tx)
	node := fakeNode(t, map[string]any{"getrawtransaction": tx})
	defer node.Close()
	got := rows(get(t, newTestServer(t, node), "/explorer/tx/"+strings.Repeat("f", 64)).Body.String())
	if !strings.Contains(got["rpowm1qthedevfee"], "· dev fee") || strings.Contains(got["rpowm1qminer"], "dev fee") {
		t.Errorf("the outputs: %q", got)
	}
}

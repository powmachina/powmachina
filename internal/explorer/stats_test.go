package explorer

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// chainNode is a node with a chain of its own: a block every 30 s, C and G in turn, each settling
// shares of two miners and every tenth paying one of them.
type chainNode struct {
	mu   sync.Mutex
	tip  uint64
	fork string // part of the ids from forkAt on
	from uint64
}

func (n *chainNode) id(h uint64) string {
	f := "a"
	if n.fork != "" && h >= n.from {
		f = n.fork
	}
	return f + fmt.Sprintf("%063x", h)
}

const chainStart = 1_797_843_600 // a whole hour

func (n *chainNode) payout(h uint64) int64 {
	if h%10 == 0 {
		return subsidyAt(h) * 5
	}
	return 0
}

func (n *chainNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	var req struct {
		Method string `json:"method"`
		Params struct {
			Height uint64 `json:"height"`
			TxID   string `json:"txid"`
		} `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	var out any
	switch req.Method {
	case "getinfo":
		out = map[string]any{"height": n.tip, "network": "mainnet"}
	case "getblock":
		h := req.Params.Height
		lane, work := "G", "3000000"
		if h%2 == 1 {
			lane, work = "C", "1000"
		}
		miner := "powm1qsecond"
		if h > 200 {
			miner = "powm1qthird"
		}
		out = map[string]any{"id": n.id(h), "prev_block": n.id(h - 1), "height": h, "lane": lane, "work": work,
			"time": chainStart + int64(h)*30, "txs": []string{fmt.Sprintf("%064x", h)}, "payout": "powm1qfirst", "share_weight": 0,
			"reward": map[string]any{"fees_cogs": 7},
			"settlement": map[string]any{"shares": 2, "units": 9, "miner_count": 2, "miners": []any{
				map[string]any{"address": "powm1qfirst", "shares": 1, "units": 5},
				map[string]any{"address": miner, "shares": 1, "units": 4}}}}
	case "getrawtransaction":
		var h uint64
		_, _ = fmt.Sscanf(req.Params.TxID, "%x", &h)
		out = map[string]any{"coinbase": true, "value_out_cogs": devFeeAt(h) + n.payout(h) + 7}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"result": out})
}

func catchUp(t *testing.T, s *Stats) {
	t.Helper()
	if err := s.catchUp(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// The hours add up to the chain: every block is in one, the parts of the mined coins are exact, and
// a restart goes on from the file instead of reading everything again.
func TestStatsAddUp(t *testing.T) {
	n := &chainNode{tip: 500 + statsBehind}
	node := httptest.NewServer(n)
	defer node.Close()
	path := filepath.Join(t.TempDir(), "stats.json")
	s := OpenStats(NewClient(node.URL, "", time.Second), path)
	if s.view() != nil {
		t.Fatal("a view before the totals are there")
	}
	catchUp(t, s)
	check := func(s *Stats, height uint64) {
		t.Helper()
		v := s.view()
		if v == nil || v.Height != height {
			t.Fatalf("the view: %+v", v)
		}
		var blocks int
		var mined, dev, paid, wantDev, wantPaid int64
		for _, h := range v.Hours {
			blocks += h.blocks()
			mined, dev, paid = mined+h.MinedCogs, dev+h.DevFeeCogs, paid+h.PaidCogs
		}
		for h := uint64(1); h <= height; h++ {
			wantDev += devFeeAt(h)
			wantPaid += n.payout(h)
		}
		if uint64(blocks) != height || mined != minedAt(height) || dev != wantDev || paid != wantPaid {
			t.Fatalf("%d blocks, mined %d/%d, dev %d/%d, paid %d/%d", blocks, mined, minedAt(height), dev, wantDev, paid, wantPaid)
		}
	}
	check(s, 500)
	v := s.view()
	// Hour 1 has blocks 1–119, the closer's own share counts as one unit.
	if h := v.Hours[0]; h.BlocksC != 60 || h.BlocksG != 59 || h.Miners != 2 || h.WorkC != 60_000 {
		t.Fatalf("the first hour: %+v", h)
	}
	if len(v.Miners) != 3 || v.Miners[0].Address != "powm1qfirst" || v.Miners[0].Units != 3000 || v.Units != 5000 {
		t.Fatalf("the miners: %+v of %d", v.Miners, v.Units)
	}

	n.tip += 100
	again := OpenStats(NewClient(node.URL, "", time.Second), path)
	if again.f.Height != 500 {
		t.Fatalf("the file has block %d", again.f.Height)
	}
	catchUp(t, again)
	check(again, 600)

	// The chain is replaced from block 550 on: nothing of the old branch may stay.
	n.fork, n.from, n.tip = "b", 550, n.tip+50
	catchUp(t, again)
	if again.view() != nil {
		t.Fatal("the totals of a replaced branch are still shown")
	}
	catchUp(t, again)
	check(again, 650)
}

// The Charts page and the front page draw the totals, each chart with its answer in words.
func TestChartsFromStats(t *testing.T) {
	cn := httptest.NewServer(&chainNode{tip: 1000 + statsBehind})
	defer cn.Close()
	st := OpenStats(NewClient(cn.URL, "", time.Second), "")
	catchUp(t, st)
	node := fakeNode(t, nil)
	defer node.Close()
	srv, err := NewServer(NewClient(node.URL, "", 5*time.Second), Config{BasePath: "/explorer", Stats: st})
	if err != nil {
		t.Fatal(err)
	}
	body := get(t, srv.Handler(), "/explorer/charts").Body.String()
	for _, want := range []string{"Who mined in the last 24 hours?", "The largest address did 60.0% of the work",
		"How many miners are there?", "2 addresses mined in the last full hour, 3 in the last 24 hours",
		"What does 1 kH/s of CPU earn a day?", "What does 1 MH/s of GPU earn a day?", "Where are the mined coins?",
		"waiting in the Sharepool", "How often does a block come?", "Every 30.0 seconds", `class="plot narrow"`} {
		if !strings.Contains(body, want) {
			t.Errorf("charts: missing %q", want)
		}
	}
	if strings.Contains(body, "NaN") || strings.Contains(body, "Inf") {
		t.Error("a chart has a coordinate that is not a number")
	}
	home := get(t, srv.Handler(), "/explorer/").Body.String()
	for _, want := range []string{"Mined POWM", "CPU and GPU blocks", "CPUs mined 50.0%", "<dt>Miners in 24 h</dt><dd>3</dd>", "around "} {
		if !strings.Contains(home, want) {
			t.Errorf("home: missing %q", want)
		}
	}
	if strings.Contains(home, "UTXO") {
		t.Error("the front page still has the technical row")
	}
}

// The block lists show the subsidy as the reward, and the payouts next to it: the sum of a block's
// outputs is the dev fee in most blocks and says nothing about what a block brings.
func TestBlockListsShowTheReward(t *testing.T) {
	const h = 6874
	node := fakeNode(t, map[string]any{
		"getblocks": map[string]any{"height": h, "blocks": []any{
			map[string]any{"id": strings.Repeat("a", 64), "height": h, "lane": "G", "time": time.Now().Unix(), "tx_count": 1, "size": 200, "value_out_cogs": devFeeAt(h)},
			map[string]any{"id": strings.Repeat("b", 64), "height": h - 1, "lane": "C", "time": time.Now().Unix(), "tx_count": 1, "size": 200, "value_out_cogs": devFeeAt(h-1) + 3_500_000_000},
			map[string]any{"id": strings.Repeat("c", 64), "height": h - 2, "lane": "C", "time": time.Now().Unix(), "tx_count": 2, "size": 200, "value_out_cogs": int64(99_900_000_000)},
		}},
		"getrawtransaction": map[string]any{"coinbase": true, "value_out_cogs": devFeeAt(h-2) + 200_000_000},
	})
	defer node.Close()
	srv := newTestServer(t, node)
	for _, path := range []string{"/explorer/", "/explorer/blocks"} {
		body := get(t, srv, path).Body.String()
		for _, want := range []string{">Reward<", ">Paid out<", ">3.4375<", ">35.0000<", ">2.0000<"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %q", path, want)
			}
		}
		for _, bad := range []string{">Output<", "0.17187500", "999"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s: contains %q", path, bad)
			}
		}
	}
}

// A coinbase has the dev fee, a commitment without coins and the payouts: only the last are miners.
func TestCoinbasePayouts(t *testing.T) {
	tx := Tx{VOut: []VOut{{ValueCogs: 5, DevFee: true}, {ValueCogs: 0}, {ValueCogs: 7}, {ValueCogs: 9}}}
	if n := tx.Payouts(); n != 2 {
		t.Fatalf("%d payouts, want 2", n)
	}
}

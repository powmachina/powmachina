package explorer

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// shareRatesFixture is a getsharerates answer: the address on the public stratum (rpowm1qtest, its
// shares counted again here) and one that mines through a node of its own.
func shareRatesFixture(takes bool) map[string]any {
	return map[string]any{
		"takes_shares": takes, "window_s": 240.0, "miner_count": 2,
		"hashrate_c": 19000.0, "hashrate_g": 1_270_000.0,
		"miners": []any{
			map[string]any{"address": "rpowm1qownnode", "shares": 40, "hashrate_c": 8000.0, "hashrate_g": 650_000.0},
			map[string]any{"address": "rpowm1qtest", "shares": 30, "hashrate_c": 11000.0, "hashrate_g": 620_000.0},
		},
	}
}

// An address mining through its own node shows up from the network's shares — once, marked, with
// its estimate and nothing a share does not carry — and the totals become the network's.
func TestRigsOwnNode(t *testing.T) {
	node := fakeNode(t, map[string]any{"getsharerates": shareRatesFixture(true)})
	defer node.Close()
	rec := get(t, newTestServer(t, node), "/explorer/rigs")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"rpowm1qownnode", "own node", "650.0 kH/s", "8.0 kH/s",
		"rig1", "public stratum <b>1</b>", "own node <b>1</b>", "1.2 MH/s", "whole network"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	// rpowm1qtest is on the public stratum: its stratum row stays, no second row from the shares.
	if n := strings.Count(body, `<td class="dim wide-only">own node</td>`); n != 1 {
		t.Errorf("%d own-node rows, want 1", n)
	}
	if strings.Contains(body, "203.0.113.7") {
		t.Error("a miner's IP is on the page")
	}
	// The faster own-node row (658 kH/s) comes before the stratum device (631 kH/s).
	if strings.Index(body, "rpowm1qownnode") > strings.Index(body, "rig1") {
		t.Error("the rows are not ordered by hashrate")
	}
}

// A node that takes no shares (no full DAG) or does not know getsharerates leaves the page as it
// was: the public stratum only, its totals the rows' sum.
func TestRigsWithoutShareRates(t *testing.T) {
	for name, v := range map[string]any{"light node": shareRatesFixture(false), "older node": nil} {
		node := fakeNode(t, map[string]any{"getsharerates": v})
		rec := get(t, newTestServer(t, node), "/explorer/rigs")
		node.Close()
		body := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(body, "rig1") {
			t.Fatalf("%s: status %d", name, rec.Code)
		}
		if strings.Contains(body, "rpowm1qownnode") || strings.Contains(body, "whole network") {
			t.Errorf("%s: rows or totals from the shares", name)
		}
		if !strings.Contains(body, "631.0 kH/s") && !strings.Contains(body, "620.0 kH/s") {
			t.Errorf("%s: the stratum estimate is gone", name)
		}
	}
}

// With a RatesNode the hashrates come from it: the main node (the indexed one) need not hold the
// network's shares.
func TestRigsRatesNode(t *testing.T) {
	main := fakeNode(t, map[string]any{"getsharerates": nil})
	defer main.Close()
	rates := fakeNode(t, map[string]any{"getsharerates": shareRatesFixture(true)})
	defer rates.Close()
	srv, err := NewServer(NewClient(main.URL, "", 5*time.Second), Config{BasePath: "/explorer",
		RatesNode: NewClient(rates.URL, "", 5*time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	body := get(t, srv.Handler(), "/explorer/rigs").Body.String()
	if !strings.Contains(body, "rpowm1qownnode") || !strings.Contains(body, "whole network") {
		t.Fatal("the rates node was not asked")
	}
}

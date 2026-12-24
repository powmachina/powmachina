package explorer

import (
	"math"
	"net/url"
	"strings"
	"testing"
)

func laneStats(height uint64) LaneStats {
	return LaneStats{Height: height, Lanes: []Lane{{Lane: "C", WorkPerBlock: "300000000"}, {Lane: "G", WorkPerBlock: "16000000000"}}}
}

// Somebody with the whole hashrate of both algorithms earns exactly what the chain leaves to
// miners: the calculator can promise neither more nor less than there is.
func TestCalculatorAddsUpToTheChain(t *testing.T) {
	for _, h := range []uint64{7000, 19_000, 100_000, halvingInterval - 1000} {
		// A lane block takes 60 s, so the network's hashrate is the work over 60.
		d := calculate(url.Values{"cpu": {"5000"}, "gpu": {"266.666666666667"}}, laneStats(h))
		if d.Error != "" || len(d.Rows) != 3 {
			t.Fatalf("height %d: %+v", h, d)
		}
		for i, blocks := range []uint64{2880, 7 * 2880, 30 * 2880} {
			var want int64
			for b := h + 1; b <= h+blocks; b++ {
				want += subsidyAt(b) - devFeeAt(b)
			}
			if got := d.Rows[i].POWM; math.Abs(got-float64(want)/cogsPerCoin) > float64(want)/cogsPerCoin*1e-6 {
				t.Errorf("height %d, %s: %f, the chain leaves %f", h, d.Rows[i].Label, got, float64(want)/cogsPerCoin)
			}
		}
		// Each algorithm gets half.
		if c := calculate(url.Values{"cpu": {"5000"}, "gpu": {""}}, laneStats(h)); math.Abs(c.Rows[0].POWM*2-d.Rows[0].POWM) > d.Rows[0].POWM*1e-6 {
			t.Errorf("height %d: CPUs get %f of %f", h, c.Rows[0].POWM, d.Rows[0].POWM)
		}
	}
	// The dev fee ends on the way: the blocks after it are whole.
	h := uint64(devFeeEndHeight - 100)
	var want int64
	for b := h + 1; b <= h+500; b++ {
		want += subsidyAt(b) - devFeeAt(b)
	}
	if got := minersOver(h, 500); got != float64(want) {
		t.Fatalf("across the end of the dev fee: %f, want %d", got, want)
	}
}

func TestCalculatorInput(t *testing.T) {
	ls := laneStats(7000)
	at := func(q string) calcData {
		v, err := url.ParseQuery(q)
		if err != nil {
			t.Fatal(err)
		}
		return calculate(v, ls)
	}
	same := func(a, b string) {
		t.Helper()
		x, y := at(a), at(b)
		if x.Error != "" || y.Error != "" || math.Abs(x.Rows[0].POWM-y.Rows[0].POWM) > 1e-9 {
			t.Errorf("%q and %q differ: %+v %+v", a, b, x, y)
		}
	}
	same("gpu=1.5&gpuu=MH/s", "gpu=1500&gpuu=kH/s")
	same("cpu=12,5", "cpu=12.5&cpuu=kH/s")
	same("cpu=10&cpuu=nonsense", "cpu=10")
	for _, bad := range []string{"cpu=abc", "cpu=-5", "cpu=NaN", "gpu=inf", "gpu=0x10", "cpu=1e9", "cpu=1.2.3", "cpu=&gpu=", "cpu=0",
		"cpu=10&watts=x", "cpu=10&watts=-5", "cpu=10&watts=5&price=abc", "cpu=10&watts=99999999999", "cpu=99999999999999999999"} {
		if d := at(bad); d.Error == "" || d.Rows != nil {
			t.Errorf("%q was taken: %+v", bad, d.Rows)
		}
	}
	if d := at(""); d.Error != "" || d.Rows[0].POWM <= 0 {
		t.Errorf("the page does not open with an example: %+v", d)
	}
}

func TestCalculatorPage(t *testing.T) {
	node := fakeNode(t, nil)
	defer node.Close()
	h := newTestServer(t, node)
	body := get(t, h, "/explorer/calculator?cpu=12&gpu=").Body.String()
	for _, want := range []string{"Mining calculator", `value="12"`, "24 hours", "<small>POWM</small>", `value="MH/s" selected`, `aria-current="page">Calculator<`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	// What was typed comes back as text, never as markup.
	body = get(t, h, "/explorer/calculator?cpu="+url.QueryEscape(`"><script>x`)).Body.String()
	if strings.Contains(body, "<script>x") || !strings.Contains(body, `role="alert"`) {
		t.Error("the input is not escaped or not refused")
	}
}

// The electricity: its cost in the chosen currency and what one POWM takes. Without both the power
// and the price nothing of it is on the page.
func TestCalculatorElectricity(t *testing.T) {
	q, _ := url.ParseQuery("gpu=1&watts=500&price=0,20&cur=USD")
	d := calculate(q, laneStats(7000))
	if d.Error != "" || d.Sign != "$" || math.Abs(d.Rows[0].Cost-2.4) > 1e-9 || math.Abs(d.Rows[2].Cost-72) > 1e-9 ||
		math.Abs(d.CostPerPOWM*d.Rows[0].POWM-2.4) > 1e-9 {
		t.Fatalf("500 W: %+v", d)
	}
	node := fakeNode(t, nil)
	defer node.Close()
	h := newTestServer(t, node)
	for q, want := range map[string]bool{"cpu=1&price=0.2": false, "cpu=1&watts=100": false, "cpu=1&watts=100&price=0.2": true, "cpu=1&watts=100&price=0.2&cur=XXX": true} {
		b := get(t, h, "/explorer/calculator?"+q).Body.String()
		if strings.Contains(b, "electricity €0.48") != want || strings.Contains(b, "1 POWM costs you") != want {
			t.Errorf("%s: the cost of electricity shown: %v", q, !want)
		}
	}
}

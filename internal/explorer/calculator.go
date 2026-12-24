package explorer

import (
	"context"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// The mining calculator: what a hashrate earns at the difficulty of right now.
//
// It is a plain form answered by the server, so a result has an address that can be sent to
// somebody. The Sharepool pays every share by its weight, so what miners get on average is simple:
// their part of the hashes a block takes, times what the block leaves to miners.

// calcUnits are the units on offer, by the value in the URL.
var calcUnits = []struct {
	Key  string
	Mult float64
}{{"kH/s", 1e3}, {"MH/s", 1e6}, {"GH/s", 1e9}}

// calcCurrencies are the currencies a kWh can be paid in. The sign only goes next to the number:
// nothing is converted.
var calcCurrencies = []struct{ Key, Sign string }{{"EUR", "€"}, {"USD", "$"}}

type calcField struct {
	Value, Unit string // as typed
	HS          float64
}

type calcRow struct {
	Label      string
	POWM, Cost float64 // Cost is of the electricity, 0 = not asked for
}

type calcOption struct {
	Key, Label string
	On         bool
}

type calcData struct {
	CPU, GPU    calcField
	CPUU, GPUU  []calcOption
	Watts       string
	Price       string // of a kWh
	Currencies  []calcOption
	Sign        string // of the chosen currency
	Rows        []calcRow
	CostPerPOWM float64
	Error       string
	Height      uint64
	SlowStart   bool
}

// calcMax is the largest hashrate the form takes, in H/s: beyond it is a typo.
const calcMax = 1e15

// The same for the power and for the price of a kWh; the price has room for any currency.
const (
	calcMaxWatts = 1e9
	calcMaxPrice = 1e6
)

// parseAmount reads a number as people type it: "12.5" and "12,5".
func parseAmount(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, true
	}
	// ParseFloat also reads "inf", "nan", "0x1p4" and "1e9"; none of them is what a person types here.
	for _, c := range s {
		if (c < '0' || c > '9') && c != '.' && c != ',' {
			return 0, false
		}
	}
	v, err := strconv.ParseFloat(strings.Replace(s, ",", ".", 1), 64)
	return v, err == nil && len(s) <= 20
}

// minersOver is what the next n blocks after a height leave to miners, in cogs: the subsidy without
// the dev fee. The rising reward of the slow start and a halving on the way are in it.
func minersOver(height, n uint64) float64 {
	sum := minedAt(height+n) - minedAt(height)
	// The dev fee is a fixed part of the subsidy up to its last block.
	if height+1 < devFeeEndHeight {
		last := min(height+n, devFeeEndHeight-1)
		sum -= (minedAt(last) - minedAt(height)) * devFeeBps / 10_000
	}
	return float64(sum)
}

// earns is the average POWM of a hashrate over the next hours, at a lane's difficulty of now. A lane
// block takes work hashes and comes every second block, so 30 s of a hashrate are its part of one
// block of the chain.
func earns(hs, work float64, height uint64, hours uint64) float64 {
	if work <= 0 {
		return 0
	}
	blocks := hours * 3600 / targetSpacing
	return hs * targetSpacing / work * minersOver(height, blocks) / cogsPerCoin
}

func (s *Server) handleCalculator(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.Timeout)
	defer cancel()
	var ls LaneStats
	if err := s.cli.Call(ctx, "getlanestats", nil, &ls); err != nil {
		s.fail(w, r, err)
		return
	}
	s.render(w, r, "calculator.html", "Mining calculator", "calculator", calculate(r.URL.Query(), ls))
}

func calculate(q url.Values, ls LaneStats) calcData {
	d := calcData{Height: ls.Height, SlowStart: ls.Height < slowStartBlocks, Watts: q.Get("watts"), Price: q.Get("price"),
		CPU: calcField{Value: q.Get("cpu"), Unit: q.Get("cpuu")},
		GPU: calcField{Value: q.Get("gpu"), Unit: q.Get("gpuu")}}
	cur := 0
	for i, c := range calcCurrencies {
		if c.Key == q.Get("cur") {
			cur = i
		}
	}
	d.Sign = calcCurrencies[cur].Sign
	for i, c := range calcCurrencies {
		d.Currencies = append(d.Currencies, calcOption{c.Key, c.Sign + " / kWh", i == cur})
	}
	// Nothing asked for yet: the page opens with an example instead of an empty table.
	if !q.Has("cpu") && !q.Has("gpu") {
		d.CPU.Value, d.GPU.Value = "10", "1"
	}
	okC, okG := d.CPU.read("kH/s"), d.GPU.read("MH/s")
	for _, u := range calcUnits {
		d.CPUU = append(d.CPUU, calcOption{u.Key, u.Key, u.Key == d.CPU.Unit})
		d.GPUU = append(d.GPUU, calcOption{u.Key, u.Key, u.Key == d.GPU.Unit})
	}
	watts, okW := parseAmount(d.Watts)
	price, okP := parseAmount(d.Price)
	switch {
	case !okC || !okG:
		d.Error = "A hashrate has to be a number, for example 12.5."
	case !okW || watts > calcMaxWatts:
		d.Error = "The power is a number of watts, for example 350."
	case !okP || price > calcMaxPrice:
		d.Error = "The electricity price is a number, for example 0.15."
	case d.CPU.HS == 0 && d.GPU.HS == 0:
		d.Error = "Type the hashrate of your CPU, your GPU, or both."
	}
	if d.Error != "" {
		return d
	}
	work := map[string]float64{}
	for _, l := range ls.Lanes {
		if n, ok := new(big.Float).SetString(l.WorkPerBlock); ok {
			work[l.Lane], _ = n.Float64()
		}
	}
	for _, p := range []struct {
		label string
		hours uint64
	}{{"24 hours", 24}, {"7 days", 7 * 24}, {"30 days", 30 * 24}} {
		powm := earns(d.CPU.HS, work["C"], ls.Height, p.hours) + earns(d.GPU.HS, work["G"], ls.Height, p.hours)
		d.Rows = append(d.Rows, calcRow{p.label, powm, watts * float64(p.hours) / 1000 * price})
	}
	if r := d.Rows[0]; r.POWM > 0 {
		d.CostPerPOWM = r.Cost / r.POWM
	}
	return d
}

// read turns what was typed into H/s. An unknown unit falls back to the usual one.
func (f *calcField) read(usual string) bool {
	v, ok := parseAmount(f.Value)
	mult := 0.0
	for _, u := range calcUnits {
		if u.Key == f.Unit {
			mult = u.Mult
		}
	}
	for _, u := range calcUnits {
		if mult == 0 && u.Key == usual {
			f.Unit, mult = usual, u.Mult
		}
	}
	f.HS = v * mult
	return ok && f.HS <= calcMax
}

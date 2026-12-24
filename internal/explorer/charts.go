package explorer

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"time"
)

// The charts drawn from the hourly totals (stats.go): two on the front page and the Charts page.
// Every one answers a question, and the answer stands under it as a sentence — a number that is only
// in the image is lost on a phone and to a screen reader.

// chartsData is the Charts page.
type chartsData struct {
	Groups []chartGroup
	Miners []minerBar
	// MinersAnswer says how much the largest ones do.
	MinersAnswer string
}

type chartGroup struct {
	Title  string
	Charts []Chart
}

// minerBar is one row of "who mines": an address, or the rest together.
type minerBar struct {
	Address  string
	Others   int
	Permille int64
	Width    float64 // of the row's bar, the largest is 100
	Color    string
}

const minerBars = 10

func (s *Server) handleCharts(w http.ResponseWriter, r *http.Request) {
	v := s.cfg.Stats.view()
	var d chartsData
	if v != nil {
		d.Miners, d.MinersAnswer = whoMines(v)
		d.Groups = []chartGroup{
			{"Mining", present(minersChart(v), earningChart(v, "C"), earningChart(v, "G"))},
			{"Coins", present(coinsChart(v))},
			{"Network", present(blockTimeChart(v))},
		}
	}
	s.render(w, r, "charts.html", "Charts", "charts", d)
}

// present leaves out the charts there are no data for yet.
func present(in ...Chart) []Chart {
	var out []Chart
	for _, c := range in {
		if c.SVGs != nil {
			out = append(out, c)
		}
	}
	return out
}

// bin is a stretch of time on an axis: an hour, and longer ones as the chain gets older.
type bin struct {
	T0, T1 int64
	hourStat
	minersSum, hours int
}

// bins folds whole hours into at most a few hundred bins. The running hour is left out: a few blocks
// say nothing about an hour.
func bins(hours []hourStat) []bin {
	if len(hours) < 2 {
		return nil
	}
	hours = hours[:len(hours)-1]
	step := int64(3600)
	switch n := len(hours); {
	case n > 60*24:
		step = 24 * 3600
	case n > 10*24:
		step = 6 * 3600
	}
	var out []bin
	for _, h := range hours {
		t := h.T - h.T%step
		if len(out) == 0 || out[len(out)-1].T0 != t {
			out = append(out, bin{T0: t, T1: t + step})
		}
		b := &out[len(out)-1]
		b.BlocksC += h.BlocksC
		b.BlocksG += h.BlocksG
		b.WorkC += h.WorkC
		b.WorkG += h.WorkG
		b.MinerCogsC += h.MinerCogsC
		b.MinerCogsG += h.MinerCogsG
		b.minersSum += h.Miners
		b.hours++
	}
	// The first and the last bin reach only as far as their hours do.
	out[0].T0 = hours[0].T
	out[len(out)-1].T1 = hours[len(hours)-1].T + 3600
	return out
}

// lastHours are the totals of the last n whole hours.
func lastHours(hours []hourStat, n int) []hourStat {
	if len(hours) < 2 {
		return nil
	}
	hours = hours[:len(hours)-1]
	return hours[max(0, len(hours)-n):]
}

func binTime(b bin) string {
	at := time.Unix(b.T0, 0).UTC()
	if b.T1-b.T0 >= 24*3600 {
		return at.Format("Jan 2, 2006")
	}
	return at.Format("Jan 2 15:04") + "–" + time.Unix(b.T1, 0).UTC().Format("15:04 UTC")
}

// binLine is a line with one point in the middle of each bin that has a value.
func binLine(bs []bin, value func(bin) float64, text func(bin) string) plotSpec {
	p := plotSpec{MinX: bs[0].T0, MaxX: bs[len(bs)-1].T1}
	line := plotSeries{Class: "avg"}
	for _, b := range bs {
		v := value(b)
		if v <= 0 || math.IsInf(v, 0) || math.IsNaN(v) {
			continue
		}
		p.MaxY = math.Max(p.MaxY, v)
		line.Pts = append(line.Pts, plotPt{(b.T0 + b.T1) / 2, v})
		p.Tips = append(p.Tips, plotTip{T0: b.T0, T1: b.T1, Lines: []string{text(b), binTime(b)}})
	}
	if len(line.Pts) < 2 {
		return plotSpec{}
	}
	p.Series = []plotSeries{line}
	return p
}

// shareChart: does each algorithm really get half of the blocks?
func shareChart(v *statsView) Chart {
	c := Chart{Title: "CPU and GPU blocks", Aria: "Share of blocks mined by CPU and GPU, hour by hour"}
	hours := lastHours(v.Hours, 48)
	if len(hours) < 2 {
		return c
	}
	p := plotSpec{MinX: hours[0].T, MaxX: hours[len(hours)-1].T + 3600, MaxY: 100, FixedY: true,
		Label: func(v, _ float64) string { return fmt.Sprintf("%.0f%%", v) },
		Ref:   &plotRef{V: 50}}
	for _, h := range hours {
		n := h.blocks()
		if n == 0 {
			continue
		}
		cpu := float64(h.BlocksC) * 100 / float64(n)
		b := bin{T0: h.T, T1: h.T + 3600}
		p.Bars = append(p.Bars, plotBar{"cpu", b.T0, b.T1, 0, cpu}, plotBar{"gpu", b.T0, b.T1, cpu, 100})
		p.Tips = append(p.Tips, plotTip{T0: b.T0, T1: b.T1, Lines: []string{
			fmt.Sprintf("CPU %.0f%% · GPU %.0f%%", cpu, 100-cpu), fmt.Sprintf("%d of %d blocks", h.BlocksC, n), binTime(b)}})
	}
	c.SVGs = drawBoth(p)
	var cpu, all int
	for _, h := range lastHours(v.Hours, 24) {
		cpu += h.BlocksC
		all += h.blocks()
	}
	if all == 0 {
		return Chart{}
	}
	part := int64(cpu) * 1000 / int64(all)
	c.Answer = fmt.Sprintf("CPUs mined %s of the last %s blocks. The target is half.", Permille(part), groupThousands(int64(all)))
	c.Legend = []ChartKey{{"cpu", "CPU · MachinaHash-C", ""}, {"gpu", "GPU · MachinaHash-G", ""}, {"ref", "half", ""}}
	return c
}

// supplyChart: how many coins there are, and how many there will be. Solid is what happened, dashed
// what the schedule says at 30 s a block.
func supplyChart(v *statsView, height uint64, now int64) Chart {
	mined := minedAt(height)
	c := Chart{Title: "Mined POWM", Aria: "Mined POWM so far and expected, now " + coins(mined)}
	start := v.Hours[0].T
	now = max(now, start+1)
	past := []plotPt{{start, 0}}
	var sum int64
	for _, h := range v.Hours {
		sum += h.MinedCogs
		if t := h.T + 3600; t < now {
			past = append(past, plotPt{t, float64(sum) / cogsPerCoin})
		}
	}
	past = append(past, plotPt{now, float64(mined) / cogsPerCoin})

	// The axis reaches about as far ahead as is useful to somebody who came today, and grows with
	// the chain.
	age := now - start
	horizon := int64(32 * year / time.Second)
	for _, d := range []time.Duration{14 * day, 30 * day, 91 * day, year, 2 * year, 4 * year, 8 * year, 16 * year} {
		if sec := int64(d / time.Second); sec >= 3*age {
			horizon = sec
			break
		}
	}
	end := start + horizon
	ahead := plotSeries{Class: "expected"}
	const steps = 80
	for i := range int64(steps + 1) {
		t := now + (end-now)*i/steps
		ahead.Pts = append(ahead.Pts, plotPt{t, float64(minedAt(height+uint64(t-now)/targetSpacing)) / cogsPerCoin})
	}
	top := ahead.Pts[steps].V
	c.SVGs = drawBoth(plotSpec{MinX: start, MaxX: end, MaxY: top, Label: scaled(top, supplyUnits),
		Series: []plotSeries{{Class: "past", Pts: past, Fill: true}, {Class: "avg", Pts: past}, ahead},
		Mark:   &plotMark{T: now, Label: "now"}})
	c.Legend = []ChartKey{{"avg", "mined", ""}, {"expected", "expected at 30 s a block", ""}}
	if height < slowStartBlocks {
		full := time.Unix(now+int64(slowStartBlocks-height)*targetSpacing, 0).UTC()
		c.Answer = fmt.Sprintf("The reward grows with every block until it is 10 POWM at block 20,000, around %s. Later it halves about every four years.", full.Format("January 2"))
	} else {
		next := (height/halvingInterval + 1) * halvingInterval
		c.Answer = fmt.Sprintf("A block adds %s POWM. The next halving is at block %s.", FormatCogsShort(subsidyAt(height)), groupThousands(int64(next)))
	}
	return c
}

// whoMines: is the work in a few hands? The ten largest and the rest together.
func whoMines(v *statsView) ([]minerBar, string) {
	if v.Units == 0 {
		return nil, ""
	}
	part := func(u uint64) int64 { return int64(u * 1000 / v.Units) }
	var out []minerBar
	var top uint64
	for _, m := range v.Miners[:min(len(v.Miners), minerBars)] {
		top += m.Units
		out = append(out, minerBar{Address: m.Address, Permille: part(m.Units), Color: iconOf(m.Address).Color()})
	}
	n := len(out)
	if rest := len(v.Miners) - n; rest > 0 {
		out = append(out, minerBar{Others: rest, Permille: part(v.Units - top)})
	}
	var most int64 = 1
	for _, b := range out {
		most = max(most, b.Permille)
	}
	for i := range out {
		out[i].Width = float64(out[i].Permille) * 100 / float64(most)
	}
	return out, fmt.Sprintf("The largest address did %s of the work, the top %d together %s. An address can be a pool with many miners behind it.",
		Permille(out[0].Permille), n, Permille(part(top)))
}

// minersChart: are there more miners or fewer?
func minersChart(v *statsView) Chart {
	c := Chart{Title: "How many miners are there?", Aria: "Number of mining addresses per hour"}
	bs := bins(v.Hours)
	if len(bs) < 2 {
		return c
	}
	avg := func(b bin) float64 { return float64(b.minersSum) / float64(b.hours) }
	p := binLine(bs, avg, func(b bin) string { return fmt.Sprintf("%.0f miners an hour", avg(b)) })
	p.Label = tickNumber
	c.SVGs = drawBoth(p)
	hours := lastHours(v.Hours, 1)
	c.Answer = fmt.Sprintf("%s addresses mined in the last full hour, %s in the last 24 hours.",
		groupThousands(int64(hours[0].Miners)), groupThousands(int64(len(v.Miners))))
	return c
}

// earningChart: what does a hash earn? The miners' reward of an algorithm's blocks over the hashes
// they took. It needs no luck and no share of the network, and it is what the Sharepool pays on
// average.
func earningChart(v *statsView, lane string) Chart {
	unit, per := "1 kH/s", 1e3
	if lane == "G" {
		unit, per = "1 MH/s", 1e6
	}
	c := Chart{Title: fmt.Sprintf("What does %s of %s earn a day?", unit, laneKind(lane)), Lane: lane,
		Aria: fmt.Sprintf("POWM a day for %s on %s", unit, AlgoName(lane))}
	bs := bins(v.Hours)
	if len(bs) < 2 {
		return c
	}
	daily := func(h hourStat) float64 {
		cogs, work := h.MinerCogsC, h.WorkC
		if lane == "G" {
			cogs, work = h.MinerCogsG, h.WorkG
		}
		if work <= 0 {
			return 0
		}
		return float64(cogs) / cogsPerCoin / work * per * 86400
	}
	p := binLine(bs, func(b bin) float64 { return daily(b.hourStat) },
		func(b bin) string { return threeDigits(daily(b.hourStat)) + " POWM a day" })
	p.Label = tickNumber
	c.SVGs = drawBoth(p)
	if hours := lastHours(v.Hours, 1); len(hours) > 0 {
		c.Answer = fmt.Sprintf("About %s POWM a day at the last hour's difficulty, after the dev fee and before any pool fee.", threeDigits(daily(hours[0])))
	}
	return c
}

// threeDigits writes an estimate with three significant digits: more would pretend a precision that
// is not there.
func threeDigits(v float64) string {
	d := 0
	if v > 0 {
		d = max(0, 2-int(math.Floor(math.Log10(v))))
	}
	return tickNumber(v, math.Pow(10, -float64(d)))
}

// coinsChart: of everything mined, what has the chain paid out already? The three parts add up to
// everything mined.
func coinsChart(v *statsView) Chart {
	c := Chart{Title: "Where are the mined coins?", Aria: "Mined POWM: paid out to miners, dev fee, and waiting in the Sharepool"}
	start := v.Hours[0].T
	zero := []plotPt{{start, 0}}
	paid, dev, all := zero, zero, zero
	var sp, sd, sm int64
	p := plotSpec{MinX: start, Label: nil}
	coin := func(c int64) float64 { return float64(c) / cogsPerCoin }
	for i, h := range v.Hours {
		sp, sd, sm = sp+h.PaidCogs, sd+h.DevFeeCogs, sm+h.MinedCogs
		t := h.T + 3600
		if i == len(v.Hours)-1 {
			t = max(v.Time, h.T+1)
		}
		paid = append(paid[:len(paid):len(paid)], plotPt{t, coin(sp)})
		dev = append(dev[:len(dev):len(dev)], plotPt{t, coin(sp + sd)})
		all = append(all[:len(all):len(all)], plotPt{t, coin(sm)})
		p.MaxX = t
		p.Tips = append(p.Tips, plotTip{T0: h.T, T1: t, Lines: []string{"mined " + coins(sm), "waiting " + coins(sm-sp-sd),
			"dev fee " + coins(sd), "paid out " + coins(sp), time.Unix(t, 0).UTC().Format("Jan 2 15:04 UTC")}})
	}
	if len(all) > 400 { // years of hours: a point a pixel is enough
		k := len(all)/400 + 1
		paid, dev, all = every(paid, k), every(dev, k), every(all, k)
		p.Tips = nil
	}
	p.MaxY = coin(sm)
	p.Label = scaled(p.MaxY, supplyUnits)
	p.Series = []plotSeries{{Class: "waiting", Pts: all, Base: dev}, {Class: "devfee", Pts: dev, Base: paid}, {Class: "paid", Pts: paid, Fill: true}}
	c.SVGs = drawBoth(p)
	c.Legend = []ChartKey{{"waiting", "waiting in the Sharepool", coins(sm - sp - sd)}, {"devfee", "dev fee", coins(sd)}, {"paid", "paid out to miners", coins(sp)}}
	if sm > 0 {
		c.Answer = fmt.Sprintf("%s of the %s POWM mined was paid out to miners as coins. What is waiting is mostly their credit, which the chain pays at most once a day per address.",
			Permille(sp*1000/sm), coins(sm))
	}
	return c
}

func every(pts []plotPt, k int) []plotPt {
	var out []plotPt
	for i, p := range pts {
		if i%k == 0 || i == len(pts)-1 {
			out = append(out, p)
		}
	}
	return out
}

// blockTimeChart: is the network on time?
func blockTimeChart(v *statsView) Chart {
	c := Chart{Title: "How often does a block come?", Aria: "Average time between blocks against the 30-second target"}
	bs := bins(v.Hours)
	if len(bs) < 2 {
		return c
	}
	secs := func(b bin) float64 { return float64(b.T1-b.T0) / float64(b.blocks()) }
	p := binLine(bs, secs, func(b bin) string { return fmt.Sprintf("a block every %.1f s", secs(b)) })
	p.MaxY = math.Max(p.MaxY, targetSpacing*1.2)
	p.Label = func(v, step float64) string { return tickNumber(v, step) + " s" }
	p.Ref = &plotRef{V: targetSpacing}
	c.Legend = []ChartKey{{"avg", "average of the hour", ""}, {"ref", "target", "30 s"}}
	c.SVGs = drawBoth(p)
	n, day := 0, lastHours(v.Hours, 24)
	for _, h := range day {
		n += h.blocks()
	}
	if n > 0 {
		c.Answer = fmt.Sprintf("Every %.1f seconds on average over the last %s. The target is 30.", float64(len(day)*3600)/float64(n),
			FormatDuration(time.Duration(len(day))*time.Hour))
	}
	return c
}

// coins is an amount for a chart: whole POWM, below ten with the decimals that still say something.
func coins(cogs int64) string {
	if cogs >= 10*cogsPerCoin {
		return groupThousands((cogs + cogsPerCoin/2) / cogsPerCoin)
	}
	return tickNumber(float64(cogs)/cogsPerCoin, 0.01)
}

// blockCoins is a block's reward or payout with four decimals: enough to see the reward grow.
func blockCoins(cogs int64) string {
	if cogs >= 10_000*cogsPerCoin {
		return coins(cogs)
	}
	return tickNumber(float64(cogs)/cogsPerCoin, 0.0001)
}

// paidOut is what each block paid to miners as coins, by block id: its coinbase without the dev
// fee. A block with nothing but a coinbase says it by itself; for the others the coinbase has to be
// read, once per block for all visitors.
func (s *Server) paidOut(ctx context.Context, blocks []BlockSummary) {
	for i := range blocks {
		b := &blocks[i]
		b.RewardCogs = subsidyAt(b.Height)
		if b.Pending() || b.TxCount == 0 {
			continue
		}
		coinbase := b.ValueOutCogs
		if b.TxCount > 1 {
			v, ok := s.coinbases.get(b.ID)
			if !ok {
				var blk Block
				var tx Tx
				if s.cli.Call(ctx, "getblock", map[string]any{"id": b.ID}, &blk) != nil || len(blk.Txs) == 0 ||
					s.cli.Call(ctx, "getrawtransaction", map[string]any{"txid": blk.Txs[0]}, &tx) != nil {
					continue
				}
				v = tx.ValueOutCogs
				s.coinbases.put(b.ID, v)
			}
			coinbase = v
		}
		b.PaidCogs = max(0, coinbase-devFeeAt(b.Height))
		b.HasPaid = true
	}
}

// estimate writes a calculated amount: three significant digits, whole numbers from a hundred on,
// and a dash for nothing.
func estimate(v float64) string {
	switch {
	case v <= 0:
		return "—"
	case v < 1e-6:
		return "< 0.000001"
	case v >= 1000:
		return tickNumber(v, 1)
	}
	return threeDigits(v)
}

// money writes an amount of a currency: cents, and below a tenth the digits that still say something.
func money(v float64) string {
	if v < 0.1 {
		return estimate(v)
	}
	return tickNumber(v, 0.01)
}

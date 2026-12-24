package explorer

import (
	"fmt"
	"math"
	"math/big"
	"time"
)

// The charts of what the node measures: the hashrate on the front page and the difficulty on
// Algorithms (gethashrate).
//
// Each algorithm has a chart of its own, with its own axis from zero. C is in kH/s and G in MH/s; in
// one image they need a logarithmic scale, and on that a rise by a half is hardly visible. Side by
// side nobody has to be told that the two numbers do not compare.

// HashratePoint is one point from the node (`gethashrate`). The value is a string — the hashrate grows
// past 2⁵³ and a JSON number would round it.
type HashratePoint struct {
	T  int64  `json:"t"`
	HS string `json:"hs"`
	H  uint64 `json:"h"` // the block the window ends at — the chart links to it
	D  string `json:"d"` // that block's difficulty; empty from a node that does not send it yet
}

// HashrateLane is one lane's series.
type HashrateLane struct {
	Lane   string          `json:"lane"`
	Points []HashratePoint `json:"points"`
}

// HashrateSeries is the answer of `gethashrate`.
type HashrateSeries struct {
	WindowBlocks int            `json:"window_blocks"`
	Lanes        []HashrateLane `json:"lanes"`
}

// ChartRange is one time range of the switcher above the chart. It is switched with a link
// (`?range=6h`), not with JavaScript — the explorer has none and the CSP is `script-src 'self'`.
type ChartRange struct {
	Key    string        // "6h" — the value in the URL
	Label  string        // "6H" — what a person sees
	Span   time.Duration // how much time the chart shows
	Blocks int           // how many blocks to ask the node for
	Window int           // the sliding hashrate window
	Points int           // how many points to thin down to
	Active bool
	Href   string
}

// ChartRanges are the ranges offered. The block counts have margin for blocks arriving faster than
// the target 30 s (`blocks` is a cap, the trimming is done by Span).
var ChartRanges = []ChartRange{
	{Key: "1h", Label: "1H", Span: time.Hour, Blocks: 480, Window: 24, Points: 140},
	{Key: "6h", Label: "6H", Span: 6 * time.Hour, Blocks: 2800, Window: 48, Points: 180},
	{Key: "24h", Label: "24H", Span: 24 * time.Hour, Blocks: 10_400, Window: 48, Points: 220},
	{Key: "7d", Label: "7D", Span: 7 * 24 * time.Hour, Blocks: 72_000, Window: 96, Points: 260},
}

// DefaultChartRange is the range the page shows without a choice. A shorter range has denser points,
// so the curve shows how the hashrate jumps — over a week it would be a straight line.
const DefaultChartRange = "6h"

// RangeByKey finds the range by the value from the URL. An unknown value falls back to the default —
// the parameter comes from a visitor, so nothing other than what is in the list may be invented.
func RangeByKey(key string) ChartRange {
	for _, r := range ChartRanges {
		if r.Key == key {
			return r
		}
	}
	return RangeByKey(DefaultChartRange)
}

// Chart is one finished chart: a heading, the images and the sentence that says what is in them.
type Chart struct {
	Title  string
	Lane   string // the algorithm's tag next to the title, when the chart is about one
	Answer string
	Aria   string
	Legend []ChartKey
	SVGs   []SVG
}

// ChartKey is one entry of a chart's legend; Class is the class of the mark it explains.
type ChartKey struct {
	Class, Label, Value string
}

// RangeCharts are charts under one switcher of the time range.
type RangeCharts struct {
	Title, Note string
	Span        string // "last 6 hours"
	Ranges      []ChartRange
	Charts      []Chart
}

// chartTips is how many strips of a chart react to the mouse: about 12 px each.
const chartTips = 40

// BuildHashrateCharts turns the node's answer into the hashrate charts for the chosen time range.
func BuildHashrateCharts(s HashrateSeries, rng ChartRange) RangeCharts {
	c := buildRangeCharts(s, rng, FormatHashrate, hashUnits)
	c.Title = "Network hashrate"
	c.Note = fmt.Sprintf("each point is a %d-block window", s.WindowBlocks)
	return c
}

// BuildDifficultyCharts draws the same answer's difficulties: of each point, the block it ends at.
// There are none when the node does not send them yet.
func BuildDifficultyCharts(s HashrateSeries, rng ChartRange) RangeCharts {
	d := HashrateSeries{WindowBlocks: s.WindowBlocks}
	for _, l := range s.Lanes {
		out := HashrateLane{Lane: l.Lane}
		for _, p := range l.Points {
			if p.D != "" {
				out.Points = append(out.Points, HashratePoint{T: p.T, HS: p.D, H: p.H})
			}
		}
		d.Lanes = append(d.Lanes, out)
	}
	c := buildRangeCharts(d, rng, FormatDifficulty, countUnits)
	c.Title, c.Note = "Difficulty", "average hashes a block takes"
	return c
}

// lanePoint is one measurement prepared for drawing. The value is a float only for that — it comes
// from the node as a string.
type lanePoint struct {
	t int64
	v float64
	h uint64
	s string
}

func buildRangeCharts(s HashrateSeries, rng ChartRange, format func(string) string, units []string) RangeCharts {
	c := RangeCharts{Ranges: rangeLinks(rng)}
	s = trimToRange(s, rng.Span)
	lanes := map[string][]lanePoint{}
	var minT, maxT int64
	for _, l := range s.Lanes {
		var pts []lanePoint
		for _, p := range l.Points {
			n, ok := new(big.Int).SetString(p.HS, 10)
			if !ok || n.Sign() <= 0 {
				continue
			}
			v, _ := new(big.Float).SetInt(n).Float64()
			pts = append(pts, lanePoint{p.T, v, p.H, p.HS})
			if minT == 0 || p.T < minT {
				minT = p.T
			}
			maxT = max(maxT, p.T)
		}
		if len(pts) > 1 {
			lanes[l.Lane] = pts
		}
	}
	if maxT <= minT {
		return c
	}
	// Both charts have the same time axis, so that they can be read one against the other.
	for _, lane := range []string{"C", "G"} {
		pts := lanes[lane]
		if len(pts) == 0 {
			continue
		}
		last := format(pts[len(pts)-1].s)
		ch := Chart{Title: laneKind(lane), Lane: lane, Answer: "Now " + last,
			Aria: fmt.Sprintf("%s over time, now %s", AlgoName(lane), last)}
		spec := plotSpec{MinX: minT, MaxX: maxT}
		raw := plotSeries{Class: "raw"}
		for _, p := range pts {
			spec.MaxY = math.Max(spec.MaxY, p.v)
			raw.Pts = append(raw.Pts, plotPt{p.t, p.v})
		}
		spec.Label = scaled(spec.MaxY, units)
		spec.Series = []plotSeries{raw, {Class: "avg", Pts: smooth(raw.Pts, (maxT-minT)/12)}}
		spec.Tips = measuredTips(pts, minT, maxT, format)
		if ch.SVGs = drawBoth(spec); ch.SVGs != nil {
			c.Charts = append(c.Charts, ch)
		}
	}
	// The name of the range, when the data fill it. The points are taken at blocks, so the first and
	// the last are always a little inside it — "last 5 hours" next to a pressed 6H was that.
	span := time.Duration(maxT-minT) * time.Second
	if span >= rng.Span*9/10 {
		span = rng.Span
	}
	c.Span = "last " + FormatDuration(span)
	return c
}

// laneKind says what an algorithm runs on. The name alone tells a newcomer nothing.
func laneKind(lane string) string {
	switch lane {
	case "C":
		return "CPU"
	case "G":
		return "GPU"
	}
	return lane
}

// smooth is the average of the points within a window around each one, the trend under the noise.
func smooth(pts []plotPt, window int64) []plotPt {
	out := make([]plotPt, len(pts))
	from, to := 0, 0
	sum := 0.0
	for i, p := range pts {
		for to < len(pts) && pts[to].T <= p.T+window/2 {
			sum += pts[to].V
			to++
		}
		for pts[from].T < p.T-window/2 {
			sum -= pts[from].V
			from++
		}
		out[i] = plotPt{p.T, sum / float64(to-from)}
	}
	return out
}

// measuredTips splits the chart into strips that say the value measured nearest to them — a measured
// one, never one computed in between — and lead to its block.
func measuredTips(pts []lanePoint, minT, maxT int64, format func(string) string) []plotTip {
	out := make([]plotTip, 0, chartTips)
	span := maxT - minT
	i := 0
	for n := range int64(chartTips) {
		t0, t1 := minT+span*n/chartTips, minT+span*(n+1)/chartTips
		mid := (t0 + t1) / 2
		for i+1 < len(pts) && absInt(pts[i+1].t-mid) <= absInt(pts[i].t-mid) {
			i++
		}
		p := pts[i]
		if absInt(p.t-mid) > 2*(t1-t0) {
			continue // nothing was measured around here
		}
		out = append(out, plotTip{T0: t0, T1: t1, Href: fmt.Sprintf("/block/%d", p.h),
			Lines: []string{format(p.s), time.Unix(p.t, 0).UTC().Format("Jan 2 15:04 UTC"), "block " + groupThousands(int64(p.h))}})
	}
	return out
}

func absInt(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// rangeLinks assembles the switcher: every range with its own link, the chosen one marked.
func rangeLinks(active ChartRange) []ChartRange {
	out := make([]ChartRange, 0, len(ChartRanges))
	for _, r := range ChartRanges {
		r.Href = "?range=" + r.Key
		r.Active = r.Key == active.Key
		out = append(out, r)
	}
	return out
}

// trimToRange keeps only the points that fall into the chosen range. It is measured **from the newest
// point**, not from the clock: when the chain stands still for a while, the chart should show the last
// series rather than an empty area. The caption above the chart states the real range of the data
// anyway, not the range's name.
func trimToRange(s HashrateSeries, span time.Duration) HashrateSeries {
	var newest int64
	for _, l := range s.Lanes {
		for _, p := range l.Points {
			if p.T > newest {
				newest = p.T
			}
		}
	}
	if newest == 0 {
		return s
	}
	cutoff := newest - int64(span.Seconds())
	out := HashrateSeries{WindowBlocks: s.WindowBlocks}
	for _, l := range s.Lanes {
		kept := HashrateLane{Lane: l.Lane}
		for _, p := range l.Points {
			if p.T >= cutoff {
				kept.Points = append(kept.Points, p)
			}
		}
		out.Lanes = append(out.Lanes, kept)
	}
	return out
}

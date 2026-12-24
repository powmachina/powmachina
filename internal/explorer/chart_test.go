package explorer

import (
	"fmt"
	"math"
	"strings"
	"testing"
)

func series(lane string, base int64, step int64, vals ...string) HashrateLane {
	l := HashrateLane{Lane: lane}
	for i, v := range vals {
		l.Points = append(l.Points, HashratePoint{T: base + int64(i)*step, HS: v})
	}
	return l
}

// Every algorithm has its own chart with a linear axis from zero: the numbers differ by orders of
// magnitude, and a rise by a half has to look like one.
func TestHashrateCharts(t *testing.T) {
	c := BuildHashrateCharts(HashrateSeries{WindowBlocks: 12, Lanes: []HashrateLane{
		series("C", 1_800_000_000, 600, "10000", "15000", "14000"),
		series("G", 1_800_000_000, 600, "900000000", "1100000000", "1050000000"),
	}}, RangeByKey("6h"))
	if len(c.Charts) != 2 || c.Charts[0].Lane != "C" || c.Charts[1].Lane != "G" {
		t.Fatalf("the charts: %+v", c.Charts)
	}
	if c.Charts[0].Answer != "Now 14.0 kH/s" || c.Charts[1].Answer != "Now 1.0 GH/s" {
		t.Fatalf("the last values: %q, %q", c.Charts[0].Answer, c.Charts[1].Answer)
	}
	if !strings.Contains(c.Span, "20 min") {
		t.Fatalf("the span %q", c.Span)
	}
	for _, ch := range c.Charts {
		if len(ch.SVGs) != 2 || ch.SVGs[0].Class != "wide" || ch.SVGs[1].Class != "narrow" {
			t.Fatalf("%s: not a wide and a narrow image", ch.Lane)
		}
		for _, svg := range ch.SVGs {
			seen := map[string]bool{}
			for _, k := range svg.YTicks {
				if seen[k.Label] {
					t.Fatalf("two ticks read %q", k.Label)
				}
				seen[k.Label] = true
			}
			if svg.YTicks[0].Label != "0" || svg.YTicks[0].Pos != svg.B {
				t.Fatalf("the axis does not start at zero: %+v", svg.YTicks[0])
			}
			for _, sh := range svg.Shapes {
				for _, p := range pointsOf(t, sh.Points) {
					if p[0] < svg.L-0.1 || p[0] > svg.R+0.1 || p[1] < svg.T-0.1 || p[1] > svg.B+0.1 {
						t.Fatalf("a point at %v is outside the chart", p)
					}
				}
			}
		}
	}
	svg := c.Charts[0].SVGs[0]
	p := pointsOf(t, svg.Shapes[0].Points)
	if ratio := (svg.B - p[1][1]) / (svg.B - p[0][1]); math.Abs(ratio-1.5) > 0.02 {
		t.Fatalf("10 to 15 kH/s is drawn as a rise to %.2f times the height", ratio)
	}
}

func pointsOf(t *testing.T, s string) [][2]float64 {
	t.Helper()
	var out [][2]float64
	for _, p := range strings.Fields(s) {
		var x, y float64
		if _, err := fmt.Sscanf(p, "%f,%f", &x, &y); err != nil {
			t.Fatalf("point %q: %v", p, err)
		}
		out = append(out, [2]float64{x, y})
	}
	return out
}

// The text next to a pressed 6H says 6 hours: the first and the last point always lie a little
// inside the range, and that used to read "last 5 hours".
func TestChartSpanMatchesTheSwitch(t *testing.T) {
	for _, r := range ChartRanges {
		l := HashrateLane{Lane: "G"}
		n := int64(100)
		for i := range n {
			l.Points = append(l.Points, HashratePoint{T: 1_800_000_000 + int64(r.Span.Seconds())*i/n, HS: "1000"})
		}
		if got, want := BuildHashrateCharts(HashrateSeries{Lanes: []HashrateLane{l}}, r).Span, "last "+FormatDuration(r.Span); got != want {
			t.Errorf("%s: %q, want %q", r.Label, got, want)
		}
	}
}

// A short range has to have different labels on the x axis — otherwise three identical times stand there.
func TestChartXLabelsDiffer(t *testing.T) {
	c := BuildHashrateCharts(HashrateSeries{WindowBlocks: 12, Lanes: []HashrateLane{
		series("G", 1_800_000_000, 20, "100", "120", "110", "130"),
	}}, RangeByKey("1h"))
	for span := int64(600); span < 40*365*86400; span = span * 3 / 2 {
		for _, n := range []int{4, 6} {
			ticks := timeTicks(1_800_000_000, 1_800_000_000+span, n, func(t int64) float64 { return float64(t) }, 0, 1e12)
			// 12:00 may come twice, but with a date in between.
			for i := 1; i < len(ticks); i++ {
				if ticks[i].Label == ticks[i-1].Label {
					t.Fatalf("span %d s: two neighbours read %q", span, ticks[i].Label)
				}
			}
			if len(ticks) == 0 || len(ticks) > n {
				t.Fatalf("span %d s: %d ticks, at most %d", span, len(ticks), n)
			}
		}
	}
	if len(c.Charts) != 1 {
		t.Fatal("no chart out of a minute")
	}
}

// One point is not a series — the chart is not drawn.
func TestChartNeedsTwoPoints(t *testing.T) {
	c := BuildHashrateCharts(HashrateSeries{Lanes: []HashrateLane{series("G", 1_800_000_000, 60, "100")}},
		RangeByKey("6h"))
	if len(c.Charts) != 0 {
		t.Fatal("a chart out of one point")
	}
}

// The range switcher: the chart is trimmed to the chosen time, measured from the newest point. Without
// that one old block would stretch the axis over days and the last hour would be a strip at the edge.
func TestChartRangeTrimsOldPoints(t *testing.T) {
	// Points every 60 s over 3 hours.
	l := HashrateLane{Lane: "G"}
	base := int64(1_800_000_000)
	for i := range 181 { // exactly 3 h
		l.Points = append(l.Points, HashratePoint{T: base + int64(i)*60, HS: "1000"})
	}
	full := BuildHashrateCharts(HashrateSeries{WindowBlocks: 12, Lanes: []HashrateLane{l}}, RangeByKey("6h"))
	hour := BuildHashrateCharts(HashrateSeries{WindowBlocks: 12, Lanes: []HashrateLane{l}}, RangeByKey("1h"))
	if !strings.Contains(full.Span, "3 hours") {
		t.Fatalf("the whole range: %q", full.Span)
	}
	if !strings.Contains(hour.Span, "1 hour") {
		t.Fatalf("the 1H range: %q", hour.Span)
	}
	// The switcher knows the chosen range and offers the others as links.
	var active, links int
	for _, r := range hour.Ranges {
		if r.Active {
			active++
			if r.Key != "1h" {
				t.Fatalf("the marked range %q", r.Key)
			}
		}
		if r.Href == "?range="+r.Key {
			links++
		}
	}
	if active != 1 || links != len(ChartRanges) {
		t.Fatalf("the switcher: %d marked, %d links", active, links)
	}
	// An unknown range from the URL falls back to the default, not to an empty chart.
	if RangeByKey("../etc").Key != DefaultChartRange {
		t.Fatal("an unknown range did not fall back to the default")
	}
}

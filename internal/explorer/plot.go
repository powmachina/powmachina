package explorer

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Drawing charts as SVG on the server: the explorer has no charting library and the CSP allows none.
//
// Every chart is drawn twice, wide and narrow, and the stylesheet shows the one that fits. One image
// scaled down to a phone left its 11 px labels 4 px tall.

// plotSpec says what a chart shows; draw turns it into an image of a given size.
type plotSpec struct {
	MinX, MaxX int64   // unix time
	MaxY       float64 // the largest value; the axis starts at zero and ends at a round number above it
	FixedY     bool    // the axis ends exactly at MaxY (a share ends at 100 %)
	Label      func(v, step float64) string
	Series     []plotSeries
	Bars       []plotBar
	Ref        *plotRef
	Mark       *plotMark
	Tips       []plotTip
}

// plotSeries is one line, or with Base the area between two lines. Class picks its style.
type plotSeries struct {
	Class string
	Pts   []plotPt
	Base  []plotPt // the lower edge of an area, with the same X as Pts; nil = a line
	Fill  bool     // an area down to zero
}

type plotPt struct {
	T int64
	V float64
}

// plotBar is a bar of one time bin, from Lo to Hi.
type plotBar struct {
	Class  string
	T0, T1 int64
	Lo, Hi float64
}

// plotRef is a horizontal line with a label: a target the values are read against.
type plotRef struct {
	V     float64
	Label string
}

// plotMark is a vertical line at a moment ("now").
type plotMark struct {
	T     int64
	Label string
}

// plotTip is what a strip of the chart says under the mouse.
type plotTip struct {
	T0, T1 int64
	Lines  []string
	Href   string
}

// SVG is a drawn chart: coordinates only, the template writes them out.
type SVG struct {
	Class       string
	W, H        float64
	L, R, T, B  float64 // the edges of the drawing area
	YTicks      []svgTick
	XTicks      []svgTick
	Shapes      []svgShape
	Bars        []svgRect
	RefY, RefTY float64
	Ref         string
	MarkX       float64
	MarkAnchor  string
	MarkTX      float64
	Mark        string
	Tips        []svgTip
}

type svgTick struct {
	Pos    float64
	Label  string
	Anchor string
}

type svgShape struct {
	Class  string
	Points string
	Area   bool
}

type svgRect struct {
	Class      string
	X, Y, W, H float64
}

type svgTip struct {
	X, W, Guide float64
	BoxX, BoxW  float64
	BoxH        float64
	Lines       []svgTipLine
	Href        string
}

type svgTipLine struct {
	X, Y float64
	Text string
}

// drawBoth draws the chart for a wide and for a narrow screen. The narrow one has no labels under
// the mouse: a phone has none, and every number that matters is in the text around the chart.
func drawBoth(p plotSpec) []SVG {
	if p.MaxX <= p.MinX || p.MaxY <= 0 {
		return nil
	}
	wide := p.draw("wide", 540, 230, 6)
	p.Tips = nil
	return []SVG{wide, p.draw("narrow", 350, 210, 4)}
}

func (p plotSpec) draw(class string, w, h float64, xTicks int) SVG {
	const (
		char   = 6.7 // the width of a character of the 11 px mono font
		top    = 10.0
		bottom = 24.0
	)
	step := niceStep(p.MaxY / 4)
	maxY := math.Ceil(p.MaxY/step-1e-9) * step
	if p.FixedY {
		maxY = p.MaxY
	}
	var labels []string
	widest := 0
	for v := 0.0; v <= maxY*1.0001; v += step {
		l := p.Label(v, step)
		labels = append(labels, l)
		widest = max(widest, len([]rune(l)))
	}
	s := SVG{Class: class, W: w, H: h, L: math.Ceil(float64(widest)*char) + 10, R: w - 6, T: top, B: h - bottom}
	x := func(t int64) float64 {
		return round1(s.L + (s.R-s.L)*float64(t-p.MinX)/float64(p.MaxX-p.MinX))
	}
	y := func(v float64) float64 {
		return round1(s.B - (s.B-s.T)*math.Min(math.Max(v/maxY, 0), 1))
	}
	for i, l := range labels {
		s.YTicks = append(s.YTicks, svgTick{Pos: y(float64(i) * step), Label: l})
	}
	s.XTicks = timeTicks(p.MinX, p.MaxX, xTicks, x, s.L, s.R)

	line := func(pts []plotPt) string {
		var b strings.Builder
		for i, q := range pts {
			if i > 0 {
				b.WriteByte(' ')
			}
			fmt.Fprintf(&b, "%.1f,%.1f", x(q.T), y(q.V))
		}
		return b.String()
	}
	for _, r := range p.Series {
		if len(r.Pts) < 2 {
			continue
		}
		sh := svgShape{Class: r.Class, Points: line(r.Pts)}
		switch {
		case r.Base != nil:
			back := make([]plotPt, len(r.Base))
			for i, q := range r.Base {
				back[len(back)-1-i] = q
			}
			sh.Area, sh.Points = true, sh.Points+" "+line(back)
		case r.Fill:
			sh.Area = true
			sh.Points += " " + line([]plotPt{{r.Pts[len(r.Pts)-1].T, 0}, {r.Pts[0].T, 0}})
		}
		s.Shapes = append(s.Shapes, sh)
	}
	for _, b := range p.Bars {
		x0, x1 := x(max(b.T0, p.MinX)), x(min(b.T1, p.MaxX))
		gap := math.Min(2, (x1-x0)*0.25) // the paper between neighbouring bars
		y0, y1 := y(b.Hi), y(b.Lo)
		s.Bars = append(s.Bars, svgRect{b.Class, round1(x0 + gap/2), y0, round1(math.Max(x1-x0-gap, 0.5)), round1(y1 - y0)})
	}
	if p.Ref != nil {
		s.Ref, s.RefY = p.Ref.Label, y(p.Ref.V)
		s.RefTY = s.RefY - 5
		if s.RefTY < s.T+8 {
			s.RefTY = s.RefY + 13
		}
	}
	if p.Mark != nil {
		s.Mark, s.MarkX = p.Mark.Label, x(p.Mark.T)
		s.MarkAnchor, s.MarkTX = "start", s.MarkX+5
		if s.MarkX+5+float64(len(s.Mark))*char > s.R {
			s.MarkAnchor, s.MarkTX = "end", s.MarkX-5
		}
	}
	for _, t := range p.Tips {
		x0, x1 := x(max(t.T0, p.MinX)), x(min(t.T1, p.MaxX))
		tip := svgTip{X: x0, W: round1(math.Max(x1-x0, 0.5)), Guide: round1((x0 + x1) / 2), Href: t.Href,
			BoxH: float64(len(t.Lines))*16 + 10}
		n := 0
		for _, l := range t.Lines {
			n = max(n, len([]rune(l)))
		}
		tip.BoxW = math.Ceil(float64(n)*char) + 18
		tip.BoxX = tip.Guide + 8
		if tip.BoxX+tip.BoxW > s.R {
			tip.BoxX = math.Max(tip.Guide-8-tip.BoxW, 0)
		}
		for i, l := range t.Lines {
			tip.Lines = append(tip.Lines, svgTipLine{tip.BoxX + 9, s.T + 17 + float64(i)*16, l})
		}
		s.Tips = append(s.Tips, tip)
	}
	return s
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

// niceStep is the smallest of 1, 2, 2.5, 5 × 10ⁿ that is at least v.
func niceStep(v float64) float64 {
	p := math.Pow(10, math.Floor(math.Log10(v)))
	for _, m := range []float64{1, 2, 2.5, 5} {
		if m*p >= v*(1-1e-9) {
			return m * p
		}
	}
	return 10 * p
}

// tickNumber writes a tick with as many decimals as its step needs, so that no two ticks of an axis
// read the same.
func tickNumber(v, step float64) string {
	d := 0
	for s := step; d < 8 && math.Abs(s-math.Round(s)) > 1e-6; d++ {
		s *= 10
	}
	s := strconv.FormatFloat(v, 'f', d, 64)
	whole, frac, _ := strings.Cut(s, ".")
	if n, err := strconv.ParseInt(whole, 10, 64); err == nil {
		whole = groupThousands(n)
	}
	if frac != "" {
		return whole + "." + frac
	}
	return whole
}

// scaled writes ticks in the unit the axis' largest value has: 0, 100, 200, 300 MH/s and not a mix
// of kH/s and MH/s.
func scaled(maxV float64, units []string) func(v, step float64) string {
	div, u := 1.0, 0
	for maxV/div >= 1000 && u < len(units)-1 {
		div *= 1000
		u++
	}
	return func(v, step float64) string {
		if v == 0 {
			return "0"
		}
		return strings.TrimSpace(tickNumber(v/div, step/div) + units[u])
	}
}

var (
	hashUnits   = []string{" H/s", " kH/s", " MH/s", " GH/s", " TH/s", " PH/s", " EH/s"}
	countUnits  = []string{"", "k", "M", "G", "T", "P", "E"}
	supplyUnits = []string{"", "k", "M"}
)

// timeSteps are the distances of the ticks on a time axis.
var timeSteps = []time.Duration{10 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour,
	3 * time.Hour, 6 * time.Hour, 12 * time.Hour, day, 2 * day, 4 * day, 7 * day, 14 * day, 30 * day, 60 * day,
	91 * day, 182 * day, year, 2 * year, 4 * year, 8 * year}

const (
	day  = 24 * time.Hour
	year = 365 * day
)

// timeTicks puts at most n round times (UTC) on an axis: hours for a day, dates for a week, years for
// a decade.
func timeTicks(minT, maxT int64, n int, x func(int64) float64, left, right float64) []svgTick {
	span := time.Duration(maxT-minT) * time.Second
	step := timeSteps[len(timeSteps)-1]
	for _, s := range timeSteps {
		if span/s < time.Duration(n) {
			step = s
			break
		}
	}
	sec := int64(step / time.Second)
	var out []svgTick
	for t := (minT + sec - 1) / sec * sec; t <= maxT; t += sec {
		at := time.Unix(t, 0).UTC()
		label := at.Format("15:04")
		switch {
		case step >= 91*day:
			label = at.Format("Jan 2006")
		case at.Hour() == 0 && at.Minute() == 0:
			label = at.Format("Jan 2")
		}
		tick := svgTick{Pos: x(t), Label: label, Anchor: "middle"}
		// A label at the edge is aligned inwards, otherwise the browser clips it.
		half := float64(len(label)) * 6.7 / 2
		if tick.Pos-half < 0 {
			tick.Anchor = "start"
		} else if tick.Pos+half > right+6 {
			tick.Anchor = "end"
		}
		out = append(out, tick)
	}
	return out
}

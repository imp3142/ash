package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"ash/internal/derive"
	"ash/internal/feature"
)

// The analysis ASH hands a model in place of raw samples. A model reading
// sixty numbers guesses at a trend; ASH tests it. Everything here is what a
// support engineer would compute before forming a view: the level, whether
// it moved and how significantly, whether it stepped and when, where it
// spiked, whether it repeats, how long it spent above a line, how it
// compares with the server's own history, and how unevenly its instances
// are loaded.

// seriesReport is one value's analysis.
type seriesReport struct {
	Name     string `json:"name"`
	Instance string `json:"instance,omitempty"`
	Unit     string `json:"unit,omitempty"`
	// Shown says what the numbers are: "rate per second of a counter", or
	// "level".
	Shown   string         `json:"shown"`
	Value   any            `json:"value,omitempty"` // for a scalar or a non-numeric value
	Summary *seriesSummary `json:"summary,omitempty"`
	Trend   *seriesTrend   `json:"trend,omitempty"`
	Step    *seriesStep    `json:"step,omitempty"`
	// Outliers are samples far from the usual level, high or low.
	Outliers *seriesOutliers `json:"outliers,omitempty"`
	Cycle    *seriesCycle    `json:"cycle,omitempty"`
	Above    *seriesAbove    `json:"above_threshold,omitempty"`
	// Baseline compares a counter's rate in the capture with its rate over
	// the server's lifetime.
	Baseline *seriesBaseline `json:"baseline,omitempty"`
	Note     string          `json:"note,omitempty"`
}

type seriesSummary struct {
	Samples int     `json:"samples"`
	SpanS   float64 `json:"span_s"`
	From    string  `json:"from,omitempty"`
	To      string  `json:"to,omitempty"`
	Avg     float64 `json:"avg"`
	Median  float64 `json:"median"`
	Min     float64 `json:"min"`
	P95     float64 `json:"p95"`
	Max     float64 `json:"max"`
	MaxAt   string  `json:"max_at,omitempty"`
	Last    float64 `json:"last"`
	CV      float64 `json:"cv"`
}

type seriesTrend struct {
	Direction string  `json:"direction"` // rising, falling, flat
	Tau       float64 `json:"kendall_tau"`
	P         float64 `json:"p_value"`
	PerSecond float64 `json:"slope_per_s"`
	PerHour   float64 `json:"slope_per_h"`
	// Change is the movement across the capture as a share of the level.
	Change float64 `json:"relative_change"`
	Note   string  `json:"note"`
}

type seriesStep struct {
	At     string  `json:"at"`
	Before float64 `json:"before"`
	After  float64 `json:"after"`
	// Score is the share of the variation the split explains, 0..1.
	Score float64 `json:"score"`
}

type seriesOutliers struct {
	High  int          `json:"high"`
	Low   int          `json:"low"`
	Share float64      `json:"share"`
	Top   []seriesMark `json:"most_extreme"`
}

type seriesMark struct {
	At    string  `json:"at"`
	Value float64 `json:"value"`
	// Side is "high" or "low" for an outlier.
	Side string `json:"side,omitempty"`
}

type seriesCycle struct {
	PeriodS  float64 `json:"period_s"`
	Strength float64 `json:"autocorrelation"`
}

type seriesAbove struct {
	Threshold float64        `json:"threshold"`
	Share     float64        `json:"share_of_samples"`
	Windows   []seriesWindow `json:"windows,omitempty"`
}

type seriesWindow struct {
	From string  `json:"from"`
	To   string  `json:"to"`
	Peak float64 `json:"peak"`
}

type seriesBaseline struct {
	LifetimeRate float64 `json:"lifetime_rate"`
	WindowRate   float64 `json:"capture_rate"`
	Ratio        float64 `json:"ratio"`
	Note         string  `json:"note"`
}

// instancesReport sums up an instanced feature: how unevenly its instances
// are loaded, before the per-instance detail.
type instancesReport struct {
	Instances int          `json:"instances"`
	Spread    string       `json:"spread"` // even, uneven, concentrated
	Highest   []seriesMark `json:"highest"`
	Lowest    []seriesMark `json:"lowest"`
	// MaxOverMedian compares the busiest instance with the typical one.
	MaxOverMedian float64 `json:"max_over_median"`
}

// maxInstanceReports bounds the per-instance detail; the spread covers all.
const maxInstanceReports = 6

// analyseValues analyses what a selector resolved to, counters as rates.
func analyseValues(res *derive.Resolver, sel string, vals []*feature.Value, threshold *float64) (any, error) {
	vals = res.Present(sel, vals)
	var reports []seriesReport
	for _, v := range vals {
		reports = append(reports, analyseValue(res, v, threshold))
	}
	if len(reports) <= 1 {
		if len(reports) == 0 {
			return nil, fmt.Errorf("%s produced no values", sel)
		}
		return reports[0], nil
	}
	// Several instances: the spread first, then the most loaded ones.
	type ranked struct {
		r   seriesReport
		key float64
	}
	var rs []ranked
	for _, r := range reports {
		if r.Summary != nil {
			rs = append(rs, ranked{r, r.Summary.Avg})
		}
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].key > rs[j].key })
	out := struct {
		Select    string          `json:"select"`
		Spread    instancesReport `json:"spread"`
		Instances []seriesReport  `json:"busiest_instances"`
	}{Select: sel}
	out.Spread.Instances = len(reports)
	var avgs []float64
	for _, r := range rs {
		avgs = append(avgs, r.key)
	}
	if len(rs) > 0 {
		med := derive.Median(avgs)
		out.Spread.MaxOverMedian = rs[0].key / math.Max(math.Abs(med), 1e-9)
		switch {
		case out.Spread.MaxOverMedian >= 4:
			out.Spread.Spread = "concentrated"
		case out.Spread.MaxOverMedian >= 1.5:
			out.Spread.Spread = "uneven"
		default:
			out.Spread.Spread = "even"
		}
		for i := 0; i < len(rs) && i < 3; i++ {
			out.Spread.Highest = append(out.Spread.Highest, seriesMark{At: rs[i].r.Instance, Value: round(rs[i].key)})
		}
		for i := len(rs) - 1; i >= 0 && i >= len(rs)-3; i-- {
			out.Spread.Lowest = append(out.Spread.Lowest, seriesMark{At: rs[i].r.Instance, Value: round(rs[i].key)})
		}
	}
	for i := 0; i < len(rs) && i < maxInstanceReports; i++ {
		out.Instances = append(out.Instances, rs[i].r)
	}
	return out, nil
}

func analyseValue(res *derive.Resolver, v *feature.Value, threshold *float64) seriesReport {
	r := seriesReport{Name: v.Name, Instance: v.Instance, Unit: v.Unit, Shown: "level"}
	if v.Shown == "rate" {
		r.Shown = "rate per second of a cumulative counter"
	}
	if v.Missing {
		r.Note = "missing: " + v.Note
		return r
	}
	switch v.Type {
	case feature.TypeNumeric:
		r.Value = round(v.Num)
		return r
	case feature.TypeBool:
		r.Value = v.Bool
		return r
	case feature.TypeString:
		r.Value = v.Str
		return r
	case feature.TypeEnum:
		if v.Enum != nil && v.Enum.Multi {
			r.Value = v.Set
		} else {
			r.Value = v.Str
		}
		return r
	}
	pts := v.Points
	if len(pts) == 0 {
		r.Note = "no samples"
		return r
	}
	iv := res.Interval
	vals := derive.Values(pts)
	at := func(i int) string { return pointTime(pts, i, iv) }

	s := &seriesSummary{Samples: len(pts), SpanS: round(derive.Span(pts, iv)),
		Avg: round(derive.Mean(vals)), Median: round(derive.Median(vals)), Min: round(derive.Min(vals)),
		P95: round(derive.Percentile(vals, 95)), Max: round(derive.Max(vals)), Last: round(vals[len(vals)-1]),
		From: at(0), To: at(len(pts) - 1)}
	maxI := 0
	for i, x := range vals {
		if x > vals[maxI] {
			maxI = i
		}
	}
	s.MaxAt = at(maxI)
	if m := math.Abs(derive.Mean(vals)); m > 0 {
		s.CV = round(derive.Stddev(vals) / m)
	}
	r.Summary = s
	if len(pts) < 4 {
		r.Note = "too few samples for a trend, a step or spikes"
		return r
	}

	// The trend, tested: Mann-Kendall with the autocorrelation correction.
	mk := derive.MannKendall(pts, iv)
	slope := derive.TheilSen(pts, iv)
	rel := math.Abs(slope) * derive.Span(pts, iv) / math.Max(math.Abs(derive.Mean(vals)), 1e-12)
	tr := &seriesTrend{Tau: round(derive.KendallTau(pts)), P: round(mk.P), PerSecond: round(slope),
		PerHour: round(slope * 3600), Change: round(rel), Direction: "flat"}
	switch {
	case mk.P < 0.05 && rel >= 0.1 && slope > 0:
		tr.Direction = "rising"
	case mk.P < 0.05 && rel >= 0.1 && slope < 0:
		tr.Direction = "falling"
	}
	tr.Note = fmt.Sprintf("%s; Mann-Kendall p=%.3g after correcting for autocorrelation (effective n=%.0f); moved %.0f%% of its level across the capture",
		tr.Direction, mk.P, mk.NEff, rel*100)
	r.Trend = tr

	// A step: the best two-part split, reported when it explains most of
	// the variation and shifts the level materially.
	at0, diff, pooled := derive.BestSplit(vals)
	score := diff / math.Max(diff+pooled, 1e-12)
	if at0 > 0 && score >= 0.6 && diff/math.Max(math.Abs(derive.Mean(vals)), 1e-12) >= 0.2 {
		r.Step = &seriesStep{At: at(at0), Before: round(derive.Mean(vals[:at0])), After: round(derive.Mean(vals[at0:])), Score: round(score)}
	}

	// Outliers: samples more than four median absolute deviations from the
	// median, on either side -- a spike or a dip.
	med, mad := derive.Median(vals), derive.MAD(vals)
	if mad > 0 {
		type sp struct {
			i int
			v float64
		}
		var spikes []sp
		for i, x := range vals {
			if math.Abs(x-med) > 4*mad {
				spikes = append(spikes, sp{i, x})
			}
		}
		if len(spikes) > 0 {
			sort.Slice(spikes, func(a, b int) bool { return math.Abs(spikes[a].v-med) > math.Abs(spikes[b].v-med) })
			out := &seriesOutliers{Share: round(float64(len(spikes)) / float64(len(vals)))}
			for k, o := range spikes {
				side := "high"
				if o.v < med {
					side = "low"
					out.Low++
				} else {
					out.High++
				}
				if k < 5 {
					out.Top = append(out.Top, seriesMark{At: at(o.i), Value: round(o.v), Side: side})
				}
			}
			r.Outliers = out
		}
	}

	// A cycle in the detrended series.
	if len(pts) >= 12 {
		lag, peak, bound := derive.Period(derive.Detrend(pts, iv))
		if lag > 0 && peak > bound+0.1 {
			r.Cycle = &seriesCycle{PeriodS: round(float64(lag) * derive.MedianStep(pts, iv)), Strength: round(peak)}
		}
	}

	// Time above a line the model names.
	if threshold != nil {
		ab := &seriesAbove{Threshold: *threshold}
		n := 0
		var cur *seriesWindow
		for i, x := range vals {
			if x <= *threshold {
				cur = nil
				continue
			}
			n++
			if cur == nil {
				ab.Windows = append(ab.Windows, seriesWindow{From: at(i), To: at(i), Peak: round(x)})
				cur = &ab.Windows[len(ab.Windows)-1]
				continue
			}
			cur.To = at(i)
			if x > cur.Peak {
				cur.Peak = round(x)
			}
		}
		ab.Share = round(float64(n) / float64(len(vals)))
		if len(ab.Windows) > 8 {
			ab.Windows = ab.Windows[:8]
		}
		r.Above = ab
	}

	// A counter against its own history.
	if v.Shown == "rate" {
		if span, err := res.Eval("{mysql.lifetime.span_s}"); err == nil && !span.Missing {
			if life, err := res.Eval("{" + v.Name + ".first}"); err == nil && !life.Missing {
				ls, _ := span.ScalarOr(iv, "avg")
				lf, _ := life.ScalarOr(iv, "avg")
				if ls > 0 && lf >= 0 {
					lr := lf / ls
					b := &seriesBaseline{LifetimeRate: round(lr), WindowRate: s.Avg}
					if lr > 0 {
						b.Ratio = round(s.Avg / lr)
						b.Note = fmt.Sprintf("the capture runs at %.2fx this server's lifetime rate", s.Avg/lr)
					}
					r.Baseline = b
				}
			}
		}
	}
	return r
}

// pointTime names a sample: its clock time when the series is timestamped,
// seconds from the start otherwise.
func pointTime(pts []feature.Point, i int, interval float64) string {
	if !pts[i].T.IsZero() {
		return pts[i].T.Format(time.DateTime)
	}
	return fmt.Sprintf("+%gs", math.Round(float64(pts[i].I-pts[0].I)*interval*10)/10)
}

// round keeps four significant digits: enough to reason with, few enough
// to read.
func round(f float64) float64 {
	if f == 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	d := math.Pow(10, 4-math.Ceil(math.Log10(math.Abs(f))))
	return math.Round(f*d) / d
}

// correlation is how a candidate series moves with a metric.
type correlation struct {
	Candidate string  `json:"candidate"`
	R         float64 `json:"r"`
	LagS      float64 `json:"lag_s"`
	Pairs     int     `json:"paired_samples"`
	Verdict   string  `json:"verdict"`
}

// correlate ranks candidates by how their changes follow the metric's, with
// a lead or lag of up to maxLag samples.
func correlate(res *derive.Resolver, metric string, candidates []string, maxLag int) (any, error) {
	series := func(sel string) ([]feature.Point, error) {
		v, err := res.Eval("{" + strings.Trim(sel, "{}") + "}")
		if err != nil {
			return nil, err
		}
		if v.Missing {
			return nil, fmt.Errorf("%s: %s", sel, v.Note)
		}
		if !v.IsSeries {
			return nil, fmt.Errorf("%s is a single value, not a series", sel)
		}
		return v.Points, nil
	}
	rate := func(sel string, pts []feature.Point) []feature.Point {
		if name, _, acc, ok := res.Split(strings.Trim(sel, "{}")); ok && acc == "" {
			if r, found := res.E.Reg.Get(name); found && r.Counter {
				return derive.AsRate(&feature.Value{Type: feature.TypeSeries, Points: pts}, res.Interval).Points
			}
		}
		return pts
	}
	m, err := series(metric)
	if err != nil {
		return nil, err
	}
	m = rate(metric, m)
	step := derive.MedianStep(m, res.Interval)
	var out []correlation
	var notes []string
	for _, c := range candidates {
		cs, err := series(c)
		if err != nil {
			notes = append(notes, err.Error())
			continue
		}
		cs = rate(c, cs)
		xs, ys := derive.Align(cs, m)
		xs, ys = derive.Differences(xs), derive.Differences(ys)
		if len(xs) < 8 {
			notes = append(notes, c+": too few paired samples")
			continue
		}
		r, lag := derive.LaggedCorr(xs, ys, maxLag)
		cor := correlation{Candidate: c, R: round(r), LagS: round(float64(lag) * step), Pairs: len(xs)}
		floor := derive.SignificantR(float64(len(xs)))
		switch {
		case r < floor && r > -floor:
			cor.Verdict = "no relationship beyond chance"
		case r < 0:
			cor.Verdict = "moves against the metric"
		case lag > 0:
			cor.Verdict = fmt.Sprintf("moves with the metric, %g s ahead of it", cor.LagS)
		case lag < 0:
			cor.Verdict = fmt.Sprintf("moves with the metric, %g s behind it", -cor.LagS)
		default:
			cor.Verdict = "moves with the metric, at the same time"
		}
		out = append(out, cor)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].R > out[j].R })
	return struct {
		Metric string        `json:"metric"`
		Method string        `json:"method"`
		Ranked []correlation `json:"ranked"`
		Notes  []string      `json:"notes,omitempty"`
	}{metric, fmt.Sprintf("Pearson correlation of first differences (shared drift removed), counters as rates, "+
		"best lag within ±%d samples; |r| below 1.96/sqrt(n-1) is chance", maxLag), out, notes}, nil
}

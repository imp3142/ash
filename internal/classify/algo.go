package classify

import (
	"fmt"
	"math"
	"sort"

	"ash/internal/derive"
	"ash/internal/feature"
)

// The algorithms behind `"type": "algo"` groups. These are the
// classifications that cannot be written as a threshold on one number:
// they describe the *shape* of a series, the *spread* across instances of a
// feature, or a *relationship* between two series.
//
// Each one computes its own statistics, publishes them as evidence (so a
// verdict can always be re-derived by hand), and expresses the verdict as
// fuzzy degrees over the modifiers the pack declares. A pack may declare a
// subset of the modifiers an algorithm supports; anything it does not declare
// is simply not reported.

const tiny = 1e-12

func (e *Engine) algo(c *Classifier, g *Group, metric derive.Val, haveMetric bool, gr *GroupResult) {
	switch g.Algo {
	case "shape", "dynamics":
		e.algoShape(g, metric, haveMetric, gr)
	case "trend":
		e.algoTrend(g, metric, haveMetric, gr)
	case "variability":
		e.algoVariability(g, metric, haveMetric, gr)
	case "burstiness":
		e.algoBurstiness(g, metric, haveMetric, gr)
	case "duty_cycle":
		e.algoDutyCycle(g, metric, haveMetric, gr)
	case "bimodality":
		e.algoBimodality(g, metric, haveMetric, gr)
	case "changepoint":
		e.algoChangepoint(g, metric, haveMetric, gr)
	case "imbalance":
		e.algoImbalance(g, gr)
	case "correlate":
		e.algoCorrelate(g, metric, haveMetric, gr)
	case "scalability":
		e.algoScalability(g, gr)
	case "periodicity":
		e.algoPeriodicity(g, metric, haveMetric, gr)
	case "residual":
		e.algoResidual(g, metric, haveMetric, gr)
	default:
		gr.Unknown, gr.Reason = true, "unknown algorithm "+g.Algo
	}
}

// seriesOf pulls the metric out as a series, refusing to guess when the
// classifier only produced a scalar.
func seriesOf(metric derive.Val, haveMetric bool, minSamples int, gr *GroupResult) ([]feature.Point, bool) {
	if !haveMetric {
		gr.Unknown, gr.Reason = true, "this algorithm needs a metric"
		return nil, false
	}
	if !metric.IsSeries {
		gr.Unknown, gr.Reason = true, "this algorithm needs a time-series metric, not a scalar"
		return nil, false
	}
	if len(metric.Points) < minSamples {
		gr.Unknown, gr.Reason = true, fmt.Sprintf("needs at least %d samples, have %d", minSamples, len(metric.Points))
		return nil, false
	}
	return metric.Points, true
}

// emit records the degrees the pack asked for, ignoring the rest.
func emit(g *Group, gr *GroupResult, degrees map[string]float64) {
	for _, m := range g.Modifiers {
		d, ok := degrees[m.Name]
		if !ok {
			// A modifier the algorithm does not produce is a declaration
			// error worth surfacing rather than silently zeroing.
			gr.Evidence = append(gr.Evidence, "no such modifier in algorithm "+g.Algo+": "+m.Name)
		}
		gr.Modifiers = append(gr.Modifiers, Membership{Name: m.Name, Degree: clamp01(d)})
	}
}

// shapeStats are the robust descriptors every shape-like algorithm shares.
type shapeStats struct {
	n            int
	mean, sd, cv float64
	med, mad     float64
	min, max     float64
	tau          float64 // Mann-Kendall trend, [-1, 1]
	slope        float64 // Theil-Sen slope, per second
	relChange    float64 // |slope| * span / |mean|: movement in units of level
	outlierFrac  float64
	peakRatio    float64
	splitDiff    float64 // best two-run mean difference
	splitPooled  float64
	splitAt      int
	stepScore    float64
	spanS        float64
	// Mann-Kendall significance, corrected for ties and for lag-1
	// autocorrelation: consecutive samples of a status counter are far from
	// independent, and without the correction noise reads as a trend.
	mk MK
	// sig is how confidently the trend is real: 0 at p >= 0.10, 1 at p <= 0.01.
	sig float64
}

// MK is derive.MK, named here for the shape statistics.
type MK = derive.MK

func describe(pts []feature.Point, interval float64) shapeStats {
	v := derive.Values(pts)
	s := shapeStats{n: len(v)}
	s.mean = derive.Mean(v)
	s.sd = derive.Stddev(v)
	s.med = derive.Median(v)
	s.mad = derive.MAD(v)
	s.min, s.max = derive.Min(v), derive.Max(v)
	s.cv = s.sd / math.Max(math.Abs(s.mean), tiny)
	s.tau = derive.KendallTau(pts)
	s.slope = derive.TheilSen(pts, interval)
	s.spanS = derive.Span(pts, interval)
	if s.spanS <= 0 {
		s.spanS = float64(s.n-1) * math.Max(interval, tiny)
	}
	s.relChange = math.Abs(s.slope) * s.spanS / math.Max(math.Abs(s.mean), tiny)
	if s.mad > 0 {
		n := 0
		for _, x := range v {
			// 4 MADs is roughly 2.7 sigma for normal data, but survives the
			// spikes it is meant to detect.
			if math.Abs(x-s.med) > 4*s.mad {
				n++
			}
		}
		s.outlierFrac = float64(n) / float64(s.n)
	}
	s.peakRatio = (s.max - s.med) / math.Max(math.Abs(s.med), math.Max(s.mad, tiny))
	s.splitAt, s.splitDiff, s.splitPooled = derive.BestSplit(v)
	s.stepScore = s.splitDiff / math.Max(s.splitDiff+s.splitPooled, tiny)
	s.mk = derive.MannKendall(pts, interval)
	s.sig = derive.Ramp(1-s.mk.P, 0.90, 0.99)
	return s
}

func (s shapeStats) evidence() map[string]float64 {
	return map[string]float64{
		"n": float64(s.n), "mean": s.mean, "sd": s.sd, "cv": s.cv,
		"median": s.med, "mad": s.mad, "min": s.min, "max": s.max,
		"kendall_tau": s.tau, "slope_per_s": s.slope, "relative_change": s.relChange,
		"outlier_fraction": s.outlierFrac, "peak_ratio": s.peakRatio,
		"step_score": s.stepScore, "span_s": s.spanS, "split_at": float64(s.splitAt),
		"mk_z": s.mk.Z, "mk_p": s.mk.P, "lag1_autocorrelation": s.mk.R1, "effective_n": s.mk.NEff,
	}
}

// algoShape is the workhorse: it decides whether a series is constant, steady,
// fluctuating, spiky, rising, falling or a step. A trend and a fluctuation are
// mutually damped, because a rising line is not "fluctuating" merely because
// its variance is large.
func (e *Engine) algoShape(g *Group, metric derive.Val, haveMetric bool, gr *GroupResult) {
	pts, ok := seriesOf(metric, haveMetric, 4, gr)
	if !ok {
		return
	}
	s := describe(pts, e.Res.Interval)
	gr.Statistics = s.evidence()

	constant := 0.0
	if s.sd <= tiny {
		constant = 1
	}
	// A trend needs monotonicity (tau), magnitude (relative change) and
	// significance once autocorrelation is accounted for.
	rising := math.Min(math.Min(derive.Ramp(s.tau, 0.25, 0.6), derive.Ramp(s.relChange, 0.15, 0.5)), s.sig)
	falling := math.Min(math.Min(derive.Ramp(-s.tau, 0.25, 0.6), derive.Ramp(s.relChange, 0.15, 0.5)), s.sig)
	trend := math.Max(rising, falling)
	spiky := math.Min(derive.Ramp(s.outlierFrac, 0.02, 0.12), derive.Ramp(s.peakRatio, 1.5, 6))
	fluctuating := math.Min(derive.Ramp(s.cv, 0.15, 0.5), 1-trend)
	// A step is a mean shift that both halves are individually calm about,
	// and that is not simply a ramp.
	step := math.Min(derive.Ramp(s.stepScore, 0.55, 0.85),
		math.Min(derive.Ramp(s.splitDiff/math.Max(math.Abs(s.mean), tiny), 0.2, 0.6), 1-trend))
	steady := 1 - math.Max(math.Max(trend, fluctuating), math.Max(spiky, step))
	if constant == 1 {
		rising, falling, fluctuating, spiky, step, steady = 0, 0, 0, 0, 0, 0
	}
	gr.Evidence = append(gr.Evidence, fmt.Sprintf(
		"cv=%.3f tau=%+.2f (p=%.3g, effective n=%.0f) relative_change=%.2f outliers=%.0f%% step_score=%.2f",
		s.cv, s.tau, s.mk.P, s.mk.NEff, s.relChange, s.outlierFrac*100, s.stepScore))
	emit(g, gr, map[string]float64{
		"constant": constant, "steady": clamp01(steady), "fluctuating": fluctuating,
		"spiky": spiky, "rising": rising, "falling": falling, "step": step,
		"trending": trend,
	})
}

// algoTrend answers only "is it going anywhere", which is often all a
// classifier needs (a growing history list, a filling filesystem).
func (e *Engine) algoTrend(g *Group, metric derive.Val, haveMetric bool, gr *GroupResult) {
	pts, ok := seriesOf(metric, haveMetric, 4, gr)
	if !ok {
		return
	}
	s := describe(pts, e.Res.Interval)
	gr.Statistics = s.evidence()
	rising := math.Min(math.Min(derive.Ramp(s.tau, 0.2, 0.55), derive.Ramp(s.relChange, 0.1, 0.4)), s.sig)
	falling := math.Min(math.Min(derive.Ramp(-s.tau, 0.2, 0.55), derive.Ramp(s.relChange, 0.1, 0.4)), s.sig)
	gr.Evidence = append(gr.Evidence, fmt.Sprintf("tau=%+.2f (p=%.3g, effective n=%.0f) slope=%+.4g/s over %.0fs",
		s.tau, s.mk.P, s.mk.NEff, s.slope, s.spanS))
	emit(g, gr, map[string]float64{
		"rising": rising, "falling": falling, "flat": 1 - math.Max(rising, falling),
	})
}

func (e *Engine) algoVariability(g *Group, metric derive.Val, haveMetric bool, gr *GroupResult) {
	pts, ok := seriesOf(metric, haveMetric, 3, gr)
	if !ok {
		return
	}
	s := describe(pts, e.Res.Interval)
	gr.Statistics = s.evidence()
	gr.Evidence = append(gr.Evidence, fmt.Sprintf("cv=%.3f (sd=%.4g mean=%.4g)", s.cv, s.sd, s.mean))
	constant := 0.0
	if s.sd <= tiny {
		constant = 1
	}
	emit(g, gr, map[string]float64{
		"constant": constant,
		"steady":   math.Min(1-constant, derive.Ramp(s.cv, 0.20, 0.08)),
		"variable": derive.Trapezoid(s.cv, 0.10, 0.20, 0.45, 0.70),
		"erratic":  derive.Ramp(s.cv, 0.45, 0.90),
	})
}

// algoBurstiness separates a smooth load from one that arrives in bursts, by
// comparing the peak and the p95 with the median.
func (e *Engine) algoBurstiness(g *Group, metric derive.Val, haveMetric bool, gr *GroupResult) {
	pts, ok := seriesOf(metric, haveMetric, 4, gr)
	if !ok {
		return
	}
	v := derive.Values(pts)
	med := math.Max(derive.Median(v), tiny)
	peak := derive.Max(v) / med
	p95 := derive.Percentile(v, 95) / med
	fano := derive.Stddev(v) * derive.Stddev(v) / math.Max(math.Abs(derive.Mean(v)), tiny)
	gr.Statistics = map[string]float64{"peak_over_median": peak, "p95_over_median": p95, "fano": fano}
	gr.Evidence = append(gr.Evidence, fmt.Sprintf("peak/median=%.2f p95/median=%.2f", peak, p95))
	emit(g, gr, map[string]float64{
		"smooth":      derive.Ramp(peak, 3, 1.5),
		"bursty":      derive.Trapezoid(peak, 2, 3, 8, 14),
		"very_bursty": derive.Ramp(peak, 8, 20),
	})
}

// algoDutyCycle reports how much of the window a condition held, which is the
// honest way to describe an intermittent problem.
func (e *Engine) algoDutyCycle(g *Group, metric derive.Val, haveMetric bool, gr *GroupResult) {
	pts, ok := seriesOf(metric, haveMetric, 2, gr)
	if !ok {
		return
	}
	th := 0.0
	if g.Threshold != nil {
		th = *g.Threshold
	}
	n := 0
	for _, p := range pts {
		if p.V > th {
			n++
		}
	}
	frac := float64(n) / float64(len(pts))
	gr.Value = &frac
	gr.Unit = "fraction"
	gr.Statistics = map[string]float64{"threshold": th, "samples_above": float64(n), "n": float64(len(pts)), "fraction": frac}
	gr.Evidence = append(gr.Evidence, fmt.Sprintf("%d of %d samples above %g (%.0f%% of the window)",
		n, len(pts), th, frac*100))
	emit(g, gr, map[string]float64{
		"never":          derive.Ramp(frac, 0.02, 0),
		"rarely":         derive.Trapezoid(frac, 0.0, 0.02, 0.15, 0.30),
		"intermittently": derive.Trapezoid(frac, 0.15, 0.30, 0.70, 0.85),
		"mostly":         derive.Trapezoid(frac, 0.70, 0.85, 0.98, 1.0),
		"always":         derive.Ramp(frac, 0.95, 1.0),
		"ever":           derive.Ramp(frac, 0, 0.02),
	})
}

// algoBimodality detects a series that alternates between two levels rather
// than varying around one -- a stalling server, or a workload that switches
// between two modes. Variance alone cannot tell those apart.
//
// Three conditions have to hold together, and each rules out a different way
// of being wrong: the two centres must be well separated relative to the
// within-cluster spread (otherwise it is one noisy mode), the gap must be a
// real fraction of the level (otherwise it is quantisation -- an integer gauge
// reading 2 and 3 splits perfectly and means nothing), and both clusters must
// actually be populated (otherwise the second "mode" is a single outlier).
func (e *Engine) algoBimodality(g *Group, metric derive.Val, haveMetric bool, gr *GroupResult) {
	pts, ok := seriesOf(metric, haveMetric, 6, gr)
	if !ok {
		return
	}
	v := derive.Values(pts)
	c1, c2, within, n1, n2 := derive.TwoMeans(v)
	gap := math.Abs(c2 - c1)
	sep := gap / math.Max(within, gap*1e-3)
	level := math.Max(math.Abs(derive.Mean(v)), tiny)
	relGap := gap / level
	balance := 0.0
	if n1+n2 > 0 {
		balance = 2 * float64(min(n1, n2)) / float64(n1+n2)
	}
	gr.Statistics = map[string]float64{
		"centre_low": math.Min(c1, c2), "centre_high": math.Max(c1, c2),
		"within_sd": within, "separation_sd": sep, "relative_gap": relGap,
		"balance": balance, "n_low": float64(n1), "n_high": float64(n2),
	}
	gr.Evidence = append(gr.Evidence, fmt.Sprintf(
		"two levels at %.4g (n=%d) and %.4g (n=%d): %.1f sd apart, gap is %.0f%% of the level",
		math.Min(c1, c2), n1, math.Max(c1, c2), n2, sep, relGap*100))
	bimodal := math.Min(derive.Ramp(sep, 3, 6),
		math.Min(derive.Ramp(relGap, 0.15, 0.4), derive.Ramp(balance, 0.1, 0.3)))
	emit(g, gr, map[string]float64{"unimodal": 1 - bimodal, "bimodal": bimodal})
}

// algoChangepoint reports whether the window contains a level shift, and where.
// That is the difference between "the server was always like this" and
// "something happened during the collection".
func (e *Engine) algoChangepoint(g *Group, metric derive.Val, haveMetric bool, gr *GroupResult) {
	pts, ok := seriesOf(metric, haveMetric, 6, gr)
	if !ok {
		return
	}
	s := describe(pts, e.Res.Interval)
	gr.Statistics = s.evidence()
	rel := s.splitDiff / math.Max(math.Abs(s.mean), tiny)
	when := ""
	if s.splitAt > 0 && s.splitAt < len(pts) {
		if t := pts[s.splitAt].T; !t.IsZero() {
			when = " at " + t.Format("15:04:05")
		} else {
			when = fmt.Sprintf(" at sample %d", pts[s.splitAt].I)
		}
	}
	gr.Evidence = append(gr.Evidence, fmt.Sprintf("best split%s: means differ by %.4g (%.0f%% of level), pooled sd %.4g",
		when, s.splitDiff, rel*100, s.splitPooled))
	shifted := math.Min(derive.Ramp(s.stepScore, 0.55, 0.85), derive.Ramp(rel, 0.15, 0.5))
	emit(g, gr, map[string]float64{"stable": 1 - shifted, "shifted": shifted})
}

// algoImbalance compares the instances of a feature against each other: cores,
// devices, mount points. An average hides a single pinned core or one hot
// device completely, which is exactly the case this exists to catch.
func (e *Engine) algoImbalance(g *Group, gr *GroupResult) {
	if g.Over == "" {
		gr.Unknown, gr.Reason = true, "an imbalance group needs \"over\""
		return
	}
	vals, err := e.Res.Resolve(g.Over)
	if err != nil {
		gr.Unknown, gr.Reason = true, err.Error()
		return
	}
	type inst struct {
		name string
		v    float64
	}
	var xs []inst
	for _, v := range vals {
		if v.Missing {
			continue
		}
		var f float64
		switch v.Type {
		case feature.TypeSeries:
			r, err := derive.Apply(v.Points, accessorOr(g.Of), e.Res.Interval)
			if err != nil {
				continue
			}
			f = r
		case feature.TypeNumeric:
			f = v.Num
		default:
			continue
		}
		name := v.Instance
		if name == "" {
			name = v.Name
		}
		xs = append(xs, inst{name, f})
	}
	if len(xs) < 2 {
		gr.Unknown, gr.Reason = true, fmt.Sprintf("%s has %d instances; imbalance needs at least 2", g.Over, len(xs))
		return
	}
	sort.Slice(xs, func(i, j int) bool { return xs[i].v < xs[j].v })
	lo, hi := xs[0], xs[len(xs)-1]
	var raw []float64
	for _, x := range xs {
		raw = append(raw, x.v)
	}
	mean := derive.Mean(raw)
	// Relative spread against the mean: scale-free, and defined even when the
	// minimum is zero (one idle device among busy ones).
	spread := (hi.v - lo.v) / math.Max(math.Abs(mean), tiny)
	// Concentration: how much of the total sits in the largest instance,
	// compared with an even split.
	total := 0.0
	for _, x := range raw {
		total += math.Abs(x)
	}
	conc := 0.0
	if total > tiny {
		conc = math.Abs(hi.v) / total * float64(len(xs))
	}
	gr.Value = &spread
	gr.Unit = "ratio"
	gr.Statistics = map[string]float64{
		"instances": float64(len(xs)), "min": lo.v, "max": hi.v, "mean": mean,
		"spread": spread, "concentration": conc,
	}
	gr.Evidence = append(gr.Evidence, fmt.Sprintf("%d instances: lowest %s=%.4g, highest %s=%.4g, mean %.4g",
		len(xs), lo.name, lo.v, hi.name, hi.v, mean))
	emit(g, gr, map[string]float64{
		"balanced":     derive.Ramp(spread, 0.5, 0.15),
		"mild":         derive.Trapezoid(spread, 0.2, 0.5, 1.0, 1.6),
		"severe":       derive.Ramp(spread, 1.0, 2.0),
		"concentrated": derive.Ramp(conc, 1.5, 3.0),
	})
}

// algoCorrelate ranks candidate explanations by how well each tracks the
// metric. This is attribution rather than description: the modifier that wins
// names the signal most likely driving the one being classified.
func (e *Engine) algoCorrelate(g *Group, metric derive.Val, haveMetric bool, gr *GroupResult) {
	pts, ok := seriesOf(metric, haveMetric, 4, gr)
	if !ok {
		return
	}
	if len(g.Candidates) == 0 {
		gr.Unknown, gr.Reason = true, "a correlate group needs candidates"
		return
	}
	degrees := map[string]float64{}
	stats := map[string]float64{}
	best, bestName := 0.0, ""
	tested := 0
	for _, cand := range g.Candidates {
		degrees[cand.Name] = 0
		vals, err := e.Res.Resolve(cand.Feature)
		if err != nil {
			gr.Evidence = append(gr.Evidence, cand.Name+": "+err.Error())
			continue
		}
		other := derive.Pool(vals)
		if len(vals) == 1 && vals[0].Type == feature.TypeSeries && !vals[0].Missing {
			other = vals[0].Points
		}
		xs, ys := derive.Align(other, pts)
		if g.On == "changes" {
			// Two series that both drift correlate whatever drives them;
			// their changes correlate only when they move together.
			xs, ys = derive.Differences(xs), derive.Differences(ys)
		}
		if len(xs) < 4 {
			gr.Evidence = append(gr.Evidence, cand.Name+": too few paired samples")
			continue
		}
		r, lag := derive.Pearson(xs, ys), 0
		if g.MaxLag > 0 {
			r, lag = derive.LaggedCorr(xs, ys, g.MaxLag)
		}
		tested++
		stats["r_"+cand.Name] = r
		if g.MaxLag > 0 {
			stats["lag_s_"+cand.Name] = float64(lag) * derive.MedianStep(pts, e.Res.Interval)
		}
		// A correlation is only evidence when it is above what chance gives
		// for this many samples, and only a positive one says the candidate
		// moves with the metric; a negative one is reported but does not vote.
		floor := math.Max(0.3, derive.SignificantR(float64(len(xs))))
		d := clamp01(derive.Ramp(r, floor, math.Max(0.8, floor+0.1)))
		degrees[cand.Name] = d
		if d > best {
			best, bestName = d, cand.Name
		}
	}
	if tested == 0 {
		gr.Unknown, gr.Reason = true, "no candidate could be correlated"
		return
	}
	degrees["none"] = 1 - best
	gr.Statistics = stats
	if bestName != "" {
		lead := ""
		if l := stats["lag_s_"+bestName]; l > 0 {
			lead = fmt.Sprintf(", leading by %.0f s", l)
		} else if l < 0 {
			lead = fmt.Sprintf(", lagging by %.0f s", -l)
		}
		gr.Evidence = append(gr.Evidence, fmt.Sprintf("best match %s (r=%+.2f%s)", bestName, stats["r_"+bestName], lead))
	} else {
		gr.Evidence = append(gr.Evidence, "no candidate correlates with the metric")
	}
	emit(g, gr, degrees)
}

// algoScalability relates throughput to concurrency: as X rises, does Y keep
// rising, flatten, or fall back? A server whose throughput falls while
// concurrency rises is saturated by definition, whatever the utilisation
// numbers say.
func (e *Engine) algoScalability(g *Group, gr *GroupResult) {
	if g.X == "" || g.Y == "" {
		gr.Unknown, gr.Reason = true, "a scalability group needs \"x\" (concurrency) and \"y\" (throughput)"
		return
	}
	xs, err := e.seriesFor(g.X)
	if err != nil {
		gr.Unknown, gr.Reason = true, err.Error()
		return
	}
	ys, err := e.seriesFor(g.Y)
	if err != nil {
		gr.Unknown, gr.Reason = true, err.Error()
		return
	}
	// Pair the two series on sample index.
	idx := map[int]float64{}
	for _, p := range ys {
		idx[p.I] = p.V
	}
	type pair struct{ x, y float64 }
	var ps []pair
	for _, p := range xs {
		if y, ok := idx[p.I]; ok {
			ps = append(ps, pair{p.V, y})
		}
	}
	if len(ps) == 0 && len(xs) == len(ys) {
		for i := range xs {
			ps = append(ps, pair{xs[i].V, ys[i].V})
		}
	}
	if len(ps) < 8 {
		gr.Unknown, gr.Reason = true, fmt.Sprintf("only %d aligned samples; scalability needs at least 8", len(ps))
		return
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].x < ps[j].x })
	if ps[len(ps)-1].x <= ps[0].x*1.2 && ps[len(ps)-1].x-ps[0].x < 1 {
		gr.Unknown, gr.Reason = true, "concurrency barely varied; nothing to infer about scaling"
		return
	}
	// Mean throughput in each of four concurrency quartiles.
	const bins = 4
	var means []float64
	for b := range bins {
		lo, hi := b*len(ps)/bins, (b+1)*len(ps)/bins
		if hi <= lo {
			continue
		}
		var acc float64
		for _, p := range ps[lo:hi] {
			acc += p.y
		}
		means = append(means, acc/float64(hi-lo))
	}
	if len(means) < 3 {
		gr.Unknown, gr.Reason = true, "not enough distinct concurrency levels"
		return
	}
	top := means[len(means)-1]
	peak := derive.Max(means)
	ratio := top / math.Max(peak, tiny)
	gr.Value = &ratio
	gr.Unit = "ratio"
	gr.Statistics = map[string]float64{
		"throughput_at_highest_concurrency": top, "peak_throughput": peak,
		"retention": ratio, "aligned_samples": float64(len(ps)),
	}
	gr.Evidence = append(gr.Evidence, fmt.Sprintf(
		"throughput by concurrency quartile: %s; highest quartile retains %.0f%% of peak",
		fmtFloats(means), ratio*100))
	collapse := derive.Ramp(ratio, 0.8, 0.5)
	scaling := derive.Ramp(ratio, 0.82, 0.97)
	emit(g, gr, map[string]float64{
		"scaling":  scaling,
		"plateau":  1 - math.Max(collapse, scaling),
		"collapse": collapse,
	})
}

// algoResidual asks whether the metric does what its drivers say it should.
// The metric is regressed on the candidates -- latency on IOPS, CPU on query
// rate -- with a robust fit, so the line describes how the metric normally
// follows the workload in this capture and the samples of an incident are
// left out of it. What is interesting is then what the workload does not
// explain: a stretch where latency rose with no rise in IOPS, CPU per query
// creeping up over the capture, or the metric simply not following its
// drivers at all. Correlation says two series move together; this says by
// how much one should move, and flags where it did not.
func (e *Engine) algoResidual(g *Group, metric derive.Val, haveMetric bool, gr *GroupResult) {
	pts, ok := seriesOf(metric, haveMetric, 12, gr)
	if !ok {
		return
	}
	if len(g.Candidates) == 0 {
		gr.Unknown, gr.Reason = true, "a residual group needs candidates: the drivers that should explain the metric"
		return
	}
	// Line every driver up against the metric's samples, and drop the ones
	// that cannot take part -- absent, mostly unaligned, or constant.
	type driver struct {
		name string
		vals []float64
	}
	var drivers []driver
	for _, cand := range g.Candidates {
		other, err := e.seriesFor(cand.Feature)
		if err != nil {
			gr.Evidence = append(gr.Evidence, cand.Name+": "+err.Error())
			continue
		}
		vals := derive.AlignOn(pts, other)
		have := 0
		for _, v := range vals {
			if !math.IsNaN(v) {
				have++
			}
		}
		if have < len(pts)/2 {
			gr.Evidence = append(gr.Evidence, fmt.Sprintf("%s: only %d of %d samples line up with the metric", cand.Name, have, len(pts)))
			continue
		}
		drivers = append(drivers, driver{cand.Name, vals})
	}
	var rows []int
	for i := range pts {
		ok := true
		for _, d := range drivers {
			if math.IsNaN(d.vals[i]) {
				ok = false
				break
			}
		}
		if ok {
			rows = append(rows, i)
		}
	}
	// A driver that did not move in the rows used cannot explain anything.
	kept := drivers[:0]
	for _, d := range drivers {
		lo, hi := math.Inf(1), math.Inf(-1)
		for _, i := range rows {
			lo, hi = math.Min(lo, d.vals[i]), math.Max(hi, d.vals[i])
		}
		if hi > lo {
			kept = append(kept, d)
		} else {
			gr.Evidence = append(gr.Evidence, d.name+": did not vary, so it cannot explain the metric")
		}
	}
	drivers = kept
	if len(drivers) == 0 {
		gr.Unknown, gr.Reason = true, "no driver both lined up with the metric and varied"
		return
	}
	if need := max(12, 4*(len(drivers)+1)); len(rows) < need {
		gr.Unknown, gr.Reason = true, fmt.Sprintf("only %d samples have every driver; need %d", len(rows), need)
		return
	}
	x := make([][]float64, len(rows))
	y := make([]float64, len(rows))
	for r, i := range rows {
		x[r] = make([]float64, len(drivers))
		for j, d := range drivers {
			x[r][j] = d.vals[i]
		}
		y[r] = pts[i].V
	}
	if derive.MAD(y) == 0 && derive.Max(y) == derive.Min(y) {
		gr.Unknown, gr.Reason = true, "the metric did not vary; there is nothing to explain"
		return
	}
	fit, err := derive.RobustRegress(x, y)
	if err != nil {
		gr.Unknown, gr.Reason = true, err.Error()
		return
	}

	// Residuals in robust standard deviations. The scale is floored at a
	// small share of the metric's own spread: when the drivers explain the
	// metric almost exactly, a residual scale near zero would turn rounding
	// into a twenty-sigma excursion.
	scale := math.Max(fit.Scale, 0.05*1.4826*derive.MAD(y))
	scale = math.Max(scale, 0.01*derive.Stddev(y))
	scale = math.Max(scale, tiny)
	th := 3.0
	if g.Threshold != nil && *g.Threshold > 0 {
		th = *g.Threshold
	}
	var over, under int
	peak, trough, peakAt := 0.0, 0.0, -1
	res := make([]feature.Point, len(rows))
	for r, i := range rows {
		z := fit.Residuals[r] / scale
		res[r] = feature.Point{T: pts[i].T, I: pts[i].I, V: z}
		switch {
		case z > th:
			over++
		case z < -th:
			under++
		}
		if z > peak {
			peak, peakAt = z, i
		}
		trough = math.Min(trough, z)
	}
	n := float64(len(rows))
	overFrac, underFrac := float64(over)/n, float64(under)/n

	// Drift: does the unexplained part trend? The same workload costing more
	// as the capture goes on is a different problem from a burst.
	mk := derive.MannKendall(res, e.Res.Interval)
	span := derive.Span(res, e.Res.Interval)
	if span <= 0 {
		span = (n - 1) * math.Max(e.Res.Interval, tiny)
	}
	// Measured against the spread left once the trend is taken out: the
	// residual scale includes the drift itself, and against it even a clean
	// ramp could never reach more than about three sigma.
	noise := 1.4826 * derive.MAD(derive.Detrend(res, e.Res.Interval))
	noise = math.Max(noise, 0.05)                       // res is in sigmas already; floor at 1/20 of one
	move := derive.TheilSen(res, e.Res.Interval) * span // in residual sigmas over the capture
	drift := move / noise                               // in noise sigmas
	// Clearly a trend (against the noise), and big enough to matter
	// (against the residual spread): a smooth series can have a tiny,
	// perfectly regular trend that is significant and irrelevant.
	sig := derive.Ramp(1-mk.P, 0.90, 0.99)
	driftUp := math.Min(sig, math.Min(derive.Ramp(drift, 1, 3), derive.Ramp(move, 0.5, 1.5)))
	driftDown := math.Min(sig, math.Min(derive.Ramp(-drift, 1, 3), derive.Ramp(-move, 0.5, 1.5)))

	stats := map[string]float64{
		"r2": fit.R2, "n": n, "intercept": fit.Coef[0], "residual_scale": scale,
		"excess_fraction": overFrac, "deficit_fraction": underFrac,
		"peak_z": peak, "trough_z": trough, "drift_sigma": drift, "drift_residual_sigma": move, "drift_p": mk.P,
		"threshold_z": th,
	}
	terms := fmt.Sprintf("%.4g", fit.Coef[0])
	for j, d := range drivers {
		stats["coef_"+d.name] = fit.Coef[j+1]
		terms += fmt.Sprintf(" %+.4g*%s", fit.Coef[j+1], d.name)
	}
	gr.Statistics = stats
	gr.Value = &peak
	gr.Unit = "sigma"
	gr.Evidence = append(gr.Evidence, fmt.Sprintf("robust fit over %d samples: metric ~ %s (R2=%.2f, residual sd %.4g)",
		len(rows), terms, fit.R2, scale))
	if over > 0 {
		when := ""
		if peakAt >= 0 {
			if t := pts[peakAt].T; !t.IsZero() {
				when = " at " + t.Format("15:04:05")
			} else {
				when = fmt.Sprintf(" at sample %d", pts[peakAt].I)
			}
		}
		gr.Evidence = append(gr.Evidence, fmt.Sprintf(
			"%d of %d samples above what the drivers explain by more than %.0f sigma; peak %+.1f sigma%s",
			over, len(rows), th, peak, when))
	}
	if under > 0 {
		gr.Evidence = append(gr.Evidence, fmt.Sprintf(
			"%d of %d samples below what the drivers explain by more than %.0f sigma", under, len(rows), th))
	}
	if driftUp > 0 || driftDown > 0 {
		gr.Evidence = append(gr.Evidence, fmt.Sprintf(
			"the unexplained part drifts by %+.1f residual sd over the capture, %.1f times its own noise (Mann-Kendall p=%.3g)",
			move, math.Abs(drift), mk.P))
	}
	explained := derive.Ramp(fit.R2, 0.4, 0.8)
	emit(g, gr, map[string]float64{
		"explained":   explained,
		"unexplained": 1 - derive.Ramp(fit.R2, 0.2, 0.5),
		// Under Gaussian noise 0.3% of samples pass 3 sigma; 2% is already
		// several times that, and 10% is a sustained episode.
		"excess":     derive.Ramp(overFrac, 0.02, 0.10),
		"deficit":    derive.Ramp(underFrac, 0.02, 0.10),
		"drift_up":   driftUp,
		"drift_down": driftDown,
	})
}

// seriesFor resolves a selector to one series, pooling instances if needed.
func (e *Engine) seriesFor(sel string) ([]feature.Point, error) {
	vals, err := e.Res.Resolve(sel)
	if err != nil {
		return nil, err
	}
	if len(vals) == 1 {
		if vals[0].Missing {
			return nil, fmt.Errorf("%s: %s", sel, vals[0].Note)
		}
		if vals[0].Type == feature.TypeSeries {
			return vals[0].Points, nil
		}
	}
	pts := derive.Pool(vals)
	if len(pts) == 0 {
		return nil, fmt.Errorf("%s: no series", sel)
	}
	return pts, nil
}

func fmtFloats(v []float64) string {
	out := ""
	for i, x := range v {
		if i > 0 {
			out += ", "
		}
		out += fmt.Sprintf("%.4g", x)
	}
	return out
}

// algoPeriodicity asks whether a series repeats: a checkpoint every few
// minutes, a cron job, a monitoring poll, a batch that runs every second
// minute. The autocorrelation of the detrended series is searched for its
// highest peak among lags that fit at least three times into the capture;
// a peak above the white-noise band is a cycle, and its lag is the period.
func (e *Engine) algoPeriodicity(g *Group, metric derive.Val, haveMetric bool, gr *GroupResult) {
	pts, ok := seriesOf(metric, haveMetric, 12, gr)
	if !ok {
		return
	}
	res := derive.Detrend(pts, e.Res.Interval)
	lag, peak, bound := derive.Period(res)
	step := derive.MedianStep(pts, e.Res.Interval)
	periodic := 0.0
	if lag > 0 {
		periodic = derive.Ramp(peak, bound, math.Max(0.5, bound+0.15))
	}
	gr.Statistics = map[string]float64{"period_s": float64(lag) * step, "acf_peak": peak,
		"noise_bound": bound, "n": float64(len(pts))}
	if lag > 0 {
		gr.Evidence = append(gr.Evidence, fmt.Sprintf("repeats every %.0f s (autocorrelation %.2f, noise band %.2f)",
			float64(lag)*step, peak, bound))
	} else {
		gr.Evidence = append(gr.Evidence, "no repeating cycle")
	}
	emit(g, gr, map[string]float64{"periodic": periodic, "aperiodic": 1 - periodic})
}

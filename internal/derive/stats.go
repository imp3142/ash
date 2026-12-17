// Package derive implements the layer above raw extraction: the statistical
// accessors every time-series feature exposes for free (A.avg, A.min, A.max,
// A.slope, ...) and the expression language used by the computed rules
// (ratios, derivatives, correlations -- ASH's "condensed knowledge").
package derive

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"ash/internal/feature"
)

// Accessors are the reducers available as a "." suffix on any time-series
// feature, plus every "pNN" percentile. Declaring a feature as a time-series
// therefore declares ~20 numeric features with it.
var Accessors = []string{
	"avg", "mean", "min", "min_value", "max", "max_value", "first", "last",
	"sum", "count", "n", "median", "stddev", "variance", "range", "cv",
	"delta", "rate", "slope", "d_max", "d_min", "nonzero_ratio", "zero_ratio",
	"span_s", "integral", "p50", "p90", "p95", "p99",
	// restarts of a counter inside the capture
	"resets",
	// sharded captures: pt-stalk iterations separated by --sleep, several
	// short collections of one ticket (see Shards)
	"shards", "coverage", "shard_hit", "shard_cv", "longest_run",
	// series-valued accessors
	"diff", "per_s",
}

// IsAccessor reports whether s names a reducer (pNN is accepted for any NN).
func IsAccessor(s string) bool {
	for _, a := range Accessors {
		if a == s {
			return true
		}
	}
	if len(s) > 1 && (s[0] == 'p' || s[0] == 'P') {
		if q, err := strconv.ParseFloat(s[1:], 64); err == nil && q >= 0 && q <= 100 {
			return true
		}
	}
	return false
}

// AccessorUnit adjusts the unit string for accessors that change dimension.
func AccessorUnit(unit, acc string) string {
	switch acc {
	case "count", "n":
		return "samples"
	case "slope", "rate":
		if unit == "" {
			return "per_s"
		}
		return unit + "/s"
	case "span_s", "longest_run":
		return "s"
	case "shards":
		return "shards"
	case "coverage", "shard_hit":
		return "ratio"
	case "cv", "nonzero_ratio", "zero_ratio", "shard_cv":
		return "ratio"
	case "integral":
		if unit == "" {
			return "s"
		}
		return unit + "*s"
	}
	return unit
}

// Apply reduces a time-series with one accessor. interval is the collection's
// sampling interval, used when the source carries no timestamps.
func Apply(pts []feature.Point, acc string, interval float64) (float64, error) {
	if len(pts) == 0 {
		return 0, fmt.Errorf("empty series")
	}
	vals := make([]float64, len(pts))
	for i, p := range pts {
		vals[i] = p.V
	}
	switch strings.ToLower(acc) {
	case "avg", "mean":
		return mean(vals), nil
	case "min", "min_value":
		return minOf(vals), nil
	case "max", "max_value":
		return maxOf(vals), nil
	case "first":
		return vals[0], nil
	case "last":
		return vals[len(vals)-1], nil
	case "sum":
		return sum(vals), nil
	case "count", "n":
		return float64(len(vals)), nil
	case "median":
		return percentile(vals, 50), nil
	case "stddev":
		return math.Sqrt(variance(vals)), nil
	case "variance":
		return variance(vals), nil
	case "range":
		return maxOf(vals) - minOf(vals), nil
	case "cv":
		m := mean(vals)
		if m == 0 {
			return 0, nil
		}
		return math.Sqrt(variance(vals)) / math.Abs(m), nil
	case "delta":
		return vals[len(vals)-1] - vals[0], nil
	case "rate":
		d := Span(pts, interval)
		if d <= 0 {
			return 0, fmt.Errorf("zero time span")
		}
		return (vals[len(vals)-1] - vals[0]) / d, nil
	case "slope":
		return slope(pts, interval), nil
	case "d_max":
		return diffExtreme(vals, true), nil
	case "d_min":
		return diffExtreme(vals, false), nil
	case "nonzero_ratio":
		n := 0
		for _, v := range vals {
			if v != 0 {
				n++
			}
		}
		return float64(n) / float64(len(vals)), nil
	case "zero_ratio":
		n := 0
		for _, v := range vals {
			if v == 0 {
				n++
			}
		}
		return float64(n) / float64(len(vals)), nil
	case "span_s":
		return Span(pts, interval), nil
	case "shards":
		return float64(len(Shards(pts, interval))), nil
	case "coverage":
		return Coverage(pts, interval), nil
	case "shard_hit":
		return ShardHit(pts, interval), nil
	case "shard_cv":
		return ShardCV(pts, interval), nil
	case "longest_run":
		return LongestRun(pts, interval), nil
	case "integral":
		step := interval
		if step <= 0 {
			step = 1
		}
		return sum(vals) * step, nil
	}
	if len(acc) > 1 && (acc[0] == 'p' || acc[0] == 'P') {
		if q, err := strconv.ParseFloat(acc[1:], 64); err == nil {
			return percentile(vals, q), nil
		}
	}
	return 0, fmt.Errorf("unknown accessor %q", acc)
}

// Span is the wall-clock length of a series in seconds, from timestamps when
// the source has them and from the sampling interval otherwise.
func Span(pts []feature.Point, interval float64) float64 {
	if len(pts) < 2 {
		return 0
	}
	a, b := pts[0], pts[len(pts)-1]
	if !a.T.IsZero() && !b.T.IsZero() && b.T.After(a.T) {
		return b.T.Sub(a.T).Seconds()
	}
	if interval <= 0 {
		interval = 1
	}
	return float64(b.I-a.I) * interval
}

// seconds returns each point's x coordinate in seconds relative to the first.
func seconds(pts []feature.Point, interval float64) []float64 {
	if interval <= 0 {
		interval = 1
	}
	xs := make([]float64, len(pts))
	useT := !pts[0].T.IsZero()
	for i, p := range pts {
		if useT && !p.T.IsZero() {
			xs[i] = p.T.Sub(pts[0].T).Seconds()
		} else {
			xs[i] = float64(p.I-pts[0].I) * interval
		}
	}
	return xs
}

// slope is the least-squares first derivative, per second: the "derivative of
// series" from the ASH condensed-knowledge list.
func slope(pts []feature.Point, interval float64) float64 {
	if len(pts) < 2 {
		return 0
	}
	xs := seconds(pts, interval)
	var sx, sy, sxy, sxx float64
	n := float64(len(pts))
	for i, p := range pts {
		sx += xs[i]
		sy += p.V
		sxy += xs[i] * p.V
		sxx += xs[i] * xs[i]
	}
	den := n*sxx - sx*sx
	if den == 0 {
		return 0
	}
	return (n*sxy - sx*sy) / den
}

func diffExtreme(vals []float64, wantMax bool) float64 {
	if len(vals) < 2 {
		return 0
	}
	best := vals[1] - vals[0]
	for i := 2; i < len(vals); i++ {
		d := vals[i] - vals[i-1]
		if (wantMax && d > best) || (!wantMax && d < best) {
			best = d
		}
	}
	return best
}

func mean(v []float64) float64 { return sum(v) / float64(len(v)) }

func sum(v []float64) float64 {
	t := 0.0
	for _, x := range v {
		t += x
	}
	return t
}

func minOf(v []float64) float64 {
	m := math.Inf(1)
	for _, x := range v {
		m = math.Min(m, x)
	}
	return m
}

func maxOf(v []float64) float64 {
	m := math.Inf(-1)
	for _, x := range v {
		m = math.Max(m, x)
	}
	return m
}

func variance(v []float64) float64 {
	if len(v) < 2 {
		return 0
	}
	m := mean(v)
	t := 0.0
	for _, x := range v {
		t += (x - m) * (x - m)
	}
	return t / float64(len(v)-1)
}

func percentile(v []float64, q float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	if len(s) == 1 {
		return s[0]
	}
	pos := (q / 100) * float64(len(s)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo < 0 {
		lo = 0
	}
	if hi >= len(s) {
		hi = len(s) - 1
	}
	if lo == hi {
		return s[lo]
	}
	frac := pos - float64(lo)
	return s[lo]*(1-frac) + s[hi]*frac
}

// Corr is Pearson's r between two series, aligned on sample index.
func Corr(a, b []feature.Point) (float64, error) {
	xs, ys := align(a, b)
	if len(xs) < 3 {
		return 0, fmt.Errorf("need at least 3 aligned samples, have %d", len(xs))
	}
	mx, my := mean(xs), mean(ys)
	var num, dx, dy float64
	for i := range xs {
		num += (xs[i] - mx) * (ys[i] - my)
		dx += (xs[i] - mx) * (xs[i] - mx)
		dy += (ys[i] - my) * (ys[i] - my)
	}
	if dx == 0 || dy == 0 {
		return 0, fmt.Errorf("a series is constant")
	}
	return num / math.Sqrt(dx*dy), nil
}

// Cov is the sample covariance of two series.
func Cov(a, b []feature.Point) (float64, error) {
	xs, ys := align(a, b)
	if len(xs) < 2 {
		return 0, fmt.Errorf("need at least 2 aligned samples")
	}
	mx, my := mean(xs), mean(ys)
	t := 0.0
	for i := range xs {
		t += (xs[i] - mx) * (ys[i] - my)
	}
	return t / float64(len(xs)-1), nil
}

func align(a, b []feature.Point) ([]float64, []float64) {
	if pairs, ok := pairByTime(a, b); ok {
		xs, ys := make([]float64, len(pairs)), make([]float64, len(pairs))
		for i, pr := range pairs {
			xs[i], ys[i] = pr.a, pr.b
		}
		return xs, ys
	}
	idx := make(map[int]float64, len(b))
	for _, p := range b {
		idx[p.I] = p.V
	}
	var xs, ys []float64
	for _, p := range a {
		if v, ok := idx[p.I]; ok {
			xs = append(xs, p.V)
			ys = append(ys, v)
		}
	}
	if len(xs) == 0 && len(a) == len(b) {
		// Sources with disjoint index bases (different files) still line up
		// positionally when the sample counts match.
		for i := range a {
			xs = append(xs, a[i].V)
			ys = append(ys, b[i].V)
		}
	}
	return xs, ys
}

// Diff returns the per-sample first difference of a series, divided by the
// elapsed seconds between samples: the rate of a raw counter.
func Diff(pts []feature.Point, interval float64) []feature.Point {
	if len(pts) < 2 {
		return nil
	}
	xs := seconds(pts, interval)
	out := make([]feature.Point, 0, len(pts)-1)
	for i := 1; i < len(pts); i++ {
		dt := xs[i] - xs[i-1]
		if dt <= 0 {
			dt = interval
		}
		if dt <= 0 {
			dt = 1
		}
		out = append(out, feature.Point{I: pts[i].I, T: pts[i].T, V: (pts[i].V - pts[i-1].V) / dt})
	}
	return out
}

// Shards splits a series into its contiguous stretches. A capture is often
// several short ones: pt-stalk iterations separated by --sleep, or a ticket's
// collections taken minutes apart. A gap longer than five sampling steps
// (and at least ten seconds) starts a new shard, so a command that ran late
// on a loaded server does not split a capture, and the next iteration of a
// pt-stalk run with no sleep does not either. A series without timestamps is
// one shard: there is nothing to measure a gap with.
func Shards(pts []feature.Point, interval float64) [][]feature.Point {
	if len(pts) == 0 {
		return nil
	}
	// Snapshots may share a timestamp -- some pt-stalk versions stamp every
	// processlist snapshot of an iteration with the iteration's TS -- so
	// only an undated or backwards series is taken as one shard.
	for i, p := range pts {
		if p.T.IsZero() || (i > 0 && p.T.Before(pts[i-1].T)) {
			return [][]feature.Point{pts}
		}
	}
	step := Step(pts)
	if step <= 0 {
		step = interval
	}
	if step <= 0 {
		step = 1
	}
	gap := math.Max(5*step, 10)
	var out [][]feature.Point
	start := 0
	for i := 1; i < len(pts); i++ {
		if pts[i].T.Sub(pts[i-1].T).Seconds() > gap {
			out = append(out, pts[start:i])
			start = i
		}
	}
	return append(out, pts[start:])
}

// shardStep is the sampling step used to give each sample a width.
func shardStep(pts []feature.Point, interval float64) float64 {
	if s := Step(pts); s > 0 {
		return s
	}
	if interval > 0 {
		return interval
	}
	return 1
}

// Coverage is the share of the capture's wall-clock span that was sampled:
// 1 for one continuous stretch, small for a few short shards spread over an
// hour. Each sample stands for one step of time.
func Coverage(pts []feature.Point, interval float64) float64 {
	if len(pts) < 2 {
		return 1
	}
	step := shardStep(pts, interval)
	sampled := 0.0
	for _, s := range Shards(pts, interval) {
		sampled += Span(s, interval) + step
	}
	total := Span(pts, interval) + step
	if total <= 0 {
		return 1
	}
	return math.Min(1, sampled/total)
}

// ShardHit is the share of shards in which the series is non-zero at least
// once. Over a condition -- {threads} > {cores} -- it separates a problem
// seen in every shard from an episode caught in one.
func ShardHit(pts []feature.Point, interval float64) float64 {
	shards := Shards(pts, interval)
	if len(shards) == 0 {
		return 0
	}
	hit := 0
	for _, s := range shards {
		for _, p := range s {
			if p.V != 0 && !math.IsNaN(p.V) {
				hit++
				break
			}
		}
	}
	return float64(hit) / float64(len(shards))
}

// ShardCV is the coefficient of variation of the shards' means: how much the
// level moves between shards, with what happens inside each averaged away.
// One shard gives 0.
func ShardCV(pts []feature.Point, interval float64) float64 {
	shards := Shards(pts, interval)
	if len(shards) < 2 {
		return 0
	}
	means := make([]float64, len(shards))
	for i, s := range shards {
		means[i] = mean(pointVals(s))
	}
	m := mean(means)
	if m == 0 {
		return 0
	}
	return math.Sqrt(variance(means)) / math.Abs(m)
}

// LongestRun is the longest stretch, in seconds, over which the series stays
// non-zero without leaving its shard. Over a condition it tells a sustained
// state from blips, and needs only a few samples to do it: ten seconds of
// pile-up in a thirty-second capture is already sustained.
func LongestRun(pts []feature.Point, interval float64) float64 {
	step := shardStep(pts, interval)
	best := 0.0
	for _, s := range Shards(pts, interval) {
		run := -1
		for i, p := range s {
			on := p.V != 0 && !math.IsNaN(p.V)
			if on && run < 0 {
				run = i
			}
			if !on || i == len(s)-1 {
				end := i - 1
				if on {
					end = i
				}
				if run >= 0 {
					best = math.Max(best, Span(s[run:end+1], interval)+step)
				}
				run = -1
			}
		}
	}
	return best
}

// Within is the largest sum of a series over any stretch of at most the
// given number of seconds, by the samples' own times.
func Within(pts []feature.Point, length, interval float64) float64 {
	if len(pts) == 0 {
		return 0
	}
	xs := seconds(pts, interval)
	best, sum := math.Inf(-1), 0.0
	lo := 0
	for hi := range pts {
		sum += pts[hi].V
		for xs[hi]-xs[lo] >= length {
			sum -= pts[lo].V
			lo++
		}
		best = math.Max(best, sum)
	}
	return best
}

// Ramp is the standard fuzzy shoulder: membership 0 at a, 1 at b, linear in
// between and clamped outside. Because it is defined by where it is 0 and
// where it is 1 rather than by a direction, passing a > b gives a falling
// shoulder -- 1 below b, 0 above a -- which is what "low" and "none" bands
// need.
func Ramp(x, a, b float64) float64 {
	if a == b {
		if x >= a {
			return 1
		}
		return 0
	}
	t := (x - a) / (b - a)
	switch {
	case t <= 0:
		return 0
	case t >= 1:
		return 1
	}
	return t
}

// Trapezoid is the classic fuzzy set membership: 0 below a, rising to 1 at b,
// flat until c, falling to 0 at d.
func Trapezoid(x, a, b, c, d float64) float64 {
	switch {
	case x < a || x > d:
		return 0
	case x >= b && x <= c:
		return 1
	case x < b:
		return Ramp(x, a, b)
	default:
		return 1 - Ramp(x, c, d)
	}
}

// TheilSen is a slope estimate robust to outliers: the median of the pairwise
// slopes. A single spike cannot swing it the way least squares can.
func TheilSen(pts []feature.Point, interval float64) float64 {
	if len(pts) < 2 {
		return 0
	}
	xs := seconds(pts, interval)
	var slopes []float64
	for i := 0; i < len(pts); i++ {
		for j := i + 1; j < len(pts); j++ {
			dx := xs[j] - xs[i]
			if dx == 0 {
				continue
			}
			slopes = append(slopes, (pts[j].V-pts[i].V)/dx)
		}
	}
	if len(slopes) == 0 {
		return 0
	}
	return percentile(slopes, 50)
}

// KendallTau is the Mann-Kendall trend statistic in [-1, 1]: the normalised
// excess of increasing over decreasing sample pairs. It answers "is this going
// somewhere" without assuming the movement is linear.
func KendallTau(pts []feature.Point) float64 {
	n := len(pts)
	if n < 3 {
		return 0
	}
	var s float64
	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			switch {
			case pts[j].V > pts[i].V:
				s++
			case pts[j].V < pts[i].V:
				s--
			}
		}
	}
	return s / (float64(n) * float64(n-1) / 2)
}

// MAD is the median absolute deviation, a spread estimate that ignores spikes.
func MAD(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	med := percentile(vals, 50)
	dev := make([]float64, len(vals))
	for i, v := range vals {
		dev[i] = math.Abs(v - med)
	}
	return percentile(dev, 50)
}

// Median exposes the percentile helper for the classifier algorithms.
func Median(vals []float64) float64 { return percentile(vals, 50) }

// Percentile exposes interpolated percentiles.
func Percentile(vals []float64, q float64) float64 { return percentile(vals, q) }

// Mean, Stddev and Values are small exported helpers for the same reason.
func Mean(vals []float64) float64   { return mean(vals) }
func Stddev(vals []float64) float64 { return math.Sqrt(variance(vals)) }
func Min(vals []float64) float64    { return minOf(vals) }
func Max(vals []float64) float64    { return maxOf(vals) }

// Values flattens a series to its sample values.
func Values(pts []feature.Point) []float64 {
	out := make([]float64, len(pts))
	for i, p := range pts {
		out[i] = p.V
	}
	return out
}

// BestSplit finds the index that best separates the series into two runs with
// different means, and returns the split, the absolute mean difference and the
// pooled standard deviation within the two runs. It is the cheap changepoint
// test: a large difference with small pooled spread is a step, not noise.
func BestSplit(vals []float64) (at int, diff, pooled float64) {
	n := len(vals)
	if n < 4 {
		return 0, 0, 0
	}
	// Each side needs a tenth of the series (and at least two samples): a
	// "shift" in the last two samples of three hundred is an outlier at the
	// edge, not a change of regime.
	minSeg := max(2, n/10)
	best := -1.0
	for k := minSeg; k <= n-minSeg; k++ {
		l, r := vals[:k], vals[k:]
		d := math.Abs(mean(l) - mean(r))
		if d > best {
			best, at = d, k
		}
	}
	l, r := vals[:at], vals[at:]
	vl, vr := variance(l), variance(r)
	pooled = math.Sqrt((vl*float64(len(l)-1) + vr*float64(len(r)-1)) / math.Max(1, float64(n-2)))
	return at, best, pooled
}

// TwoMeans is 1-D k-means with k=2, used to test a series for bimodality. It
// returns the two centres, the pooled within-cluster spread and the two
// cluster populations -- the populations matter, because a "second mode"
// holding one sample out of sixty is an outlier, not a mode.
func TwoMeans(vals []float64) (c1, c2, within float64, n1, n2 int) {
	if len(vals) < 4 {
		return 0, 0, 0, 0, 0
	}
	sorted := append([]float64(nil), vals...)
	sort.Float64s(sorted)
	c1, c2 = sorted[0], sorted[len(sorted)-1]
	if c1 == c2 {
		return c1, c2, 0, len(vals), 0
	}
	var g1, g2 []float64
	for range 25 {
		g1, g2 = nil, nil
		for _, v := range vals {
			if math.Abs(v-c1) <= math.Abs(v-c2) {
				g1 = append(g1, v)
			} else {
				g2 = append(g2, v)
			}
		}
		if len(g1) == 0 || len(g2) == 0 {
			break
		}
		m1, m2 := mean(g1), mean(g2)
		if m1 == c1 && m2 == c2 {
			break
		}
		c1, c2 = m1, m2
	}
	if len(g1) == 0 || len(g2) == 0 {
		return c1, c2, 0, len(g1), len(g2)
	}
	within = math.Sqrt((variance(g1)*float64(max(1, len(g1)-1)) + variance(g2)*float64(max(1, len(g2)-1))) /
		math.Max(1, float64(len(vals)-2)))
	return c1, c2, within, len(g1), len(g2)
}

// pair is one sample of a matched with one of b, stamped with the point whose
// timeline the result follows.
type pair struct {
	a, b float64
	at   feature.Point
}

// pairByTime matches two timestamped series sample by sample in time rather
// than by position.
//
// Position is only meaningful when both series were sampled on one clock, as
// every pt-stalk file is. Series from a PMM dump are not: PMM scrapes at
// several resolutions (1 s, 5 s, 60 s) and mysqld_exporter and node_exporter
// at different instants, so the fifth sample of a 1 s series is not the fifth
// of a 5 s one. The result follows the coarser series: each of its samples is
// matched with the nearest sample of the finer one -- if that sample lies in
// the coarse sample's own slot, within half a coarse step (and at least one
// fine step, for jitter). Nothing is invented between samples and nothing is
// paired across a gap.
//
// ok is false when either series lacks timestamps or repeats one, which
// leaves the caller to pair by position.
func pairByTime(a, b []feature.Point) ([]pair, bool) {
	if len(a) == 0 || len(b) == 0 || !timestamped(a) || !timestamped(b) {
		return nil, false
	}
	coarse, fine, swapped := a, b, false
	if Step(b) > Step(a) {
		coarse, fine, swapped = b, a, true
	}
	tol := math.Max(Step(coarse)/2, Step(fine))
	ft := make([]time.Time, len(fine))
	for i, p := range fine {
		ft[i] = p.T
	}
	var out []pair
	for _, p := range coarse {
		j := sort.Search(len(ft), func(i int) bool { return !ft[i].Before(p.T) })
		best, bestD := -1, math.Inf(1)
		for _, k := range []int{j - 1, j} {
			if k < 0 || k >= len(ft) {
				continue
			}
			if d := math.Abs(ft[k].Sub(p.T).Seconds()); d < bestD {
				best, bestD = k, d
			}
		}
		if best < 0 || (tol > 0 && bestD > tol) {
			continue
		}
		pr := pair{a: p.V, b: fine[best].V, at: p}
		if swapped {
			pr.a, pr.b = fine[best].V, p.V
		}
		out = append(out, pr)
	}
	return out, true
}

// timestamped reports whether every sample has its own, strictly later
// timestamp. Two snapshots stamped with one iteration's time -- the paired
// SHOW ENGINE INNODB STATUS captures of a pt-stalk iteration -- cannot be told
// apart by time, so such a series is paired by position.
func timestamped(pts []feature.Point) bool {
	for i, p := range pts {
		if p.T.IsZero() || (i > 0 && !p.T.After(pts[i-1].T)) {
			return false
		}
	}
	return true
}

// Step is a series' sampling interval in seconds: the median gap between
// consecutive timestamps, or 0 when there are none to measure.
func Step(pts []feature.Point) float64 {
	var gaps []float64
	for i := 1; i < len(pts); i++ {
		if pts[i].T.IsZero() || pts[i-1].T.IsZero() {
			continue
		}
		if d := pts[i].T.Sub(pts[i-1].T).Seconds(); d > 0 {
			gaps = append(gaps, d)
		}
	}
	if len(gaps) == 0 {
		return 0
	}
	sort.Float64s(gaps)
	return gaps[len(gaps)/2]
}

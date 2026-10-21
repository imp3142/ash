package derive

import (
	"math"
	"sort"

	"ash/internal/feature"
)

// Time-series statistics that need more than one pass over a series: counter
// reconstruction, trend significance, periodicity and lagged correlation.
//
// MySQL's status variables are mostly cumulative counters sampled every few
// seconds, which brings three hazards a naive reading falls into:
//
//   - a counter restarts at zero on FLUSH STATUS or a restart, and a first
//     difference across that reads as a huge negative rate;
//   - consecutive samples are autocorrelated (each is mostly the previous one
//     plus a little), so a trend test that assumes independent samples finds
//     "significant" trends in noise;
//   - two series that both drift correlate whether or not one drives the
//     other, and a cause shows up ahead of its effect, not at the same
//     instant.
//
// The functions here are the standard remedies for each.

// Monotone rebuilds a cumulative counter across resets. A restart or FLUSH
// STATUS takes a counter back to near zero, so a sample below half its
// predecessor is a reset: the increment is the new value itself (the
// convention Prometheus' rate() uses), and later samples carry the offset.
// A smaller dip is not a reset. Some "counters" are sums over a changing set
// of instances (SHOW ENGINE INNODB MUTEX lists only the mutexes that waited),
// and dip by a hair; treating that as a restart would add the whole lifetime
// total to the rate. Such a dip is held at the previous value. The result is
// non-decreasing, and every accessor -- delta, rate, slope, per_s -- reads it
// the way it would read a counter that never reset. resets counts the
// restarts found.
func Monotone(pts []feature.Point) (out []feature.Point, resets int) {
	if len(pts) == 0 {
		return pts, 0
	}
	out = make([]feature.Point, len(pts))
	offset := 0.0
	out[0] = pts[0]
	for i := 1; i < len(pts); i++ {
		if pts[i].V < pts[i-1].V/2 {
			offset += pts[i-1].V
			resets++
		}
		out[i] = pts[i]
		out[i].V = math.Max(pts[i].V+offset, out[i-1].V)
	}
	return out, resets
}

// MK is the result of a Mann-Kendall trend test.
type MK struct {
	N   int
	S   float64 // sum of signs over all pairs
	Var float64 // variance of S under no trend, ties and autocorrelation corrected
	Z   float64 // standardised S, continuity corrected
	P   float64 // two-sided p-value
	R1  float64 // lag-1 autocorrelation of the detrended series
	// NEff is the effective number of independent samples after the
	// autocorrelation correction.
	NEff float64
}

// MannKendall tests a series for a monotonic trend. The variance of S is
// corrected for ties, and for serial correlation by the lag-1 factor of
// Matalas and Bayley-Hammersley: with positive autocorrelation the series
// holds fewer independent observations than samples, and Var(S) is inflated
// by (1 + r1) / (1 - r1). r1 is taken from the series with its Theil-Sen
// trend removed, so the trend itself is not mistaken for autocorrelation.
func MannKendall(pts []feature.Point, interval float64) MK {
	n := len(pts)
	m := MK{N: n, NEff: float64(n), P: 1}
	if n < 3 {
		return m
	}
	for i := 0; i < n-1; i++ {
		for j := i + 1; j < n; j++ {
			switch d := pts[j].V - pts[i].V; {
			case d > 0:
				m.S++
			case d < 0:
				m.S--
			}
		}
	}
	// Tie correction: groups of equal values reduce the variance.
	counts := map[float64]int{}
	for _, p := range pts {
		counts[p.V]++
	}
	fn := float64(n)
	v := fn * (fn - 1) * (2*fn + 5)
	for _, t := range counts {
		if t > 1 {
			ft := float64(t)
			v -= ft * (ft - 1) * (2*ft + 5)
		}
	}
	v /= 18
	if v <= 0 {
		return m
	}
	m.R1 = Lag1(Detrend(pts, interval))
	if m.R1 > 0 {
		r := math.Min(m.R1, 0.95)
		f := (1 + r) / (1 - r)
		v *= f
		m.NEff = fn / f
	}
	m.Var = v
	switch {
	case m.S > 0:
		m.Z = (m.S - 1) / math.Sqrt(v)
	case m.S < 0:
		m.Z = (m.S + 1) / math.Sqrt(v)
	}
	m.P = math.Erfc(math.Abs(m.Z) / math.Sqrt2)
	return m
}

// Detrend removes a series' Theil-Sen line, leaving the residuals.
func Detrend(pts []feature.Point, interval float64) []float64 {
	if len(pts) == 0 {
		return nil
	}
	b := TheilSen(pts, interval)
	xs := seconds(pts, interval)
	res := make([]float64, len(pts))
	for i, p := range pts {
		res[i] = p.V - b*xs[i]
	}
	med := Median(res)
	for i := range res {
		res[i] -= med
	}
	return res
}

// Lag1 is the lag-1 autocorrelation of a sequence.
func Lag1(v []float64) float64 {
	a := ACF(v, 1)
	if len(a) < 2 {
		return 0
	}
	return a[1]
}

// ACF is the sample autocorrelation function up to maxLag (index 0 is 1).
func ACF(v []float64, maxLag int) []float64 {
	n := len(v)
	if n < 3 {
		return nil
	}
	if maxLag >= n {
		maxLag = n - 1
	}
	m := mean(v)
	den := 0.0
	for _, x := range v {
		den += (x - m) * (x - m)
	}
	out := make([]float64, maxLag+1)
	if den <= 0 {
		return out
	}
	for k := 0; k <= maxLag; k++ {
		num := 0.0
		for t := 0; t+k < n; t++ {
			num += (v[t] - m) * (v[t+k] - m)
		}
		out[k] = num / den
	}
	return out
}

// Period finds the dominant cycle of a detrended series: the lag of the
// highest local maximum of its autocorrelation, among lags that fit at least
// three times into the series. bound is the 95% band for white noise,
// 1.96 / sqrt(n); a peak below it is not a cycle.
func Period(v []float64) (lag int, peak, bound float64) {
	n := len(v)
	bound = 1.96 / math.Sqrt(math.Max(float64(n), 1))
	if n < 9 {
		return 0, 0, bound
	}
	a := ACF(v, n/3)
	for k := 2; k < len(a)-1; k++ {
		if a[k] > a[k-1] && a[k] >= a[k+1] && a[k] > peak {
			lag, peak = k, a[k]
		}
	}
	return lag, peak, bound
}

// Align pairs two series sample by sample: by time when both carry distinct
// timestamps, else by index.
func Align(a, b []feature.Point) ([]float64, []float64) { return align(a, b) }

// Differences returns first differences, the usual way to take shared drift
// out of two series before correlating them.
func Differences(v []float64) []float64 {
	if len(v) < 2 {
		return nil
	}
	out := make([]float64, len(v)-1)
	for i := 1; i < len(v); i++ {
		out[i-1] = v[i] - v[i-1]
	}
	return out
}

// Pearson is the correlation of two equal-length sequences.
func Pearson(x, y []float64) float64 {
	n := len(x)
	if n < 3 || len(y) != n {
		return 0
	}
	mx, my := mean(x), mean(y)
	var sxy, sxx, syy float64
	for i := range x {
		dx, dy := x[i]-mx, y[i]-my
		sxy += dx * dy
		sxx += dx * dx
		syy += dy * dy
	}
	if sxx <= 0 || syy <= 0 {
		return 0
	}
	return sxy / math.Sqrt(sxx*syy)
}

// LaggedCorr finds the lag in [-maxLag, maxLag] at which y best follows x:
// a positive lag means y moves lag samples after x does, i.e. x leads. Each
// lag needs at least eight overlapping pairs. The zero-lag correlation wins
// ties, so a lead is only claimed when it is actually stronger.
func LaggedCorr(x, y []float64, maxLag int) (r float64, lag int) {
	best := math.Inf(-1)
	lags := make([]int, 0, 2*maxLag+1)
	lags = append(lags, 0)
	for k := 1; k <= maxLag; k++ {
		lags = append(lags, k, -k)
	}
	for _, k := range lags {
		var xs, ys []float64
		switch {
		case k >= 0 && k < len(x):
			xs, ys = x[:len(x)-k], y[k:]
		case k < 0 && -k < len(y):
			xs, ys = x[-k:], y[:len(y)+k]
		default:
			continue
		}
		if len(xs) < 8 {
			continue
		}
		if c := Pearson(xs, ys); c > best+1e-9 {
			best, lag = c, k
		}
	}
	if math.IsInf(best, -1) {
		return 0, 0
	}
	return best, lag
}

// SignificantR is the smallest correlation distinguishable from zero at 95%
// with n effective samples.
func SignificantR(n float64) float64 {
	if n <= 3 {
		return 1
	}
	return 1.96 / math.Sqrt(n-1)
}

// MedianStep is the typical spacing of a series in seconds.
func MedianStep(pts []feature.Point, interval float64) float64 {
	xs := seconds(pts, interval)
	if len(xs) < 2 {
		return interval
	}
	d := make([]float64, 0, len(xs)-1)
	for i := 1; i < len(xs); i++ {
		if xs[i] > xs[i-1] {
			d = append(d, xs[i]-xs[i-1])
		}
	}
	if len(d) == 0 {
		return interval
	}
	sort.Float64s(d)
	return d[len(d)/2]
}

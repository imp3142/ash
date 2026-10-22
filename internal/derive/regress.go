package derive

import (
	"errors"
	"math"
	"sort"

	"ash/internal/feature"
)

// Fit is a linear model y ~ b0 + b1*x1 + ... + bk*xk.
type Fit struct {
	// Coef holds the intercept first, then one slope per predictor, in the
	// predictors' own units.
	Coef []float64
	// R2 is the share of the metric's variance the predictors explain,
	// computed over the samples the fit trusts (weighted by Weights), so a
	// handful of excursions do not hide an otherwise tight relationship.
	R2 float64
	// Residuals are y minus the fitted value, one per sample.
	Residuals []float64
	// Weights are the Huber weights of the last iteration: 1 for a sample
	// the fit treats as ordinary, less for one it discounts as an outlier.
	Weights []float64
	// Scale is the robust standard deviation of the residuals (1.4826 MAD).
	Scale float64
}

// Predict evaluates the model at one row of predictors.
func (f *Fit) Predict(x []float64) float64 {
	v := f.Coef[0]
	for j, xj := range x {
		v += f.Coef[j+1] * xj
	}
	return v
}

// huberK is the usual tuning constant: 95% efficiency on Gaussian noise,
// while a sample beyond 1.345 sigma loses influence in proportion.
const huberK = 1.345

// RobustRegress fits y on the columns of x (x[i] is the i-th sample's
// predictors) by iteratively reweighted least squares with Huber weights --
// what Weka's LinearRegression does without the outlier problem. Ordinary
// least squares lets the samples of an incident pull the line towards them,
// which is exactly the part of the capture the residuals are meant to
// expose; the Huber weights discount them, so the line describes how the
// metric normally follows its drivers and the incident stands out from it.
func RobustRegress(x [][]float64, y []float64) (*Fit, error) {
	n := len(y)
	if n == 0 || len(x) != n {
		return nil, errors.New("regression needs one row of predictors per sample")
	}
	k := len(x[0])
	if n < k+3 {
		return nil, errors.New("too few samples for the number of predictors")
	}
	// Standardise the predictors: counters in millions beside percentages
	// would otherwise make the normal equations needlessly ill-conditioned.
	mu, sd := make([]float64, k), make([]float64, k)
	for j := range k {
		col := make([]float64, n)
		for i := range n {
			col[i] = x[i][j]
		}
		mu[j] = mean(col)
		sd[j] = math.Sqrt(variance(col))
		if sd[j] == 0 {
			return nil, errors.New("a predictor does not vary")
		}
	}
	z := make([][]float64, n)
	for i := range n {
		z[i] = make([]float64, k+1)
		z[i][0] = 1
		for j := range k {
			z[i][j+1] = (x[i][j] - mu[j]) / sd[j]
		}
	}

	w := make([]float64, n)
	for i := range w {
		w[i] = 1
	}
	var beta, res []float64
	var scale float64
	for iter := range 30 {
		b, err := weightedLS(z, y, w)
		if err != nil {
			return nil, err
		}
		res = make([]float64, n)
		for i := range n {
			p := 0.0
			for j, zj := range z[i] {
				p += b[j] * zj
			}
			res[i] = y[i] - p
		}
		scale = 1.4826 * MAD(res)
		converged := beta != nil && maxAbsDiff(b, beta) < 1e-9*(1+maxAbs(b))
		beta = b
		if scale == 0 || converged || iter == 29 {
			break
		}
		for i, r := range res {
			u := math.Abs(r) / scale
			w[i] = 1
			if u > huberK {
				w[i] = huberK / u
			}
		}
	}

	// Back to the predictors' own units.
	coef := make([]float64, k+1)
	coef[0] = beta[0]
	for j := range k {
		coef[j+1] = beta[j+1] / sd[j]
		coef[0] -= coef[j+1] * mu[j]
	}
	var sw, swy float64
	for i := range n {
		sw += w[i]
		swy += w[i] * y[i]
	}
	ybar := swy / sw
	var ssr, sst float64
	for i := range n {
		ssr += w[i] * res[i] * res[i]
		d := y[i] - ybar
		sst += w[i] * d * d
	}
	r2 := 0.0
	if sst > 0 {
		r2 = math.Max(0, 1-ssr/sst)
	}
	return &Fit{Coef: coef, R2: r2, Residuals: res, Weights: w, Scale: scale}, nil
}

// weightedLS solves (Z'WZ) b = Z'Wy by Gaussian elimination with partial
// pivoting. The predictors are few, so nothing cleverer is needed.
func weightedLS(z [][]float64, y, w []float64) ([]float64, error) {
	p := len(z[0])
	a := make([][]float64, p)
	for r := range p {
		a[r] = make([]float64, p+1)
	}
	for i := range z {
		for r := range p {
			wr := w[i] * z[i][r]
			for c := range p {
				a[r][c] += wr * z[i][c]
			}
			a[r][p] += wr * y[i]
		}
	}
	for col := range p {
		piv := col
		for r := col + 1; r < p; r++ {
			if math.Abs(a[r][col]) > math.Abs(a[piv][col]) {
				piv = r
			}
		}
		if math.Abs(a[piv][col]) < 1e-10 {
			return nil, errors.New("the predictors are collinear: one is a combination of the others")
		}
		a[col], a[piv] = a[piv], a[col]
		for r := range p {
			if r == col {
				continue
			}
			f := a[r][col] / a[col][col]
			for c := col; c <= p; c++ {
				a[r][c] -= f * a[col][c]
			}
		}
	}
	b := make([]float64, p)
	for r := range p {
		b[r] = a[r][p] / a[r][r]
	}
	return b, nil
}

func maxAbs(v []float64) float64 {
	m := 0.0
	for _, x := range v {
		m = math.Max(m, math.Abs(x))
	}
	return m
}

func maxAbsDiff(a, b []float64) float64 {
	m := 0.0
	for i := range a {
		m = math.Max(m, math.Abs(a[i]-b[i]))
	}
	return m
}

// AlignOn returns other's value at each sample of base, NaN where other has
// none. Pairing follows the same rules as Align -- by timestamp when both
// series have them, else by sample index, else by position when the counts
// match -- but keeps base's samples in place, so several series can be
// lined up against one.
func AlignOn(base, other []feature.Point) []float64 {
	out := make([]float64, len(base))
	for i := range out {
		out[i] = math.NaN()
	}
	if len(base) == 0 || len(other) == 0 {
		return out
	}
	if timestamped(base) && timestamped(other) {
		sb, so := Step(base), Step(other)
		tol := math.Max(math.Max(sb, so)/2, math.Min(sb, so))
		for i, p := range base {
			j := sort.Search(len(other), func(k int) bool { return !other[k].T.Before(p.T) })
			best, bestD := -1, math.Inf(1)
			for _, k := range []int{j - 1, j} {
				if k < 0 || k >= len(other) {
					continue
				}
				if d := math.Abs(other[k].T.Sub(p.T).Seconds()); d < bestD {
					best, bestD = k, d
				}
			}
			if best >= 0 && (tol <= 0 || bestD <= tol) {
				out[i] = other[best].V
			}
		}
		return out
	}
	idx := make(map[int]float64, len(other))
	for _, p := range other {
		idx[p.I] = p.V
	}
	found := false
	for i, p := range base {
		if v, ok := idx[p.I]; ok {
			out[i] = v
			found = true
		}
	}
	if !found && len(base) == len(other) {
		for i := range base {
			out[i] = other[i].V
		}
	}
	return out
}

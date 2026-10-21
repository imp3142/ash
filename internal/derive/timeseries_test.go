package derive

import (
	"math"
	"math/rand"
	"testing"

	"ash/internal/feature"
)

func tsPoints(v []float64) []feature.Point {
	out := make([]feature.Point, len(v))
	for i, x := range v {
		out[i] = feature.Point{I: i, V: x}
	}
	return out
}

func TestMonotoneTakesResetsOut(t *testing.T) {
	// 100, 110, 120, FLUSH STATUS, 5, 15
	pts, n := Monotone(tsPoints([]float64{100, 110, 120, 5, 15}))
	want := []float64{100, 110, 120, 125, 135}
	if n != 1 {
		t.Fatalf("resets = %d, want 1", n)
	}
	for i, p := range pts {
		if p.V != want[i] {
			t.Fatalf("rebuilt = %v, want %v", Values(pts), want)
		}
	}
	// A summed counter that dips by a hair has not restarted.
	if pts, n := Monotone(tsPoints([]float64{91317721, 91318235, 91318234, 91318429})); n != 0 || pts[2].V != 91318235 {
		t.Errorf("a one-count dip read as a reset: %v (%d resets)", Values(pts), n)
	}
	for _, d := range Diff(pts, 1) {
		if d.V < 0 {
			t.Fatalf("a rebuilt counter has a negative rate: %v", Values(Diff(pts, 1)))
		}
	}
}

// Strongly autocorrelated noise drifts, and an uncorrected test calls the
// drift a trend. The corrected test must find a real trend and not invent
// one more often than chance allows.
func TestMannKendallIsCorrectedForAutocorrelation(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	trend := make([]float64, 60)
	for i := range trend {
		trend[i] = float64(i) + rng.NormFloat64()*3
	}
	if m := MannKendall(tsPoints(trend), 1); m.P > 0.01 {
		t.Errorf("a clear trend: p = %.3g", m.P)
	}
	false_ := 0
	for run := 0; run < 200; run++ {
		v := make([]float64, 60)
		x := 0.0
		for i := range v {
			x = 0.7*x + rng.NormFloat64()
			v[i] = x
		}
		if MannKendall(tsPoints(v), 1).P < 0.05 {
			false_++
		}
	}
	// 5% expected; allow for the lag-1 correction being approximate.
	if false_ > 30 {
		t.Errorf("AR(1) noise read as a trend in %d of 200 runs", false_)
	}
}

func TestPeriodFindsACycle(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	v := make([]float64, 120)
	for i := range v {
		v[i] = math.Sin(2*math.Pi*float64(i)/10) + rng.NormFloat64()*0.3 + float64(i)*0.05
	}
	lag, peak, bound := Period(Detrend(tsPoints(v), 1))
	if lag < 9 || lag > 11 || peak < bound {
		t.Errorf("period lag %d, peak %.2f, bound %.2f; want about 10", lag, peak, bound)
	}
	noise := make([]float64, 120)
	for i := range noise {
		noise[i] = rng.NormFloat64()
	}
	if _, peak, bound := Period(noise); peak > bound+0.15 {
		t.Errorf("white noise has a cycle: peak %.2f over bound %.2f", peak, bound)
	}
}

func TestLaggedCorrFindsTheLead(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	x := make([]float64, 80)
	for i := range x {
		x[i] = rng.NormFloat64()
	}
	y := make([]float64, 80)
	for i := 3; i < len(y); i++ {
		y[i] = x[i-3] + rng.NormFloat64()*0.2 // y follows x three samples later
	}
	r, lag := LaggedCorr(x, y, 5)
	if lag != 3 || r < 0.8 {
		t.Errorf("lag %d, r %.2f; want x leading by 3", lag, r)
	}
}

// defined() is about presence, not arithmetic: a variable whose value is a
// word (query_cache_type = OFF) is defined even though it is not a number.
func TestDefinedSeesNonNumericValues(t *testing.T) {
	r := &Resolver{}
	v, err := r.call("defined", []Val{{Missing: true, Exists: true}})
	if err != nil || v.Num != 1 {
		t.Errorf("defined(OFF) = %v, %v; want 1", v.Num, err)
	}
	v, _ = r.call("defined", []Val{{Missing: true}})
	if v.Num != 0 {
		t.Errorf("defined(missing) = %v; want 0", v.Num)
	}
}

// A counter shown to a reader is its rate, reset-aware; its count since
// start is not something a person can read.
func TestAsRateShowsACounterPerSecond(t *testing.T) {
	v := &feature.Value{Name: "c", Type: feature.TypeSeries, Unit: "statements",
		Points: tsPoints([]float64{1000, 1010, 1030, 5, 25})} // FLUSH STATUS before the fourth
	r := AsRate(v, 1)
	if r.Shown != "rate" || r.Unit != AccessorUnit("statements", "rate") {
		t.Errorf("shown %q, unit %q", r.Shown, r.Unit)
	}
	want := []float64{10, 20, 5, 20}
	for i, p := range r.Points {
		if p.V != want[i] {
			t.Fatalf("rates %v, want %v", Values(r.Points), want)
		}
	}
	if v.Points[0].V != 1000 {
		t.Error("AsRate changed the value it was given")
	}
}

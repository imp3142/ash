package derive_test

import (
	"math"
	"testing"
	"time"

	"ash/internal/derive"
	"ash/internal/feature"
)

// The robust fit must find the line the ordinary samples follow, not the one
// an incident drags it towards: that is what the residuals exist to expose.
func TestRobustRegressResistsOutliers(t *testing.T) {
	var x [][]float64
	var y []float64
	for i := range 100 {
		xi := float64(i)
		yi := 3 + 2*xi + math.Sin(float64(i)) // deterministic noise
		if i >= 80 && i < 90 {
			yi += 80 // the incident
		}
		x = append(x, []float64{xi})
		y = append(y, yi)
	}
	fit, err := derive.RobustRegress(x, y)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(fit.Coef[1]-2) > 0.05 || math.Abs(fit.Coef[0]-3) > 1.5 {
		t.Errorf("fit %v; want close to intercept 3, slope 2", fit.Coef)
	}
	if fit.Residuals[85] < 70 {
		t.Errorf("the incident should stand out from the line, residual %.1f", fit.Residuals[85])
	}
	if fit.Weights[85] > 0.2 || fit.Weights[10] < 0.99 {
		t.Errorf("weights: incident %.2f, ordinary %.2f", fit.Weights[85], fit.Weights[10])
	}
	if fit.R2 < 0.99 {
		t.Errorf("R2 %.3f over the trusted samples; the line explains them almost exactly", fit.R2)
	}
}

func TestRobustRegressTwoPredictors(t *testing.T) {
	var x [][]float64
	var y []float64
	for i := range 60 {
		a, b := float64(i%7), float64((i*3)%11)
		x = append(x, []float64{a * 1e6, b}) // wildly different scales
		y = append(y, 1+0.5e-6*a*1e6+4*b)
	}
	fit, err := derive.RobustRegress(x, y)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(fit.Coef[1]-0.5e-6) > 1e-9 || math.Abs(fit.Coef[2]-4) > 1e-6 || math.Abs(fit.Coef[0]-1) > 1e-6 {
		t.Errorf("coefficients %v, want [1 5e-07 4]", fit.Coef)
	}
}

func TestRobustRegressRefusesCollinear(t *testing.T) {
	var x [][]float64
	var y []float64
	for i := range 30 {
		x = append(x, []float64{float64(i), 2 * float64(i)})
		y = append(y, float64(i))
	}
	if _, err := derive.RobustRegress(x, y); err == nil {
		t.Error("two predictors that are one predictor should be refused, not fitted")
	}
}

func TestAlignOn(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var base, other []feature.Point
	for i := range 8 {
		base = append(base, feature.Point{T: t0.Add(time.Duration(i) * time.Second), I: i, V: float64(i)})
	}
	// other is sampled a little late, and stops after second 4: jitter is
	// paired, but nothing is invented across the gap after it.
	for s := range 5 {
		other = append(other, feature.Point{T: t0.Add(time.Duration(s)*time.Second + 100*time.Millisecond), I: s, V: 10 * float64(s)})
	}
	got := derive.AlignOn(base, other)
	want := []float64{0, 10, 20, 30, 40, 40, math.NaN(), math.NaN()}
	for i := range want {
		if math.IsNaN(want[i]) != math.IsNaN(got[i]) || (!math.IsNaN(want[i]) && got[i] != want[i]) {
			t.Errorf("AlignOn = %v, want %v", got, want)
			break
		}
	}
}

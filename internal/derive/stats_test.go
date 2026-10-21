package derive

import (
	"math"
	"testing"
	"time"

	"ash/internal/feature"
)

func pts(vals ...float64) []feature.Point {
	base := time.Unix(1789028181, 0)
	out := make([]feature.Point, len(vals))
	for i, v := range vals {
		out[i] = feature.Point{I: i, T: base.Add(time.Duration(i) * time.Second), V: v}
	}
	return out
}

func TestAccessors(t *testing.T) {
	s := pts(1, 2, 3, 4, 5)
	for _, c := range []struct {
		acc  string
		want float64
	}{
		{"avg", 3}, {"min", 1}, {"max", 5}, {"min_value", 1}, {"max_value", 5},
		{"first", 1}, {"last", 5}, {"sum", 15}, {"count", 5}, {"median", 3},
		{"range", 4}, {"delta", 4}, {"p50", 3}, {"p100", 5},
		{"nonzero_ratio", 1}, {"zero_ratio", 0}, {"span_s", 4},
		// 1 unit per second, measured by least squares and by endpoints alike
		{"slope", 1}, {"rate", 1}, {"d_max", 1}, {"d_min", 1},
	} {
		got, err := Apply(s, c.acc, 1)
		if err != nil {
			t.Errorf("%s: %v", c.acc, err)
			continue
		}
		if math.Abs(got-c.want) > 1e-9 {
			t.Errorf("%s = %v, want %v", c.acc, got, c.want)
		}
	}
	if _, err := Apply(s, "nonsense", 1); err == nil {
		t.Error("unknown accessor should error")
	}
	if _, err := Apply(nil, "avg", 1); err == nil {
		t.Error("empty series should error")
	}
}

// A counter's slope is its per-second rate, which is the whole point of
// declaring raw counters rather than pre-computed rates.
func TestSlopeOfCounter(t *testing.T) {
	s := pts(1000, 1035, 1070, 1105, 1140) // +35 per second
	got, err := Apply(s, "slope", 1)
	if err != nil || math.Abs(got-35) > 1e-9 {
		t.Fatalf("slope = %v (err %v), want 35", got, err)
	}
	d := Diff(s, 1)
	if len(d) != 4 || d[0].V != 35 {
		t.Fatalf("diff = %+v", d)
	}
}

func TestCorr(t *testing.T) {
	a := pts(1, 2, 3, 4, 5)
	if r, err := Corr(a, pts(2, 4, 6, 8, 10)); err != nil || math.Abs(r-1) > 1e-9 {
		t.Errorf("perfect positive: r=%v err=%v", r, err)
	}
	if r, err := Corr(a, pts(5, 4, 3, 2, 1)); err != nil || math.Abs(r+1) > 1e-9 {
		t.Errorf("perfect negative: r=%v err=%v", r, err)
	}
	if _, err := Corr(a, pts(1, 1, 1, 1, 1)); err == nil {
		t.Error("a constant series has no correlation; want an error, not 0")
	}
	if _, err := Corr(pts(1, 2), pts(1, 2)); err == nil {
		t.Error("two samples is not enough for a correlation")
	}
}

func TestPercentileInterpolates(t *testing.T) {
	s := pts(0, 10, 20, 30, 40, 50, 60, 70, 80, 90, 100)
	got, _ := Apply(s, "p95", 1)
	if math.Abs(got-95) > 1e-9 {
		t.Errorf("p95 = %v, want 95", got)
	}
}

func TestIsAccessor(t *testing.T) {
	for _, ok := range []string{"avg", "max_value", "p99", "p99.9", "slope", "diff"} {
		if !IsAccessor(ok) {
			t.Errorf("%q should be an accessor", ok)
		}
	}
	for _, bad := range []string{"", "Threads_running", "p101", "pxyz"} {
		if IsAccessor(bad) {
			t.Errorf("%q should not be an accessor", bad)
		}
	}
}

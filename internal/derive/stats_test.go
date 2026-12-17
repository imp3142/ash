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

// Within reads the densest stretch, so it does not grow with the capture.
func TestWithin(t *testing.T) {
	at := func(secs ...int) []feature.Point {
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		var pts []feature.Point
		for s := 0; s <= 100000; s += 100 {
			v := 0.0
			for _, e := range secs {
				if e == s {
					v = 1
				}
			}
			pts = append(pts, feature.Point{I: s / 100, T: base.Add(time.Duration(s) * time.Second), V: v})
		}
		return pts
	}
	// Seven events across a day: never more than one in ten minutes.
	if got := Within(at(1000, 15000, 30000, 45000, 60000, 75000, 90000), 600, 1); got != 1 {
		t.Errorf("spread events: %v, want 1", got)
	}
	// Three of them inside five minutes.
	if got := Within(at(1000, 50000, 50100, 50300, 90000), 600, 1); got != 3 {
		t.Errorf("a burst: %v, want 3", got)
	}
	if got := Within(at(), 600, 1); got != 0 {
		t.Errorf("no events: %v", got)
	}
}

// Shards, Coverage, ShardHit, ShardCV and LongestRun read a capture made of
// separate stretches the way pt-stalk with --sleep writes one.
func TestShards(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// three 10-sample shards at 1 s, 300 s apart; the value is 1 only in
	// the middle shard, for four consecutive samples
	var pts []feature.Point
	i := 0
	for s := 0; s < 3; s++ {
		for k := 0; k < 10; k++ {
			v := 0.0
			if s == 1 && k >= 3 && k < 7 {
				v = 1
			}
			pts = append(pts, feature.Point{I: i, T: base.Add(time.Duration(s*300+k) * time.Second), V: v})
			i++
		}
	}
	if n := len(Shards(pts, 1)); n != 3 {
		t.Fatalf("shards = %d, want 3", n)
	}
	if c := Coverage(pts, 1); c < 0.04 || c > 0.05 {
		t.Errorf("coverage = %v, want 30/610", c)
	}
	if h := ShardHit(pts, 1); h < 0.33 || h > 0.34 {
		t.Errorf("shard_hit = %v, want 1/3", h)
	}
	if r := LongestRun(pts, 1); r != 4 {
		t.Errorf("longest_run = %v, want 4", r)
	}
	if cv := ShardCV(pts, 1); cv <= 0 {
		t.Errorf("shard_cv = %v, want > 0", cv)
	}
	// A command that ran three seconds late does not split a capture.
	late := []feature.Point{{I: 0, T: base, V: 1}, {I: 1, T: base.Add(time.Second), V: 1}, {I: 2, T: base.Add(2 * time.Second), V: 1}, {I: 3, T: base.Add(5 * time.Second), V: 1}}
	if n := len(Shards(late, 1)); n != 1 {
		t.Errorf("late sample split the capture into %d shards", n)
	}
	if c := Coverage(late, 1); c != 1 {
		t.Errorf("continuous coverage = %v", c)
	}
	if r := LongestRun(late, 1); r != 6 {
		t.Errorf("longest_run over a late sample = %v, want 6", r)
	}
	// No timestamps: one shard.
	if n := len(Shards([]feature.Point{{I: 0, V: 1}, {I: 9, V: 1}}, 1)); n != 1 {
		t.Errorf("untimed series: %d shards", n)
	}
}

// Snapshots stamped with their iteration's time still split into shards.
func TestShardsSharedStamps(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var pts []feature.Point
	for i, s := range []int{0, 0, 0, 31, 31, 31, 700, 700, 731, 731} {
		pts = append(pts, feature.Point{I: i, T: base.Add(time.Duration(s) * time.Second), V: 1})
	}
	if n := len(Shards(pts, 1)); n != 2 {
		t.Errorf("shards = %d, want 2", n)
	}
}

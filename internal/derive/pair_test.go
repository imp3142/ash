package derive

import (
	"testing"
	"time"

	"ash/internal/feature"
)

func series1(start time.Time, step time.Duration, n int, v func(i int) float64) []feature.Point {
	out := make([]feature.Point, n)
	for i := range out {
		out[i] = feature.Point{I: i, T: start.Add(time.Duration(i) * step), V: v(i)}
	}
	return out
}

// A 1 s series and a 5 s series scraped 0.4 s apart -- mysqld_exporter at high
// resolution, node_exporter at medium -- pair on the 5 s timeline, each with
// the 1 s sample nearest in time.
func TestPairByTimeAcrossResolutions(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	fast := series1(t0, time.Second, 60, func(i int) float64 { return float64(i) })
	slow := series1(t0.Add(400*time.Millisecond), 5*time.Second, 12, func(i int) float64 { return 1000 })

	out := zip(fast, slow, func(a, b float64) float64 { return a + b })
	if len(out) != 12 {
		t.Fatalf("%d pairs, want 12 (one per 5 s sample)", len(out))
	}
	for k, p := range out {
		if want := float64(5*k) + 1000; p.V != want {
			t.Errorf("pair %d = %v, want %v (the 1 s sample at %ds)", k, p.V, want, 5*k)
		}
	}
	// The same pairing, with the arguments swapped, keeps a on the left.
	out = zip(slow, fast, func(a, b float64) float64 { return a - b })
	if out[1].V != 1000-5 {
		t.Errorf("swapped pair = %v, want %v", out[1].V, 1000-5)
	}

	// A gap longer than the coarse step is not bridged.
	gappy := append(series1(t0, time.Second, 10, func(int) float64 { return 1 }),
		series1(t0.Add(40*time.Second), time.Second, 10, func(int) float64 { return 1 })...)
	for i := range gappy {
		gappy[i].I = i
	}
	out = zip(slow, gappy, func(a, b float64) float64 { return b })
	// The 5 s samples at 0.4, 5.4, 10.4, 40.4, 45.4 and 50.4 s have a 1 s
	// sample within half a step; those at 15.4 to 35.4 s fall in the gap.
	if len(out) != 6 {
		t.Errorf("%d pairs across a 30 s gap, want 6", len(out))
	}
}

// Two snapshots stamped with one time cannot be paired by time; they keep the
// positional pairing pt-stalk relies on.
func TestPairByPositionWhenTimestampsRepeat(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	a := []feature.Point{{I: 0, T: t0, V: 1}, {I: 1, T: t0, V: 2}}
	b := []feature.Point{{I: 0, T: t0, V: 10}, {I: 1, T: t0, V: 20}}
	out := zip(a, b, func(x, y float64) float64 { return x * y })
	if len(out) != 2 || out[0].V != 10 || out[1].V != 40 {
		t.Errorf("repeated timestamps paired as %+v, want positional 10, 40", out)
	}
}

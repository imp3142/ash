package extract

import (
	"math"
	"testing"
)

// A lazily kept counter gains many seconds in one interval after standing
// still: the gain is spread over the standstill, the total kept. A gain the
// interval can hold is not touched, even after an idle stretch.
func TestSpreadLumps(t *testing.T) {
	at := func(vs ...float64) []vmPoint {
		pts := make([]vmPoint, len(vs))
		for i, v := range vs {
			pts[i] = vmPoint{int64(i) * 5000, v}
		}
		return pts
	}
	// 20 s of busy time reported in one 5 s interval, after 40 s flat.
	got := vmRate(vmSpreadLumps(at(10, 10, 10, 10, 10, 10, 10, 10, 10, 30, 31), 1))
	for i, p := range got[:9] {
		if math.Abs(p.v-20.0/45) > 1e-9 {
			t.Errorf("interval %d: rate %v, want the lump spread evenly (%v)", i, p.v, 20.0/45)
		}
	}
	if math.Abs(got[9].v-0.2) > 1e-9 {
		t.Errorf("the interval after the lump: %v, want 0.2", got[9].v)
	}
	// Idle, then 4 s busy in 5 s: possible, so left as it is.
	got = vmRate(vmSpreadLumps(at(10, 10, 10, 14), 1))
	if got[0].v != 0 || got[1].v != 0 || math.Abs(got[2].v-0.8) > 1e-9 {
		t.Errorf("a possible gain was smeared: %v", got)
	}
}

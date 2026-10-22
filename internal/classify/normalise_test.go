package classify_test

import (
	"math"
	"path/filepath"
	"strings"
	"testing"

	"ash/internal/classify"
	"ash/internal/derive"
)

// rawCountUnits are units that describe something the host's size drives: how
// many threads, processes or I/O requests are in a state, or how many waits
// and connections arrive per second. Banded as absolute numbers, 16 means a
// pile-up on 4 CPUs and nothing on 100, so such a metric must be normalised.
var rawCountUnits = map[string]bool{
	"procs": true, "threads": true, "queries": true, "operations": true,
	"waits": true, "waits/s": true, "connections/s": true, "writes": true,
	// Retired by the relative-storage work: request rates are read as a share
	// of what the device demonstrably sustains, and open read views per CPU.
	"IO/s": true, "views": true,
}

// absoluteOnPurpose lists the classifiers allowed a raw count, and why.
var absoluteOnPurpose = map[string]string{
	"locking.blocking_threads": "one blocker holding up others is a defect of the workload, equally bad on any host",
	"locking.pileup_width":     "waiters behind one lock are stalled whatever the host size",
	"innodb.log_buffer_pressure": "every log wait is a transaction stalled on a full log buffer; the healthy rate is " +
		"zero on any host",
	"residual.concurrency": "classified in robust sigmas of its own residual against throughput, which is " +
		"scale-free; the raw count is only what is regressed",
}

func TestSizeDependentCountsAreNormalised(t *testing.T) {
	reg := classify.NewRegistry()
	loadPacks(t, filepath.Join("..", "..", "classifiers"), reg.LoadPack)
	for _, c := range reg.All() {
		if !rawCountUnits[c.Unit] {
			continue
		}
		if _, ok := absoluteOnPurpose[c.Name]; ok {
			continue
		}
		if strings.Contains(c.Metric, "{os.cpu.scale_count}") {
			t.Errorf("%s divides by the CPU count but still declares the raw unit %q", c.Name, c.Unit)
			continue
		}
		t.Errorf("%s bands a raw count (%s) of %s: normalise it (per CPU with {os.cpu.scale_count}, or by the "+
			"size it is measured against) or list it in absoluteOnPurpose with the reason", c.Name, c.Unit, c.Metric)
	}
}

// "At least this band" must not dip where one band's falling edge is shorter
// than the next band's rising edge. These are io.queue_depth's bands: deep
// falls 32->64 while very_deep rises 32->128, so summing degrees gives 0.33 at
// a queue of 64 -- as if a deeper queue were less deep.
func TestBandOrWorseHasNoDip(t *testing.T) {
	for _, tc := range []struct {
		queue string
		deep  float64 // deep+
		any   float64 // empty+, which every value satisfies
	}{
		{"2", 0, 1}, {"6", 0.5, 1}, {"32", 1, 1}, {"64", 1, 1}, {"500", 1, 1},
	} {
		reg := classify.NewRegistry()
		pack := `{"pack": "t", "classifiers": [
			{"name": "q", "title": "queue", "metric": "` + tc.queue + `", "groups": [{"name": "level", "modifiers": [
				{"name": "empty", "down": [0.5, 1.5]},
				{"name": "shallow", "band": [0.5, 1.5, 4, 8]},
				{"name": "deep", "band": [4, 8, 32, 64]},
				{"name": "very_deep", "up": [32, 128]}]}]},
			{"name": "probe", "title": "probe", "groups": [{"name": "g", "type": "fuzzy", "modifiers": [
				{"name": "deep_or_worse", "when": "{@q.deep+}"},
				{"name": "empty_or_worse", "when": "{@q.empty+}"}]}]}]}`
		if err := reg.LoadPack("t.json", []byte(pack)); err != nil {
			t.Fatal(err)
		}
		e := classify.NewEngine(&derive.Resolver{Interval: 1}, reg)
		c, _ := reg.Get("probe")
		r := e.Evaluate(c)
		deep, _ := r.Degree("deep_or_worse")
		any, _ := r.Degree("empty_or_worse")
		if math.Abs(deep-tc.deep) > 1e-9 || math.Abs(any-tc.any) > 1e-9 {
			t.Errorf("queue %s: deep+ = %.2f, empty+ = %.2f; want %.2f, %.2f", tc.queue, deep, any, tc.deep, tc.any)
		}
	}
}

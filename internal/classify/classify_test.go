package classify_test

import (
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"ash/internal/classify"
	"ash/internal/derive"
	"ash/internal/extract"
	"ash/internal/feature"
	"ash/internal/testfixture"
)

// End-to-end tests for stage #2 against the reference collection. As with the
// feature tests, the assertions are values checked by hand against notek/.

func load(t *testing.T) (*classify.Engine, *classify.Registry, *feature.Registry) {
	t.Helper()
	root := filepath.Join("..", "..")
	dir := testfixture.Require(t, root)
	feats := feature.NewRegistry()
	loadPacks(t, filepath.Join(root, "features"), func(name string, data []byte) error {
		return feats.LoadPack(name, data)
	})
	cls := classify.NewRegistry()
	loadPacks(t, filepath.Join(root, "classifiers"), func(name string, data []byte) error {
		return cls.LoadPack(name, data)
	})
	c, err := extract.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	eng := extract.NewEngine(c, feats)
	res := derive.Install(eng)
	return classify.NewEngine(res, cls), cls, feats
}

func loadPacks(t *testing.T, dir string, add func(string, []byte) error) {
	t.Helper()
	fsys := os.DirFS(dir)
	names, err := fs.Glob(fsys, "*.json")
	if err != nil || len(names) == 0 {
		t.Fatalf("no packs in %s: %v", dir, err)
	}
	sort.Strings(names)
	for _, n := range names {
		data, err := fs.ReadFile(fsys, n)
		if err != nil {
			t.Fatal(err)
		}
		if err := add(n, data); err != nil {
			t.Fatal(err)
		}
	}
}

func result(t *testing.T, e *classify.Engine, reg *classify.Registry, name string) *classify.Result {
	t.Helper()
	c, ok := reg.Get(name)
	if !ok {
		t.Fatalf("classifier %q not declared", name)
	}
	return e.Evaluate(c)
}

func degree(t *testing.T, r *classify.Result, modifier string) float64 {
	t.Helper()
	d, ok := r.Degree(modifier)
	if !ok {
		t.Fatalf("%s has no evaluated modifier %q (label %q, reason %q)", r.Name, modifier, r.Label(), r.Reason)
	}
	return d
}

func TestPacksValidate(t *testing.T) {
	e, cls, feats := load(t)
	if p := classify.Validate(cls, feats, e.Res); len(p) > 0 {
		t.Errorf("validation problems:\n%v", p)
	}
	if cls.Len() < 100 {
		t.Errorf("only %d classifiers declared; the packs look truncated", cls.Len())
	}
}

// Levels are normalised by machine size. The same raw load average must
// classify differently on a wide and a narrow host, and the notek host has 14
// virtual CPUs with a 1-minute load averaging about 2.9.
func TestNormalisedLevels(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	e, reg, _ := load(t)
	load1 := result(t, e, reg, "cpu.load_average")
	if load1.Unknown || !load1.Applicable {
		t.Fatalf("cpu.load_average: %s", load1.Reason)
	}
	var val float64
	for _, g := range load1.Groups {
		if g.Value != nil {
			val = *g.Value
		}
	}
	// 2.93 / 14 vCPU is an idle-to-light host, not a loaded one.
	if val <= 0.1 || val >= 0.4 {
		t.Errorf("normalised load = %v, expected roughly 0.2 for 14 CPUs", val)
	}
	if d := degree(t, load1, "extreme"); d != 0 {
		t.Errorf("extreme = %v on an idle host, want 0", d)
	}
	if degree(t, load1, "idle")+degree(t, load1, "light") == 0 {
		t.Error("expected the idle or light band to fire")
	}
	// Concurrency is per-CPU too.
	conc := result(t, e, reg, "mysql.concurrency")
	if d := degree(t, conc, "pile_up"); d != 0 {
		t.Errorf("pile_up = %v with 2 running threads on 14 CPUs, want 0", d)
	}
}

// A value on a band boundary must report partial membership of both
// neighbours rather than flipping between them. About 5% CPU sits on the
// idle/low boundary here, so both should be strictly between 0 and 1.
func TestBandOverlapIsGraded(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	e, reg, _ := load(t)
	r := result(t, e, reg, "cpu.usage")
	partial, sum := 0, 0.0
	for _, g := range r.Groups {
		if g.Name != "level" {
			continue
		}
		for _, m := range g.Modifiers {
			if m.Degree < 0 || m.Degree > 1 {
				t.Errorf("%s degree out of range: %v", m.Name, m.Degree)
			}
			if m.Degree > 0 && m.Degree < 1 {
				partial++
			}
			sum += m.Degree
		}
	}
	if partial < 2 {
		t.Errorf("expected two partially-matching bands on the boundary, got %d (total degree %v)", partial, sum)
	}
}

// Not applicable and unknown are different answers, and neither is "healthy".
func TestThreeOutcomes(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	e, reg, _ := load(t)
	// wsrep_provider is "none" here, so every Galera classifier sits out.
	for _, name := range []string{"galera.flow_control", "galera.cluster_membership", "galera.saturation"} {
		r := result(t, e, reg, name)
		if r.Applicable {
			t.Errorf("%s should not apply to a node with provider=none", name)
		}
		if r.Reason == "" {
			t.Errorf("%s: an inapplicable classifier must say why", name)
		}
	}
	// The server is not a replica.
	if r := result(t, e, reg, "replication.lag"); r.Applicable {
		t.Error("replication.lag should not apply to a non-replica")
	}
	// A per-transaction ratio on a server with no transactions is gated
	// rather than reported as an enormous number.
	if r := result(t, e, reg, "innodb.fsync_amplification"); r.Applicable {
		t.Error("fsync amplification should be gated when the transaction rate is zero")
	}
	// And an inapplicable classifier contributes 0 to a composite instead of
	// making it unknown.
	sat := result(t, e, reg, "saturation.dominant")
	if sat.Unknown || !sat.Applicable {
		t.Fatalf("saturation.dominant should still be decidable: %s", sat.Reason)
	}
	if d := degree(t, sat, "replication"); d != 0 {
		t.Errorf("replication bottleneck = %v with no replication configured, want 0", d)
	}
}

// The composite classifiers are the point of the fuzzy layer: they must be
// computed from their parts, not from their own thresholds.
func TestCompositesComposeTheirParts(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	e, reg, _ := load(t)
	io := result(t, e, reg, "io.saturation")
	storage := result(t, e, reg, "saturation.storage")
	if io.Unknown || storage.Unknown {
		t.Fatalf("io.saturation=%q storage=%q", io.Reason, storage.Reason)
	}
	// This host is idle, so both must agree there is no IO saturation.
	if degree(t, io, "none") < 0.5 {
		t.Errorf("io.saturation none = %v on an idle host", degree(t, io, "none"))
	}
	if degree(t, storage, "severe") != 0 {
		t.Errorf("saturation.storage severe = %v on an idle host", degree(t, storage, "severe"))
	}
	// Instance size is the weaker of the CPU and memory size classes: 14 CPUs
	// and 62 GiB are both "medium" here.
	size := result(t, e, reg, "config.instance_size")
	if got := size.Groups[0].Top; got != "medium" {
		t.Errorf("instance size = %q, want medium (14 vCPU / 62 GiB)", got)
	}
	if d := degree(t, size, "large"); d != 0 {
		t.Errorf("large = %v; adjacent size classes must not both saturate", d)
	}
}

// The collection was taken with pt-stalk --no-stalk on a server that had been
// up for four minutes, with the slow log off. Every one of those limits the
// conclusions any later stage may draw, and the headline has to say so.
func TestQualityAndHeadline(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	e, reg, _ := load(t)
	q := result(t, e, reg, "incident.collection_quality")
	if degree(t, q, "forced_collection") != 1 {
		t.Error("this collection was forced with --no-stalk; want forced_collection = 1")
	}
	if degree(t, q, "server_just_restarted") != 1 {
		t.Error("uptime was 233s; want server_just_restarted = 1")
	}
	if degree(t, q, "good") != 0 {
		t.Error("a forced collection of a just-restarted server is not good quality")
	}
	h := result(t, e, reg, "saturation.headline")
	if degree(t, h, "insufficient_evidence") != 1 {
		t.Errorf("headline should be insufficient_evidence, got %q", h.Label())
	}
}

func TestAlgorithmsProduceEvidence(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	e, reg, _ := load(t)
	// The shape algorithm must publish the statistics behind its verdict.
	r := result(t, e, reg, "saturation.profile")
	var sawShape, sawSplit, sawDuty bool
	for _, g := range r.Groups {
		switch g.Name {
		case "shape":
			sawShape = true
			for _, k := range []string{"cv", "kendall_tau", "slope_per_s", "outlier_fraction", "step_score"} {
				if _, ok := g.Statistics[k]; !ok {
					t.Errorf("shape statistics missing %q", k)
				}
			}
		case "change":
			sawSplit = true
			if len(g.Evidence) == 0 {
				t.Error("changepoint should report where the split was")
			}
		case "overload_duty":
			sawDuty = true
			if g.Value == nil || *g.Value != 0 {
				t.Errorf("duty cycle above 8 threads should be 0 on this collection, got %v", g.Value)
			}
		}
	}
	if !sawShape || !sawSplit || !sawDuty {
		t.Errorf("expected shape, change and duty groups (shape=%v split=%v duty=%v)", sawShape, sawSplit, sawDuty)
	}
	// Bimodality must not fire on a quantised gauge whose second "mode" holds
	// one sample: Threads_running is 2 in 59 samples and 3 in one.
	if d := degree(t, r, "bimodal"); d != 0 {
		t.Errorf("bimodal = %v for a 59/1 split, want 0", d)
	}
	// It must still fire on genuinely bimodal device latency.
	lat := result(t, e, reg, "io.latency_stability")
	if d := degree(t, lat, "bimodal"); d < 0.5 {
		t.Errorf("write latency on this NVMe is bimodal (about 1ms and 4.6ms), got %v", d)
	}
	// Imbalance compares instances, and the 14 cores here are balanced.
	bal := result(t, e, reg, "cpu.core_balance")
	if degree(t, bal, "balanced") < 0.5 {
		t.Errorf("14 evenly idle cores should be balanced, got %v", degree(t, bal, "balanced"))
	}
	for _, g := range bal.Groups {
		if n := g.Statistics["instances"]; n != 14 {
			t.Errorf("imbalance saw %v instances, want 14", n)
		}
	}
}

func TestCorrelateAttribution(t *testing.T) {
	e, reg, _ := load(t)
	r := result(t, e, reg, "attribution.concurrency_driver")
	if r.Unknown {
		t.Fatalf("attribution: %s", r.Reason)
	}
	// Every candidate must be reported, including those that could not be
	// scored -- silence about a candidate is not the same as ruling it out.
	for _, name := range []string{"io_wait", "disk_latency", "cpu_busy", "row_locks", "none"} {
		if _, ok := r.Degree(name); !ok {
			t.Errorf("candidate %q not reported", name)
		}
	}
	for _, g := range r.Groups {
		for _, m := range g.Modifiers {
			if m.Degree < 0 || m.Degree > 1 {
				t.Errorf("%s degree out of range: %v", m.Name, m.Degree)
			}
		}
		for k, v := range g.Statistics {
			if v < -1.001 || v > 1.001 {
				t.Errorf("%s = %v; a correlation must lie in [-1,1]", k, v)
			}
		}
	}
}

func TestEnumsUsableInMetrics(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	e, reg, _ := load(t)
	// innodb_flush_log_at_trx_commit is declared as an enum over {0,1,2}; the
	// durability classifier still has to be able to compare it.
	r := result(t, e, reg, "innodb.durability")
	if r.Unknown {
		t.Fatalf("innodb.durability: %s", r.Reason)
	}
	if degree(t, r, "fully_durable") != 1 {
		t.Errorf("flush_log_at_trx_commit=1 and sync_binlog=1 is fully durable, got %q", r.Label())
	}
}

func TestConfidenceFollowsSampleCount(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	e, reg, _ := load(t)
	// 60 mysqladmin samples.
	many := result(t, e, reg, "mysql.concurrency")
	// 4 SHOW ENGINE INNODB STATUS captures.
	few := result(t, e, reg, "innodb.purge_lag")
	if many.Confidence != 1 {
		t.Errorf("60 samples should give full confidence, got %v", many.Confidence)
	}
	if few.Confidence >= many.Confidence {
		t.Errorf("4 samples (%v) should be less confident than 60 (%v)", few.Confidence, many.Confidence)
	}
}

// Nothing in the packs may panic, and the run must be decisive: on a real
// collection almost everything should be either decided or explicitly
// inapplicable.
func TestEvaluateEverything(t *testing.T) {
	e, reg, _ := load(t)
	results := e.EvaluateAll()
	if len(results) != reg.Len() {
		t.Fatalf("evaluated %d of %d classifiers", len(results), reg.Len())
	}
	var decided, na, unknown int
	for _, r := range results {
		switch {
		case !r.Applicable:
			na++
		case r.Unknown:
			unknown++
			t.Logf("unknown: %s (%s)", r.Name, r.Reason)
		default:
			decided++
			if r.Label() == "" {
				t.Errorf("%s decided but produced no label", r.Name)
			}
		}
	}
	if decided < 100 {
		t.Errorf("only %d classifiers decided", decided)
	}
	if unknown > reg.Len()/10 {
		t.Errorf("%d of %d classifiers unknown; expected almost none on a complete collection", unknown, reg.Len())
	}
	// The stage #3 vector must omit, not zero, what was never established.
	vec := e.Vector(results)
	if len(vec) < 200 {
		t.Errorf("vector has %d entries, expected several hundred", len(vec))
	}
	for k, v := range vec {
		if math.IsNaN(v) || v < 0 || v > 1 {
			t.Errorf("vector entry %s = %v out of range", k, v)
		}
	}
	for _, r := range results {
		if r.Applicable {
			continue
		}
		for _, g := range r.Groups {
			for _, m := range g.Modifiers {
				if _, present := vec[r.Name+"."+m.Name]; present {
					t.Errorf("%s.%s is in the vector although the classifier does not apply", r.Name, m.Name)
				}
			}
		}
	}
}

// A composite's "none" must not be able to contradict its own findings. It was
// written out by hand as a negation of the evidence, which meant the evidence
// was enumerated twice and the two lists drifted -- producing
// "saturation.locking: none=1.00 severe=0.80", each modifier reading a
// different subset. A complement is defined from its siblings, so it cannot.
func TestComplementCannotContradictSiblings(t *testing.T) {
	e, reg, _ := load(t)
	var checked int
	for _, c := range reg.All() {
		for gi := range c.Groups {
			g := &c.Groups[gi]
			var comp string
			for _, m := range g.Modifiers {
				if m.Complement {
					comp = m.Name
				}
			}
			if comp == "" {
				continue
			}
			checked++
			r := e.Evaluate(c)
			if !r.Applicable || r.Unknown {
				continue
			}
			var compDeg, strongest float64
			var strongestName string
			for _, rg := range r.Groups {
				if rg.Name != g.Name {
					continue
				}
				for _, m := range rg.Modifiers {
					if m.Name == comp {
						compDeg = m.Degree
						continue
					}
					if m.Degree > strongest {
						strongest, strongestName = m.Degree, m.Name
					}
				}
			}
			if d := compDeg + strongest; d < 0.999 || d > 1.001 {
				t.Errorf("%s.%s: %s=%.2f and %s=%.2f should sum to 1",
					c.Name, g.Name, comp, compDeg, strongestName, strongest)
			}
			if compDeg > 0.5 && strongest > 0.5 {
				t.Errorf("%s.%s: %q and %q are both above 0.5 (%.2f, %.2f)",
					c.Name, g.Name, comp, strongestName, compDeg, strongest)
			}
		}
	}
	if checked < 20 {
		t.Errorf("only %d complements exercised", checked)
	}
}

// "{@x.band+}" is the membership of that band or any worse one. Negating a
// single band was the bug: at 95% CPU the "high" band is zero, so
// fnot({@cpu.usage.high}) was satisfied and a composite asserted that there
// was no CPU saturation.
func TestBandOrWorseReference(t *testing.T) {
	e, reg, _ := load(t)
	c, ok := reg.Get("cpu.usage")
	if !ok {
		t.Fatal("cpu.usage missing")
	}
	r := e.Evaluate(c)

	// Sum from the lowest band upwards is the whole covered range.
	all, ok := r.DegreeFrom("idle")
	if !ok {
		t.Fatal("no idle band")
	}
	if all < 0.99 {
		t.Errorf("summing every band gives %v, want about 1", all)
	}
	// Each step up is no larger than the one below it.
	prev := all
	for _, band := range []string{"low", "moderate", "high", "saturated"} {
		d, ok := r.DegreeFrom(band)
		if !ok {
			t.Fatalf("no %s band", band)
		}
		if d > prev+1e-9 {
			t.Errorf("%s+ = %v exceeds the band below it (%v); it should be monotonically weaker",
				band, d, prev)
		}
		prev = d
	}
	// The top band's "or worse" is just itself.
	top, _ := r.DegreeFrom("saturated")
	plain, _ := r.Degree("saturated")
	if top != plain {
		t.Errorf("saturated+ = %v but saturated = %v; the worst band has nothing beyond it", top, plain)
	}
	// It must not leak across groups: the peak bands are a different axis.
	if _, ok := r.DegreeFrom("peak_low"); !ok {
		t.Fatal("peak_low should resolve within its own group")
	}
	pk, _ := r.DegreeFrom("peak_low")
	lvl, _ := r.DegreeFrom("idle")
	if pk > 1.001 || lvl > 1.001 {
		t.Errorf("group-scoped sums leaked: peak %v, level %v", pk, lvl)
	}
}

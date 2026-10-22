package cluster_test

import (
	"math"
	"strings"
	"testing"

	"ash/internal/cluster"
	"ash/internal/store"
)

func vec(pairs map[string]float64) cluster.Vector {
	conf := map[string]float64{}
	for k := range pairs {
		if i := lastDot(k); i > 0 {
			conf[k[:i]] = 1
		}
	}
	return cluster.Vector{Degrees: pairs, Confidence: conf}
}

func lastDot(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '.' {
			return i
		}
	}
	return -1
}

func member(key string, weight float64, required bool, or ...string) cluster.Member {
	i := lastDot(key)
	return cluster.Member{Classifier: key[:i], Modifier: key[i+1:], Weight: weight, Required: required, Or: or}
}

func near(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("%s = %v, want %v", label, got, want)
	}
}

// The aggregates are the fuzzy core: each expresses a different idea of what
// "this cluster fits" means, so each has to be exactly what it claims.
func TestAggregates(t *testing.T) {
	v := vec(map[string]float64{"a.x": 0.8, "b.y": 0.4, "c.z": 1.0})
	members := []cluster.Member{member("a.x", 1, false), member("b.y", 1, false), member("c.z", 1, false)}

	cases := []struct {
		agg  cluster.Aggregate
		want float64
	}{
		{cluster.AggMin, 0.4},                       // the weakest member
		{cluster.AggWeightedMin, 0.4},               // same at weight 1
		{cluster.AggProduct, 0.8 * 0.4 * 1.0},       // every member dilutes
		{cluster.AggLukasiewicz, 0.8 + 0.4 + 1 - 2}, // 0.2
		{cluster.AggWeightedMean, (0.8 + 0.4 + 1) / 3},
	}
	for _, c := range cases {
		cl := &cluster.Cluster{Name: "k", Title: "K", Members: members, Aggregate: c.agg}
		near(t, string(c.agg), cl.Evaluate(v).Degree, c.want)
	}
}

// A low weight softens a member's veto without letting it vote on its own:
// that is the whole point of weighted_min.
func TestWeightSoftensVeto(t *testing.T) {
	v := vec(map[string]float64{"a.x": 1.0, "b.y": 0.0})
	strict := &cluster.Cluster{Name: "k", Title: "K", Members: []cluster.Member{
		member("a.x", 1, false), member("b.y", 1, false)}}
	near(t, "full weight vetoes", strict.Evaluate(v).Degree, 0)

	soft := &cluster.Cluster{Name: "k", Title: "K", Members: []cluster.Member{
		member("a.x", 1, false), member("b.y", 0.25, false)}}
	// 1 - 0.25*(1-0) = 0.75
	near(t, "quarter weight", soft.Evaluate(v).Degree, 0.75)
}

func TestRequiredMemberVetoes(t *testing.T) {
	cl := &cluster.Cluster{Name: "k", Title: "K", Members: []cluster.Member{
		member("a.x", 1, true), member("b.y", 0.5, false)}}

	// Below the default floor: the cluster is simply not this problem.
	m := cl.Evaluate(vec(map[string]float64{"a.x": 0.01, "b.y": 1}))
	if m.Degree != 0 || m.Vetoed == "" {
		t.Errorf("required member below its floor should veto with a reason, got %+v", m)
	}

	// An explicit floor is honoured.
	cl2 := &cluster.Cluster{Name: "k", Title: "K", Members: []cluster.Member{
		{Classifier: "a", Modifier: "x", Required: true, Min: 0.6}}}
	if d := cl2.Evaluate(vec(map[string]float64{"a.x": 0.5})).Degree; d != 0 {
		t.Errorf("0.5 should not clear a min of 0.6, got %v", d)
	}
	if d := cl2.Evaluate(vec(map[string]float64{"a.x": 0.7})).Degree; d != 0.7 {
		t.Errorf("0.7 should clear a min of 0.6, got %v", d)
	}
}

// The distinction the whole design rests on: a modifier that was never
// established is not a zero. A cluster hinging on an unanswered question must
// not claim a fit.
func TestUnevaluatedIsNotZero(t *testing.T) {
	cl := &cluster.Cluster{Name: "k", Title: "K", Members: []cluster.Member{
		member("a.x", 1, true), member("b.y", 1, false)}}

	// b.y absent: the cluster still scores on what it has, but says so.
	m := cl.Evaluate(vec(map[string]float64{"a.x": 0.9}))
	near(t, "degree from the evaluable member", m.Degree, 0.9)
	near(t, "support", m.Support, 0.5)
	if m.Confidence >= 1 {
		t.Errorf("confidence should be reduced when half the cluster is unevaluable, got %v", m.Confidence)
	}
	// And a zero would have given a different answer entirely.
	if z := cl.Evaluate(vec(map[string]float64{"a.x": 0.9, "b.y": 0})).Degree; z == m.Degree {
		t.Error("an absent member and a zero member must not score the same")
	}

	// A *required* member that could not be evaluated vetoes outright.
	m2 := cl.Evaluate(vec(map[string]float64{"b.y": 1}))
	if m2.Degree != 0 || m2.Confidence != 0 || m2.Vetoed == "" {
		t.Errorf("unevaluable required member should veto, got %+v", m2)
	}
}

func TestExcludesArgueAgainst(t *testing.T) {
	cl := &cluster.Cluster{
		Name: "k", Title: "K",
		Members:  []cluster.Member{member("a.x", 1, false)},
		Excludes: []cluster.Member{member("b.y", 1, false)},
	}
	near(t, "no exclusion present", cl.Evaluate(vec(map[string]float64{"a.x": 1, "b.y": 0})).Degree, 1)
	near(t, "fully excluded", cl.Evaluate(vec(map[string]float64{"a.x": 1, "b.y": 1})).Degree, 0)
	near(t, "partly excluded", cl.Evaluate(vec(map[string]float64{"a.x": 1, "b.y": 0.25})).Degree, 0.75)
	// An exclusion that was never evaluated cannot argue either way.
	near(t, "exclusion unevaluated", cl.Evaluate(vec(map[string]float64{"a.x": 1})).Degree, 1)
}

// Severity bands are alternatives. A cluster that only accepts "severe" would
// miss a moderate instance of the same problem, which is the wrong answer.
func TestModifierDisjunction(t *testing.T) {
	cl := &cluster.Cluster{Name: "k", Title: "K", Members: []cluster.Member{
		member("saturation.locking.severe", 1, true, "moderate")}}
	near(t, "severe", cl.Evaluate(vec(map[string]float64{"saturation.locking.severe": 0.9})).Degree, 0.9)
	near(t, "moderate only", cl.Evaluate(vec(map[string]float64{"saturation.locking.moderate": 0.8})).Degree, 0.8)
	// The strongest alternative wins.
	near(t, "both", cl.Evaluate(vec(map[string]float64{
		"saturation.locking.severe": 0.3, "saturation.locking.moderate": 0.9})).Degree, 0.9)
}

// Similarity compares only what both collections decided, and reports how much
// of the profile that comparison rests on.
func TestSimilarity(t *testing.T) {
	a := map[string]float64{"x.a": 1, "x.b": 0, "x.c": 0.5}
	if cos, cov := cluster.Similarity(a, a); math.Abs(cos-1) > 1e-9 || math.Abs(cov-1) > 1e-9 {
		t.Errorf("self-similarity = %v/%v, want 1/1", cos, cov)
	}
	// A key only one side decided is excluded from the cosine and counted
	// against coverage, rather than scored as a disagreement.
	b := map[string]float64{"x.a": 1, "x.b": 0, "x.c": 0.5, "y.d": 1}
	cos, cov := cluster.Similarity(a, b)
	if math.Abs(cos-1) > 1e-9 {
		t.Errorf("cosine over the shared keys = %v, want 1", cos)
	}
	if cov >= 1 {
		t.Errorf("coverage = %v, want less than 1 when one side knows more", cov)
	}
	// Two all-zero profiles have the same shape but carry no information.
	z := map[string]float64{"x.a": 0, "x.b": 0}
	if cos, _ := cluster.Similarity(z, z); cos != 0 {
		t.Errorf("all-zero profiles scored %v; that is not a match", cos)
	}
	// Nothing in common at all.
	if cos, cov := cluster.Similarity(a, map[string]float64{"q.z": 1}); cos != 0 || cov != 0 {
		t.Errorf("disjoint profiles = %v/%v, want 0/0", cos, cov)
	}
}

func registry(t *testing.T, clusters ...*cluster.Cluster) *cluster.Registry {
	t.Helper()
	reg := cluster.NewRegistry()
	for _, c := range clusters {
		if err := reg.Add(c); err != nil {
			t.Fatal(err)
		}
	}
	return reg
}

func runVec(ticket string, degrees map[string]float64, resolution string) *store.RunVector {
	conf := map[string]float64{}
	for k := range degrees {
		if i := lastDot(k); i > 0 {
			conf[k[:i]] = 1
		}
	}
	return &store.RunVector{Ticket: ticket, Degrees: degrees, Confidence: conf, Resolution: resolution}
}

// registry is used by the assignment and discovery tests below.

func TestAssign(t *testing.T) {
	reg := registry(t, &cluster.Cluster{Name: "c.x", Title: "X", Members: []cluster.Member{
		member("a.x", 1, true)}})
	got := cluster.Assign(reg, []*store.RunVector{
		runVec("T1", map[string]float64{"a.x": 0.9}, ""),
		runVec("T2", map[string]float64{"a.x": 0.1}, ""),
	}, 0.4)
	if len(got) != 2 {
		t.Fatalf("got %d assignments", len(got))
	}
	if len(got[0].Clusters) != 1 || got[0].Clusters[0].Cluster != "c.x" {
		t.Errorf("T1 should belong to c.x: %+v", got[0])
	}
	if len(got[1].Clusters) != 0 {
		t.Errorf("T2 is below the cut-off and should belong to nothing: %+v", got[1])
	}
}

// Discovery must refuse to guess from a sample too small to mean anything.
func TestDiscoverRefusesThinHistory(t *testing.T) {
	corpus := []*store.RunVector{
		runVec("T1", map[string]float64{"a.x": 1}, ""),
		runVec("T2", map[string]float64{"a.x": 1}, ""),
	}
	if _, err := cluster.Discover(corpus, cluster.DiscoverOptions{}); err == nil {
		t.Error("two runs is not a corpus; discovery should refuse rather than invent clusters")
	}
}

func TestDiscoverFindsTwoGroups(t *testing.T) {
	// Two obvious families: one with lock contention, one with IO saturation.
	var corpus []*store.RunVector
	for i := range 4 {
		corpus = append(corpus, runVec("lock-"+string(rune('a'+i)), map[string]float64{
			"saturation.locking.severe": 0.9, "saturation.storage.severe": 0,
			"mysql.concurrency.high": 0.8, "memory.thp.enabled": 1,
		}, ""))
	}
	for i := range 4 {
		corpus = append(corpus, runVec("io-"+string(rune('a'+i)), map[string]float64{
			"saturation.locking.severe": 0, "saturation.storage.severe": 0.9,
			"mysql.concurrency.high": 0.8, "memory.thp.enabled": 1,
		}, ""))
	}
	pack, err := cluster.Discover(corpus, cluster.DiscoverOptions{K: 2, MinRuns: 4})
	if err != nil {
		t.Fatal(err)
	}
	if len(pack.Clusters) != 2 {
		t.Fatalf("expected two groups, got %d", len(pack.Clusters))
	}
	// Each group's signature must be the modifier that distinguishes it, not
	// the ones every run shares.
	for _, c := range pack.Clusters {
		if len(c.Members) == 0 {
			t.Fatalf("%s has no signature", c.Name)
		}
		first := c.Members[0].Classifier + "." + c.Members[0].Modifier
		if first != "saturation.locking.severe" && first != "saturation.storage.severe" {
			t.Errorf("%s led with %q; expected the discriminating modifier", c.Name, first)
		}
		for _, m := range c.Members {
			if m.Classifier == "memory" && m.Modifier == "thp.enabled" {
				t.Errorf("%s included a modifier every run shares", c.Name)
			}
		}
		if c.Discovered == nil || c.Discovered.Runs < 2 || c.Discovered.Medoid == "" {
			t.Errorf("%s has no usable provenance: %+v", c.Name, c.Discovered)
		}
		if !c.Members[0].Required {
			t.Errorf("%s: the strongest discriminator should be required", c.Name)
		}
	}
}

func TestRegistryRejectsDuplicatesAndEmpties(t *testing.T) {
	reg := cluster.NewRegistry()
	c := &cluster.Cluster{Name: "c.x", Title: "X", Members: []cluster.Member{member("a.x", 1, false)}}
	if err := reg.Add(c); err != nil {
		t.Fatal(err)
	}
	if err := reg.Add(c); err == nil {
		t.Error("a duplicate cluster name must be rejected")
	}
	if err := reg.Add(&cluster.Cluster{Name: "c.y", Title: "Y"}); err == nil {
		t.Error("a cluster with no members must be rejected")
	}
	if err := reg.Add(&cluster.Cluster{Title: "Z", Members: c.Members}); err == nil {
		t.Error("a cluster with no name must be rejected")
	}
}

func TestLoadPackRejectsUnknownFields(t *testing.T) {
	reg := cluster.NewRegistry()
	err := reg.LoadPack("t.json", []byte(`{"pack":"t","clusters":[{"name":"c.x","title":"X",
		"members":[{"classifier":"a","modifier":"x"}],"nosuchfield":1}]}`))
	if err == nil {
		t.Error("an unknown field is a typo and must fail the load, not be ignored")
	}
}

func TestKeys(t *testing.T) {
	reg := registry(t, &cluster.Cluster{Name: "c.x", Title: "X",
		Members:  []cluster.Member{member("a.x", 1, false, "y", "z")},
		Excludes: []cluster.Member{member("b.q", 1, false)},
	})
	keys := reg.Keys()
	want := map[string]bool{"a.x": true, "a.y": true, "a.z": true, "b.q": true}
	if len(keys) != len(want) {
		t.Fatalf("keys = %v, want %v", keys, want)
	}
	for _, k := range keys {
		if !want[k] {
			t.Errorf("unexpected key %q", k)
		}
	}
}

// Itemsets let a run belong to more than one shape. Three tickets show lock
// contention, three storage saturation, and two show both; k-medoids has to
// put those two somewhere, itemsets put them in both groups.
func TestDiscoverItemsetsOverlap(t *testing.T) {
	var corpus []*store.RunVector
	add := func(name string, lock, io bool) {
		d := map[string]float64{
			"saturation.locking.severe": 0, "innodb.row_lock_waits.high": 0,
			"saturation.storage.severe": 0, "io.latency.high": 0,
			"mysql.concurrency.high": 0.8, "memory.thp.enabled": 1,
		}
		if lock {
			d["saturation.locking.severe"], d["innodb.row_lock_waits.high"] = 0.9, 0.8
		}
		if io {
			d["saturation.storage.severe"], d["io.latency.high"] = 0.9, 0.7
		}
		corpus = append(corpus, runVec(name, d, ""))
	}
	for i := range 3 {
		add("lock-"+string(rune('a'+i)), true, false)
		add("io-"+string(rune('a'+i)), false, true)
	}
	add("both-a", true, true)
	add("both-b", true, true)

	pack, err := cluster.Discover(corpus, cluster.DiscoverOptions{Method: cluster.MethodItemsets, K: 2, MinRuns: 4})
	if err != nil {
		t.Fatal(err)
	}
	if len(pack.Clusters) != 2 {
		t.Fatalf("expected two itemsets, got %d", len(pack.Clusters))
	}
	for _, c := range pack.Clusters {
		if len(c.Members) != 2 {
			t.Fatalf("%s: expected a two-member signature, got %+v", c.Name, c.Members)
		}
		if !c.Members[0].Required {
			t.Errorf("%s: the defining member should be required", c.Name)
		}
		cls := map[string]bool{}
		for _, m := range c.Members {
			cls[m.Classifier] = true
			if m.Classifier == "memory" || m.Classifier == "mysql.concurrency" {
				t.Errorf("%s included %s.%s, which every run shares", c.Name, m.Classifier, m.Modifier)
			}
		}
		if !(cls["saturation.locking"] && cls["innodb.row_lock_waits"]) &&
			!(cls["saturation.storage"] && cls["io.latency"]) {
			t.Errorf("%s mixed the two shapes: %+v", c.Name, c.Members)
		}
		if c.Discovered == nil || c.Discovered.Runs != 5 {
			t.Fatalf("%s: expected 5 runs in provenance, got %+v", c.Name, c.Discovered)
		}
		if !strings.Contains(strings.Join(c.Discovered.Tickets, ","), "both-a") {
			t.Errorf("%s: the overlapping ticket should belong to it: %v", c.Name, c.Discovered.Tickets)
		}
	}
}

func TestDiscoverUnknownMethod(t *testing.T) {
	corpus := []*store.RunVector{runVec("T1", map[string]float64{"a.x": 1}, "")}
	if _, err := cluster.Discover(corpus, cluster.DiscoverOptions{Method: "dbscan"}); err == nil {
		t.Error("an unknown method should be an error, not a silent fallback")
	}
}

// One ticket just under the presence line must not strike a member or drop
// out of its group. lock-e shows the lock shape at 0.45 where the others are
// at 0.9: under "one member" the tolerance keeps that member in the
// signature; under "both members" fuzzy membership admits the run anyway.
func TestDiscoverItemsetsBorderline(t *testing.T) {
	for _, tc := range []struct {
		name      string
		borderAll bool
	}{{"one member", false}, {"both members", true}} {
		t.Run(tc.name, func(t *testing.T) {
			var corpus []*store.RunVector
			for i := range 5 {
				lockSev, lockWait := 0.9, 0.8
				if i == 4 {
					lockSev = 0.45
					if tc.borderAll {
						lockWait = 0.45
					}
				}
				corpus = append(corpus, runVec("lock-"+string(rune('a'+i)), map[string]float64{
					"saturation.locking.severe": lockSev, "innodb.row_lock_waits.high": lockWait,
					"saturation.storage.severe": 0, "io.latency.high": 0,
				}, ""))
				corpus = append(corpus, runVec("io-"+string(rune('a'+i)), map[string]float64{
					"saturation.locking.severe": 0, "innodb.row_lock_waits.high": 0,
					"saturation.storage.severe": 0.9, "io.latency.high": 0.7,
				}, ""))
			}
			pack, err := cluster.Discover(corpus, cluster.DiscoverOptions{Method: cluster.MethodItemsets, K: 2, MinRuns: 4})
			if err != nil {
				t.Fatal(err)
			}
			var lock *cluster.Cluster
			for _, c := range pack.Clusters {
				for _, m := range c.Members {
					if m.Classifier == "saturation.locking" {
						lock = c
					}
				}
			}
			if lock == nil {
				t.Fatalf("no cluster kept saturation.locking: %+v", pack.Clusters)
			}
			if len(lock.Members) != 2 {
				t.Errorf("the borderline run should not cost the signature a member: %+v", lock.Members)
			}
			if lock.Discovered.Runs != 5 || !strings.Contains(strings.Join(lock.Discovered.Tickets, ","), "lock-e") {
				t.Errorf("lock-e should belong to the lock group: %+v", lock.Discovered)
			}
		})
	}
}

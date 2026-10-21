package cluster_test

import (
	"strings"
	"testing"

	"ash/internal/cluster"
)

// Under the hard gate a required member just above its floor lets a tolerant
// cluster score almost fully; the soft gate ramps it in instead, and leaves a
// clearly present member alone.
func TestSoftGate(t *testing.T) {
	newCluster := func() *cluster.Cluster {
		return &cluster.Cluster{Name: "k", Title: "K", Aggregate: cluster.AggWeightedMean,
			Members: []cluster.Member{member("a.x", 0.2, true), member("b.y", 1, false), member("c.z", 1, false)}}
	}
	weak := vec(map[string]float64{"a.x": 0.06, "b.y": 1, "c.z": 1})
	strong := vec(map[string]float64{"a.x": 0.8, "b.y": 1, "c.z": 1})

	hard := cluster.NewRegistry()
	hc := newCluster()
	if err := hard.Add(hc); err != nil {
		t.Fatal(err)
	}
	if d := hc.Evaluate(weak).Degree; d < 0.9 {
		t.Fatalf("hard gate: a barely present required member gave %v; the test assumes the step", d)
	}

	soft := cluster.NewRegistry()
	soft.SetGate(cluster.GateSoft)
	sc := newCluster()
	if err := soft.Add(sc); err != nil {
		t.Fatal(err)
	}
	// (0.06 - 0.05) / (0.5 - 0.05) of the hard score.
	near(t, "soft, weak", sc.Evaluate(weak).Degree, hc.Evaluate(weak).Degree*(0.01/0.45))
	near(t, "soft, strong", sc.Evaluate(strong).Degree, hc.Evaluate(strong).Degree)
	if m := sc.Evaluate(vec(map[string]float64{"a.x": 0.01, "b.y": 1, "c.z": 1})); m.Vetoed == "" {
		t.Error("soft gate: below the floor must still veto")
	}
	if _, err := cluster.ParseGate("lenient"); err == nil {
		t.Error("an unknown gate must be refused")
	}
}

func TestOverlaps(t *testing.T) {
	reg := cluster.NewRegistry()
	for _, c := range []*cluster.Cluster{
		{Name: "general", Title: "G", Members: []cluster.Member{member("a.x", 1, true, "y"), member("b.y", 1, false)}},
		{Name: "specific", Title: "S", Members: []cluster.Member{member("a.x", 1, true), member("b.y", 1, false), member("c.z", 1, false)}},
		{Name: "step", Title: "T", Aggregate: cluster.AggWeightedMean,
			Members: []cluster.Member{member("d.x", 0.1, true), member("e.y", 1, false), member("f.z", 1, false)}},
	} {
		if err := reg.Add(c); err != nil {
			t.Fatal(err)
		}
	}
	notes := strings.Join(cluster.Overlaps(reg), "\n")
	if !strings.Contains(notes, "specific repeats every member of general") {
		t.Errorf("nesting not reported:\n%s", notes)
	}
	if strings.Contains(notes, "general repeats every member of specific") {
		t.Errorf("nesting reported backwards:\n%s", notes)
	}
	if !strings.Contains(notes, "step steps from 0") {
		t.Errorf("cliff not reported:\n%s", notes)
	}
	if strings.Contains(notes, "general steps") || strings.Contains(notes, "specific steps") {
		t.Errorf("a full-weight weighted_min member has no cliff:\n%s", notes)
	}
}

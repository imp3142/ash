package eval_test

import (
	"math"
	"testing"

	"ash/internal/cluster"
	"ash/internal/eval"
	"ash/internal/selection"
	"ash/internal/store"
)

func registry(t *testing.T) *cluster.Registry {
	t.Helper()
	reg := cluster.NewRegistry()
	for _, c := range []*cluster.Cluster{
		{Name: "cluster.io", Title: "IO", Members: []cluster.Member{{Classifier: "io", Modifier: "high", Required: true}}},
		{Name: "cluster.cpu", Title: "CPU", Members: []cluster.Member{{Classifier: "cpu", Modifier: "high", Required: true}}},
	} {
		if err := reg.Add(c); err != nil {
			t.Fatal(err)
		}
	}
	return reg
}

func run(id int64, ticket string, deg map[string]float64) *store.RunVector {
	conf := map[string]float64{}
	for k := range deg {
		conf[k[:len(k)-len(".high")]] = 1
	}
	return &store.RunVector{RunID: id, Ticket: ticket, Dir: ticket, Degrees: deg, Confidence: conf,
		Resolution: "fixed"}
}

func TestRun(t *testing.T) {
	reg := registry(t)
	corpus := []*store.RunVector{
		run(1, "T1", map[string]float64{"io.high": 0.9, "cpu.high": 0.8}),
		run(2, "T2", map[string]float64{"io.high": 0.85, "cpu.high": 0.8}),
		run(3, "T3", map[string]float64{"io.high": 0.1, "cpu.high": 0.1}),
	}
	labels := &eval.Labels{Tickets: []eval.Label{
		{Ticket: "T1", Expect: []string{"cluster.io"}, Reject: []string{"cluster.cpu"}, Precedents: []string{"T2"}},
		{Ticket: "T3", Expect: []string{"cluster.io"}},
		{Ticket: "T9", Expect: []string{"cluster.io"}},
	}}
	if p := labels.Check(reg); len(p) > 0 {
		t.Fatal(p)
	}
	rep := eval.Run(reg, labels, corpus, selection.Options{})

	if rep.TP != 1 || rep.FN != 1 || rep.FP != 1 || rep.TN != 0 {
		t.Errorf("totals tp=%d fn=%d fp=%d tn=%d, want 1 1 1 0", rep.TP, rep.FN, rep.FP, rep.TN)
	}
	if !rep.Tickets[2].Missing {
		t.Error("a label for a ticket with no stored run must be reported missing")
	}
	t1 := rep.Tickets[0]
	for _, s := range t1.Selected {
		if s == "T1" {
			t.Fatal("a ticket was proposed as its own precedent")
		}
	}
	if t1.Rank != 1 || rep.HitAt1 != 1 {
		t.Errorf("T2 should be T1's first precedent; rank %d, selected %v", t1.Rank, t1.Selected)
	}
	var io eval.ClusterResult
	for _, c := range rep.Clusters {
		if c.Cluster == "cluster.io" {
			io = c
		}
	}
	if io.TP != 1 || io.FN != 1 || math.Abs(io.MinPositive-0.1) > 1e-9 {
		t.Errorf("cluster.io = %+v", io)
	}
}

func TestCheck(t *testing.T) {
	labels := &eval.Labels{Tickets: []eval.Label{
		{Ticket: "T1", Expect: []string{"cluster.io", "cluster.nope"}, Reject: []string{"cluster.io"}},
		{Ticket: "T1"},
	}}
	if p := labels.Check(registry(t)); len(p) != 3 {
		t.Errorf("want unknown cluster, contradiction and duplicate; got %v", p)
	}
}

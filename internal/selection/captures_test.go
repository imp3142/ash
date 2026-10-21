package selection_test

import (
	"testing"

	"ash/internal/selection"
	"ash/internal/store"
)

// A ticket stored with two captures is one precedent whose profile is the
// union of its captures' profiles, taken per cluster -- not a union of their
// classifier degrees, which would assemble a cluster neither capture showed.
func TestTicketWithSeveralCaptures(t *testing.T) {
	cpu := newCluster("cluster.cpu", "cpu.usage.high")
	io := newCluster("cluster.io", "io.latency.poor")
	both := newCluster("cluster.cpu_and_io", "cpu.usage.high", "io.latency.poor")
	reg := registry(t, cpu, io, both)

	node1 := runVec("CS1", map[string]float64{"cpu.usage.high": 1, "io.latency.poor": 0}, "")
	node1.RunID, node1.Dir = 2, "/x/CS1_node1.tar.gz"
	node2 := runVec("CS1", map[string]float64{"cpu.usage.high": 0, "io.latency.poor": 1}, "")
	node2.RunID, node2.Dir = 1, "/x/CS1_node2.tar.gz"
	other := runVec("CS2", map[string]float64{"cpu.usage.high": 1, "io.latency.poor": 1}, "")
	other.RunID = 3

	// The new problem shows both shapes on one host.
	in := input(reg, map[string]float64{"cpu.usage.high": 1, "io.latency.poor": 1})
	sel := selection.Select(reg, in, []*store.RunVector{node1, node2, other}, selection.Options{})

	if sel.Corpus.Tickets != 2 || sel.Corpus.Runs != 3 {
		t.Fatalf("corpus = %+v, want 2 tickets over 3 runs", sel.Corpus)
	}
	var cs1 *selection.Candidate
	for _, c := range append(append([]selection.Candidate{}, sel.Selected...), sel.Rejected...) {
		if c.Ticket == "CS1" {
			c := c
			cs1 = &c
		}
	}
	if cs1 == nil {
		t.Fatal("CS1 was not weighed")
	}
	if cs1.Captures != 2 || len(cs1.RunIDs) != 2 {
		t.Errorf("CS1: captures %d, run ids %v", cs1.Captures, cs1.RunIDs)
	}
	from := map[string]string{}
	for _, sc := range cs1.Shared {
		from[sc.Cluster] = sc.StoredFrom
	}
	if from["cluster.cpu"] != "CS1_node1.tar.gz" || from["cluster.io"] != "CS1_node2.tar.gz" {
		t.Errorf("shared clusters' captures = %v", from)
	}
	if _, ok := from["cluster.cpu_and_io"]; ok {
		t.Error("CS1 was credited with cluster.cpu_and_io, which neither of its captures showed")
	}
}

// A new problem never matches its own ticket.
func TestOwnTicketIsExcluded(t *testing.T) {
	cpu := newCluster("cluster.cpu", "cpu.usage.high")
	reg := registry(t, cpu)
	in := input(reg, map[string]float64{"cpu.usage.high": 1})
	in.Exclude = "CS1"
	sel := selection.Select(reg, in, []*store.RunVector{
		runVec("CS1", map[string]float64{"cpu.usage.high": 1}, ""),
		runVec("CS2", map[string]float64{"cpu.usage.high": 1}, ""),
	}, selection.Options{})
	for _, c := range append(sel.Selected, sel.Rejected...) {
		if c.Ticket == "CS1" {
			t.Fatal("the new problem's own ticket was weighed as a precedent")
		}
	}
	if sel.Corpus.Tickets != 1 {
		t.Errorf("corpus counts %d tickets, want 1", sel.Corpus.Tickets)
	}
}

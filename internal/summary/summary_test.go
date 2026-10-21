package summary_test

import (
	"strings"
	"testing"

	"ash/internal/action"
	"ash/internal/cluster"
	"ash/internal/summary"
)

func TestAreasGroupAndRank(t *testing.T) {
	ms := []cluster.Membership{
		{Cluster: "cluster.slow", Title: "Slow device", Tags: []string{"io", "latency"}, Degree: 0.5},
		{Cluster: "cluster.lag", Title: "Replica lag", Tags: []string{"replication"}, Degree: 0.8},
		{Cluster: "cluster.thrash", Title: "Page cache thrash", Tags: []string{"memory", "io"}, Degree: 0.6},
		{Cluster: "cluster.pegged", Title: "Device pegged", Tags: []string{"io"}, Degree: 0.45},
		{Cluster: "cluster.reads", Title: "Reads drive pile-up", Tags: []string{"innodb", "io"}, Degree: 0.42},
		{Cluster: "cluster.weak", Title: "Below the line", Tags: []string{"cpu"}, Degree: 0.2},
		{Cluster: "cluster.fact", Title: "Unsafe durability", Tags: []string{"config"}, Context: true, Degree: 0.7},
		{Cluster: "cluster.cold", Title: "Cold buffer pool", Tags: []string{"innodb", "non_finding"}, Degree: 0.9},
	}
	acts := []*action.Result{
		{Name: "a.low", Title: "Low one", Severity: "low", Fired: true},
		{Name: "a.high", Title: "High one", Severity: "high", Fired: true},
		{Name: "a.crit", Title: "Critical one", Severity: "critical", Fired: true},
		{Name: "a.unfired", Title: "Not fired", Severity: "critical"},
	}
	s := summary.Build(summary.Input{Memberships: ms, Cutoff: 0.4, Actions: acts, Caveats: []string{"short window"}})

	var areas []string
	for _, p := range s.Problems {
		areas = append(areas, p.Area+"="+p.Cluster)
	}
	want := "Replication=cluster.lag Memory=cluster.thrash Storage=cluster.slow"
	if got := strings.Join(areas, " "); got != want {
		t.Errorf("problems = %s, want %s", got, want)
	}
	if also := s.Problems[2].Also; len(also) != 2 || also[0].Cluster != "cluster.pegged" || also[1].Cluster != "cluster.reads" {
		t.Errorf("storage also = %+v; a weak tag must not pull an io cluster into its own area", also)
	}
	if len(s.Risks) != 1 || len(s.Notes) != 1 {
		t.Errorf("risks %v, notes %v; standing facts and non-findings are kept apart", s.Risks, s.Notes)
	}
	if len(s.Urgent) != 2 || s.Urgent[0].Name != "a.crit" {
		t.Errorf("urgent = %+v; want the fired critical then high", s.Urgent)
	}
	text := s.Text()
	for _, w := range []string{"1. Replication: Replica lag (80%)", "Risks: Unsafe durability", "Do first: Critical one [critical]", "Limit: short window"} {
		if !strings.Contains(text, w) {
			t.Errorf("text lacks %q:\n%s", w, text)
		}
	}
}

func TestSummaryIsShort(t *testing.T) {
	var ms []cluster.Membership
	for _, tag := range []string{"replication", "io", "memory", "cpu", "locking", "net", "galera"} {
		ms = append(ms, cluster.Membership{Cluster: "cluster." + tag, Title: tag, Tags: []string{tag}, Degree: 0.9})
	}
	s := summary.Build(summary.Input{Memberships: ms})
	if len(s.Problems) != summary.MaxProblems || s.More != 2 {
		t.Errorf("%d problems, %d more; want %d and 2", len(s.Problems), s.More, summary.MaxProblems)
	}
	if got := summary.Build(summary.Input{}).Text(); !strings.Contains(got, "No problem stands out") {
		t.Errorf("empty summary = %q", got)
	}
}

package explain_test

import (
	"math"
	"strings"
	"testing"

	"ash/internal/classify"
	"ash/internal/cluster"
	"ash/internal/explain"
)

// The explanation reproduces the cluster arithmetic: each member's term, the
// member that set a weighted-min score, and the exclude's factor.
func TestExplanationNamesTheMemberThatSetTheScore(t *testing.T) {
	c := &cluster.Cluster{Name: "cluster.t", Title: "t",
		Members: []cluster.Member{
			{Classifier: "a", Modifier: "high", Required: true},
			{Classifier: "b", Modifier: "deep", Or: []string{"very_deep"}, Weight: 0.6},
			{Classifier: "c", Modifier: "on", Weight: 0.5},
		},
		Excludes: []cluster.Member{{Classifier: "d", Modifier: "invisible", Weight: 0.8}},
	}
	m := cluster.Membership{Cluster: "cluster.t", Degree: 0.73,
		Members: []cluster.MemberScore{
			{Key: "a.high", Degree: 1, Supported: true},
			{Key: "b.deep|b.very_deep", Degree: 0.55, Supported: true},
			{Key: "c.on", Supported: false}, // not decided: no term, no veto
		},
		Excluded: []cluster.MemberScore{{Key: "d.invisible", Degree: 0.25, Supported: true}},
	}
	x := explain.Explain(m, c, func(cls string) *classify.Evidence {
		return &classify.Evidence{Classifier: cls, Applicable: true}
	})
	if len(x.Members) != 4 {
		t.Fatalf("members = %d, want 4", len(x.Members))
	}
	a, b, cc, d := x.Members[0], x.Members[1], x.Members[2], x.Members[3]
	if a.Role != "required" || a.Min != 0.05 || a.Binding {
		t.Errorf("a = %+v", a)
	}
	if b.Term == nil || math.Abs(*b.Term-0.73) > 1e-9 || !b.Binding {
		t.Errorf("b should cap the score at 0.73 and set it: %+v", b)
	}
	if cc.Degree != nil || cc.Term != nil || cc.Binding {
		t.Errorf("an undecided member has no degree: %+v", cc)
	}
	if d.Role != "against" || d.Term == nil || math.Abs(*d.Term-0.8) > 1e-9 {
		t.Errorf("exclude factor = %+v, want 1 - 0.8*0.25", d)
	}
	text := x.Text()
	for _, want := range []string{"b is deep | very_deep", "this set the score", "not decided for this capture", "scales the score by 0.80"} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
}

// A figure in a summary is read by a person: a feature is named in words and
// its value in its unit, never as a dotted name and a bare number.
func TestFiguresAreReadable(t *testing.T) {
	for _, c := range []struct {
		in   classify.EvidenceInput
		want string
	}{
		{classify.EvidenceInput{Feature: "mysql.replica.drain_eta_s", Unit: "s", Value: 604800}, "replica drain eta 7.0 days"},
		{classify.EvidenceInput{Feature: "os.disk.busiest_queue_depth", Instance: "sda", Accessor: "max", Unit: "requests", Value: 2.85},
			"disk busiest queue depth on sda (peak) 2.85 requests"},
		{classify.EvidenceInput{Feature: "mysql.status.Created_tmp_disk_tables", Accessor: "delta", Unit: "tables", Value: 122},
			"Created_tmp_disk_tables in the window 122 tables"},
		{classify.EvidenceInput{Feature: "os.mem.free_bytes", Unit: "bytes", Value: 3 << 30}, "memory free 3.0 GiB"},
		{classify.EvidenceInput{Ref: "some.unknown", Value: 0.5}, "some.unknown 0.5"},
	} {
		if got := explain.InputLabel(c.in) + " " + explain.Quantity(c.in.Value, c.in.Unit); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
}

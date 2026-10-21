package brief

import (
	"strings"
	"testing"

	"ash/internal/classify"
	"ash/internal/cluster"
)

func catalogue(t *testing.T) Names {
	t.Helper()
	cls := classify.NewRegistry()
	if err := cls.LoadPack("t.json", []byte(`{"pack": "t", "classifiers": [
		{"name": "io.write_latency", "title": "Write Latency", "doc": "Worst-device write latency. More detail.",
		 "unit": "ms", "metric": "{os.disk.w_await}",
		 "groups": [{"name": "level", "modifiers": [{"name": "poor", "up": [6, 8]}, {"name": "severe", "up": [12, 25]}]}]},
		{"name": "net.accept_queue", "title": "Accept Queue", "metric": "{net.x}",
		 "groups": [{"name": "level", "modifiers": [{"name": "clean", "down": [1, 2]}]}]}
	]}`)); err != nil {
		t.Fatal(err)
	}
	reg := cluster.NewRegistry()
	for _, c := range []*cluster.Cluster{
		{Name: "cluster.slow_writes", Title: "Slow writes", Doc: "Writes are slow.",
			Members: []cluster.Member{{Classifier: "io.write_latency", Modifier: "severe"}}},
		{Name: "cluster.other", Title: "Other", Members: []cluster.Member{{Classifier: "net.accept_queue", Modifier: "clean"}}},
	} {
		if err := reg.Add(c); err != nil {
			t.Fatal(err)
		}
	}
	return Names{Clusters: reg, Classifiers: cls, Feature: func(n string) bool { return strings.HasPrefix(n, "os.") }}
}

func TestCheck(t *testing.T) {
	n := catalogue(t)
	seen := "cluster.slow_writes ... io.write_latency"
	reply := "The data fits cluster.slow_writes, with io.write_latency.severe|poor. " +
		"cluster.made_up also holds, io.write_latency.awful too, and net.accept_queue.clean. " +
		"os.disk.w_await is a feature, innodb_flush_log_at_trx_commit a variable."
	got := map[string]string{}
	for _, p := range Check(reply, n, seen) {
		got[p.Name] = p.Kind
	}
	want := map[string]string{
		"cluster.made_up":        "invented",
		"io.write_latency.awful": "invented",
		"net.accept_queue.clean": "undefined",
	}
	if len(got) != len(want) {
		t.Errorf("problems = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
	if p := Check("Nothing named here. Done.", n, ""); len(p) != 0 {
		t.Errorf("plain prose flagged: %v", p)
	}
}

// The glossary defines what the brief names without explaining, in the
// units it is judged in, and leaves out what the brief already explains.
func TestGlossary(t *testing.T) {
	n := catalogue(t)
	b := &Brief{
		Symptoms:   []Finding{{Cluster: "cluster.slow_writes", Title: "Slow writes", Doc: "Writes are slow."}},
		NearMiss:   []Finding{{Cluster: "cluster.other", Title: "Other"}},
		Precedents: []Precedent{{Ticket: "T1", Agreements: []string{"net.accept_queue.clean"}, Differences: []string{"io.write_latency.poor|severe"}}},
	}
	terms := glossary(b, n.Clusters, n.Classifiers)
	var w strings.Builder
	writeGlossary(&w, terms)
	out := w.String()
	for _, s := range []string{"cluster.other", "net.accept_queue", "clean: falls 1 → 2",
		"io.write_latency", "severe: rises 12 → 25", "poor: rises 6 → 8", "Measured in ms"} {
		if !strings.Contains(out, s) {
			t.Errorf("glossary lacks %q:\n%s", s, out)
		}
	}
	if strings.Contains(out, "**cluster.slow_writes**") {
		t.Errorf("a symptom explained above is repeated in the glossary:\n%s", out)
	}
	if strings.Contains(out, "More detail") {
		t.Errorf("the glossary keeps a doc to its first sentence:\n%s", out)
	}
}

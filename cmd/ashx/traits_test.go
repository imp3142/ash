package main

import (
	"reflect"
	"testing"
)

// Traits are read off stored verdicts: a degree of 0.5 or more, or, for the
// ones that only apply to such servers, any verdict at all.
func TestTraitsOf(t *testing.T) {
	got := traitsOf([]map[string]float64{
		{
			"mysql.version_family.percona_xtradb_cluster": 1,
			"saturation.dominant.storage":                 0.8,
			"saturation.dominant.cpu":                     0.3, // below the threshold
			"io.read_latency.poor":                        0.6,
			"innodb.observed_io_latency.good":             1, // fast, but slow wins
			"replication.gtid.on":                         1, // any server: not a replica
		},
		{
			"replication.thread_health.healthy": 1, // a second capture, a replica
			"saturation.headline.healthy":       0.5,
		},
	})
	want := []string{"pxc", "replica", "io_bound", "slow_storage"} // healthy loses to the bound
	if !reflect.DeepEqual(got, want) {
		t.Errorf("traits %v, want %v", got, want)
	}
	if got := traitsOf([]map[string]float64{{"saturation.dominant.none_saturated": 1}}); !reflect.DeepEqual(got, []string{"not_saturated"}) {
		t.Errorf("traits %v", got)
	}
	keys := map[string]bool{}
	for _, tr := range traits {
		if keys[tr.Key] || tr.Label == "" || tr.Group == "" || tr.Doc == "" {
			t.Errorf("trait %q is a duplicate or lacks a label, group or doc", tr.Key)
		}
		keys[tr.Key] = true
	}
}

// Every verdict a trait reads must exist in the classifier packs, or the
// trait would quietly never hold.
func TestTraitsNameRealVerdicts(t *testing.T) {
	o := options{classifiers: "../../classifiers"}
	reg, err := loadClassifiers(&o)
	if err != nil {
		t.Fatal(err)
	}
	mods := map[string]bool{}
	for _, c := range reg.All() {
		for _, g := range c.Groups {
			for _, m := range g.Modifiers {
				mods[c.Name+"."+m.Name] = true
			}
		}
	}
	for _, tr := range traits {
		for _, k := range tr.any {
			if !mods[k] {
				t.Errorf("trait %s reads %s, which no classifier has", tr.Key, k)
			}
		}
		for _, p := range tr.prefix {
			found := false
			for k := range mods {
				if len(k) > len(p) && k[:len(p)] == p {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("trait %s reads verdicts of %s*, which no classifier has", tr.Key, p)
			}
		}
	}
}

// Across attachments, what one saw go wrong outweighs what another saw as
// fine: a bound beats "not saturated" and "healthy", an incident beats
// "healthy", and thin data needs every attachment thin.
func TestTraitsAcrossAttachments(t *testing.T) {
	got := traitsOf([]map[string]float64{
		{"saturation.dominant.storage": 1, "saturation.headline.resource_saturation": 1, "saturation.headline.insufficient_evidence": 0},
		{"saturation.dominant.none_saturated": 1, "saturation.headline.healthy": 1},
		{"saturation.headline.incident_evidence": 1, "saturation.headline.insufficient_evidence": 1},
	})
	if want := []string{"io_bound", "incident"}; !reflect.DeepEqual(got, want) {
		t.Errorf("traits %v, want %v", got, want)
	}
	got = traitsOf([]map[string]float64{{"saturation.headline.insufficient_evidence": 1}, {"saturation.headline.insufficient_evidence": 0.9}})
	if !reflect.DeepEqual(got, []string{"thin_data"}) {
		t.Errorf("all thin: %v", got)
	}
}

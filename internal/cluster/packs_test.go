package cluster_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"ash/internal/action"
	"ash/internal/classify"
	"ash/internal/cluster"
	"ash/internal/derive"
	"ash/internal/extract"
	"ash/internal/feature"
	"ash/internal/testfixture"
)

// The curated cluster pack, checked against the real classifier registry and
// the reference collection.

func loadAll(t *testing.T) (*cluster.Registry, *classify.Registry, cluster.Vector) {
	c, cl, v, _ := loadAllWithResults(t)
	return c, cl, v
}

func loadAllWithResults(t *testing.T) (*cluster.Registry, *classify.Registry, cluster.Vector, map[string]*classify.Result) {
	t.Helper()
	root := filepath.Join("..", "..")
	feats := feature.NewRegistry()
	loadDir(t, filepath.Join(root, "features"), feats.LoadPack)
	cls := classify.NewRegistry()
	loadDir(t, filepath.Join(root, "classifiers"), cls.LoadPack)
	clusters := cluster.NewRegistry()
	loadDir(t, filepath.Join(root, "clusters"), clusters.LoadPack)

	v := cluster.Vector{Degrees: map[string]float64{}, Confidence: map[string]float64{}}
	results := map[string]*classify.Result{}
	dir, _ := testfixture.Dir(root)
	if _, err := os.Stat(dir); err == nil {
		c, err := extract.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		eng := extract.NewEngine(c, feats)
		res := derive.Install(eng)
		ce := classify.NewEngine(res, cls)
		for _, r := range ce.EvaluateAll() {
			results[r.Name] = r
			if !r.Applicable || r.Unknown {
				continue
			}
			v.Confidence[r.Name] = r.Confidence
			for _, g := range r.Groups {
				if g.Unknown {
					continue
				}
				for _, m := range g.Modifiers {
					v.Degrees[r.Name+"."+m.Name] = m.Degree
				}
			}
		}
	}
	return clusters, cls, v, results
}

func loadDir(t *testing.T, dir string, add func(string, []byte) error) {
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

func TestCuratedPackValidates(t *testing.T) {
	clusters, cls, _ := loadAll(t)
	if p := cluster.Validate(clusters, cls); len(p) > 0 {
		t.Errorf("validation problems:\n%v", p)
	}
	if clusters.Len() < 20 {
		t.Errorf("only %d clusters declared; the pack looks truncated", clusters.Len())
	}
	// Every cluster needs at least one required member, or it will drift
	// towards matching everything.
	for _, c := range clusters.All() {
		required := 0
		for i := range c.Members {
			if c.Members[i].Required {
				required++
			}
		}
		if required == 0 {
			t.Errorf("%s has no required member", c.Name)
		}
		if len(c.Members) < 2 && c.Name != "" {
			t.Errorf("%s has %d member(s); a single-member cluster is just a classifier",
				c.Name, len(c.Members))
		}
	}
}

// Every modifier the clusters name has to be reachable: either the reference
// collection decided it, or the classifier that owns it reported itself as not
// applicable or undecidable, with a reason. A key that is missing for neither
// reason is a mistake in the pack that would fail silently at match time.
func TestClusterKeysAreReachable(t *testing.T) {
	clusters, _, v, results := loadAllWithResults(t)
	if len(v.Degrees) == 0 {
		t.Skip("reference collection notek/ not present")
	}
	for _, k := range clusters.Keys() {
		if _, ok := v.Degrees[k]; ok {
			continue
		}
		i := lastDot(k)
		if i < 0 {
			t.Errorf("%q is not a classifier.modifier key", k)
			continue
		}
		r, ok := results[k[:i]]
		if !ok {
			t.Errorf("%s names classifier %q, which does not exist", k, k[:i])
			continue
		}
		switch {
		case !r.Applicable, r.Unknown:
			if r.Reason == "" {
				t.Errorf("%s: classifier %q did not apply but gave no reason", k, r.Name)
			}
		default:
			t.Errorf("%s: classifier %q was decided, so the modifier name must be wrong", k, r.Name)
		}
	}
}

// The reference collection is a forced capture of a just-restarted idle
// sandbox, so the honest answer is that it cannot support a conclusion.
func TestReferenceCollectionMatchesQualityCluster(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	clusters, _, v := loadAll(t)
	if len(v.Degrees) == 0 {
		t.Skip("reference collection notek/ not present")
	}
	all := clusters.EvaluateAll(v)
	if len(all) == 0 {
		t.Fatal("no clusters evaluated")
	}
	byName := map[string]cluster.Membership{}
	for _, m := range all {
		byName[m.Cluster] = m
	}
	if d := byName["cluster.insufficient_evidence"].Degree; d < 0.5 {
		t.Errorf("insufficient_evidence = %v; a forced collect of a restarted server should score high", d)
	}
	// And none of the resource-saturation clusters should fire on an idle host.
	for _, name := range []string{
		"cluster.io_bound_pileup", "cluster.cpu_bound", "cluster.row_lock_contention",
		"cluster.memory_pressure_swapping", "cluster.oom_kill", "cluster.disk_full",
	} {
		if d := byName[name].Degree; d >= 0.4 {
			t.Errorf("%s = %v on an idle collection, want below the cut-off", name, d)
		}
	}
	// Every membership must be a probability-like number with its evidence.
	for _, m := range all {
		if m.Degree < 0 || m.Degree > 1 {
			t.Errorf("%s degree %v out of range", m.Cluster, m.Degree)
		}
		if m.Confidence < 0 || m.Confidence > 1 {
			t.Errorf("%s confidence %v out of range", m.Cluster, m.Confidence)
		}
		if m.Degree > 0 && m.Support == 0 {
			t.Errorf("%s scored %v with no support", m.Cluster, m.Degree)
		}
	}
}

func TestValidateCatchesMistakes(t *testing.T) {
	_, cls, _ := loadAll(t)
	reg := cluster.NewRegistry()
	bad := []*cluster.Cluster{
		{Name: "c.unknown_classifier", Title: "T", Members: []cluster.Member{
			{Classifier: "no.such.classifier", Modifier: "x", Required: true}}},
		{Name: "c.unknown_modifier", Title: "T", Members: []cluster.Member{
			{Classifier: "cpu.usage", Modifier: "no_such_modifier", Required: true}}},
		{Name: "c.bad_weight", Title: "T", Members: []cluster.Member{
			{Classifier: "cpu.usage", Modifier: "high", Weight: 5, Required: true}}},
		{Name: "c.no_title", Members: []cluster.Member{
			{Classifier: "cpu.usage", Modifier: "high", Required: true}}},
		{Name: "c.bad_agg", Title: "T", Aggregate: "nonsense", Members: []cluster.Member{
			{Classifier: "cpu.usage", Modifier: "high", Required: true}}},
		{Name: "c.duplicate_member", Title: "T", Members: []cluster.Member{
			{Classifier: "cpu.usage", Modifier: "high", Required: true},
			{Classifier: "cpu.usage", Modifier: "high"}}},
		{Name: "c.loose_mean", Title: "T", Aggregate: cluster.AggWeightedMean, Members: []cluster.Member{
			{Classifier: "cpu.usage", Modifier: "high"}}},
		{Name: "c.bad_or", Title: "T", Members: []cluster.Member{
			{Classifier: "cpu.usage", Modifier: "high", Or: []string{"nope"}, Required: true}}},
	}
	for _, c := range bad {
		if err := reg.Add(c); err != nil {
			t.Fatal(err)
		}
	}
	problems := cluster.Validate(reg, cls)
	if len(problems) < len(bad) {
		t.Errorf("expected at least %d problems, got %d:\n%v", len(bad), len(problems), problems)
	}
}

// A classifier no cluster or obvious action reads is dead weight: it is
// computed on every collection, stored with every run, and then never
// consulted. Either something uses it or it should not exist, and the only way
// to keep that true as the packs grow is to check it.
func TestEveryClassifierIsUsed(t *testing.T) {
	clusters, cls, _ := loadAll(t)
	used := map[string]bool{}
	for _, c := range clusters.All() {
		for _, group := range [][]cluster.Member{c.Members, c.Excludes} {
			for _, m := range group {
				used[m.Classifier] = true
			}
		}
	}
	actions := action.NewRegistry()
	loadDir(t, filepath.Join("..", "..", "actions"), actions.LoadPack)
	for _, a := range actions.All() {
		for _, c := range cls.All() {
			for _, src := range []string{a.When, a.AppliesWhen} {
				if strings.Contains(src, "{@"+c.Name+".") || strings.Contains(src, "{@"+c.Name+"}") {
					used[c.Name] = true
				}
			}
		}
	}
	var orphans []string
	for _, c := range cls.All() {
		if !used[c.Name] {
			orphans = append(orphans, c.Name)
		}
	}
	sort.Strings(orphans)
	if len(orphans) > 0 {
		t.Errorf("%d classifier(s) read by no cluster or action: %v", len(orphans), orphans)
	}
}

// Symptoms and standing facts are reported separately, so the distinction has
// to be recorded. A fact scores 100% whenever it holds, which would otherwise
// put every one of them above every graded symptom.
func TestClusterKindsAreKnown(t *testing.T) {
	clusters, _, _ := loadAll(t)
	context := 0
	for _, c := range clusters.All() {
		switch c.Kind {
		case "", "symptom":
		case "context":
			context++
		default:
			t.Errorf("%s: kind %q is neither symptom nor context", c.Name, c.Kind)
		}
		if c.IsContext() != (c.Kind == "context") {
			t.Errorf("%s: IsContext disagrees with kind %q", c.Name, c.Kind)
		}
	}
	if context == 0 {
		t.Error("no cluster is marked as context; the config findings should be")
	}
}

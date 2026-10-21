package selection_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"ash/internal/classify"
	"ash/internal/cluster"
	"ash/internal/derive"
	"ash/internal/extract"
	"ash/internal/feature"
	"ash/internal/selection"
	"ash/internal/store"
	"ash/internal/testfixture"
)

// The whole pipeline against the reference collection, with the real packs.
//
// This exists because the hand-built tests in selection_test.go could not see
// the bug that mattered: they compare profiles of two or three clusters, while
// a real collection has a weak membership in most of the 37 curated ones. That
// tail is what broke the arithmetic, so at least one test has to run on a real
// profile.

func realPipeline(t *testing.T) (*cluster.Registry, selection.Input) {
	t.Helper()
	root := filepath.Join("..", "..")
	dir := testfixture.Require(t, root)
	feats := feature.NewRegistry()
	loadDir(t, filepath.Join(root, "features"), feats.LoadPack)
	cls := classify.NewRegistry()
	loadDir(t, filepath.Join(root, "classifiers"), cls.LoadPack)
	clusters := cluster.NewRegistry()
	loadDir(t, filepath.Join(root, "clusters"), clusters.LoadPack)

	c, err := extract.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	eng := extract.NewEngine(c, feats)
	res := derive.Install(eng)
	ce := classify.NewEngine(res, cls)

	degrees := map[string]float64{}
	conf := map[string]float64{}
	for _, r := range ce.EvaluateAll() {
		if !r.Applicable || r.Unknown {
			continue
		}
		conf[r.Name] = r.Confidence
		for _, g := range r.Groups {
			if g.Unknown {
				continue
			}
			for _, m := range g.Modifiers {
				degrees[r.Name+"."+m.Name] = m.Degree
			}
		}
	}
	return clusters, selection.Input{
		Memberships: clusters.EvaluateAll(cluster.Vector{Degrees: degrees, Confidence: conf}),
		Degrees:     degrees,
	}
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

// Store one ticket, then ask about the very same collection. This is the first
// thing anyone does with a fresh database, and it has to work: the collection
// is a perfect match for itself.
func TestSelectAgainstItselfWithRealPacks(t *testing.T) {
	clusters, in := realPipeline(t)
	self := &store.RunVector{
		RunID: 1, Ticket: "ONLY-1", Hostname: "notek",
		Degrees: in.Degrees, Confidence: map[string]float64{},
		Resolution: "what was done about it",
	}
	for k := range in.Degrees {
		if i := lastDot(k); i > 0 {
			self.Confidence[k[:i]] = 1
		}
	}

	s := selection.Select(clusters, in, []*store.RunVector{self}, selection.Options{})
	if len(s.Profile) == 0 {
		t.Fatal("the reference collection should belong to at least one cluster")
	}
	if len(s.Selected) != 1 {
		t.Fatalf("a collection must match itself, but %d tickets were selected; rejected: %+v",
			len(s.Selected), s.Rejected)
	}
	c := s.Selected[0]
	near(t, "relevance", c.Relevance, 1)
	near(t, "inclusion", c.Inclusion, 1)
	near(t, "reverse inclusion", c.Reverse, 1)
	near(t, "coverage", s.Coverage.Overall, 1)
	if s.Decision == selection.Declined {
		t.Errorf("declined against identical data: %v", s.Reasons)
	}
	// The sub-cut-off tail is real on this collection: the test is only
	// meaningful if it is there.
	if len(s.Full) <= len(s.Profile) {
		t.Skip("no sub-cut-off memberships in this collection; the regression cannot be exercised")
	}
	var tail float64
	for k, v := range s.Full {
		if _, above := s.Profile[k]; !above {
			tail += v
		}
	}
	if tail == 0 {
		t.Error("expected a weak tail of sub-cut-off memberships")
	}
	t.Logf("profile %s; sub-cut-off tail mass %.2f across %d clusters",
		s.Profile, tail, len(s.Full)-len(s.Profile))
}

// The same collection stored twice under different ticket numbers: both are
// perfect matches, and coverage is complete either way.
func TestSelectWithDuplicateHistory(t *testing.T) {
	clusters, in := realPipeline(t)
	mk := func(id int64, ticket string) *store.RunVector {
		r := &store.RunVector{RunID: id, Ticket: ticket, Degrees: in.Degrees,
			Confidence: map[string]float64{}, Resolution: "resolved"}
		for k := range in.Degrees {
			if i := lastDot(k); i > 0 {
				r.Confidence[k[:i]] = 1
			}
		}
		return r
	}
	s := selection.Select(clusters, in,
		[]*store.RunVector{mk(1, "T-1"), mk(2, "T-2")}, selection.Options{})
	if len(s.Selected) != 2 {
		t.Fatalf("both identical tickets should be selected, got %d", len(s.Selected))
	}
	for _, c := range s.Selected {
		near(t, c.Ticket+" relevance", c.Relevance, 1)
	}
	near(t, "coverage", s.Coverage.Overall, 1)
	if s.Decision == selection.Declined {
		t.Errorf("declined: %v", s.Reasons)
	}
	// With two tickets in the corpus every cluster is shared by all of them,
	// so distinctiveness bottoms out at its floor. That is honest, and the
	// caveat about a thin corpus is what carries the warning.
	for _, c := range s.Selected {
		for _, sc := range c.Shared {
			if sc.Distinctiveness > 0.11 {
				t.Errorf("%s: a cluster shared by every ticket should sit at the floor, got %.2f",
					sc.Cluster, sc.Distinctiveness)
			}
		}
	}
}

// A corpus that shares nothing with the new problem must be declined, not
// ranked. Built by inverting the real profile.
func TestSelectDeclinesAgainstUnrelatedHistory(t *testing.T) {
	clusters, in := realPipeline(t)
	unrelated := &store.RunVector{
		RunID: 1, Ticket: "T-unrelated",
		Degrees: map[string]float64{}, Confidence: map[string]float64{},
	}
	for k, v := range in.Degrees {
		// Invert every degree: whatever the new problem is, this is not it.
		unrelated.Degrees[k] = 1 - v
		if i := lastDot(k); i > 0 {
			unrelated.Confidence[k[:i]] = 1
		}
	}
	s := selection.Select(clusters, in, []*store.RunVector{unrelated}, selection.Options{})
	if s.Decision != selection.Declined {
		t.Errorf("decision = %q against an inverted profile; selected %+v", s.Decision, s.Selected)
	}
	if len(s.Reasons) == 0 {
		t.Error("a decline must say why")
	}
}

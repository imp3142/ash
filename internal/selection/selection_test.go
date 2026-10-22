package selection_test

import (
	"math"
	"strings"
	"testing"

	"ash/internal/cluster"
	"ash/internal/selection"
	"ash/internal/store"
)

func lastDot(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '.' {
			return i
		}
	}
	return -1
}

func member(key string, weight float64, required bool) cluster.Member {
	i := lastDot(key)
	return cluster.Member{Classifier: key[:i], Modifier: key[i+1:], Weight: weight, Required: required}
}

func newCluster(name string, keys ...string) *cluster.Cluster {
	c := &cluster.Cluster{Name: name, Title: strings.ToUpper(name)}
	for i, k := range keys {
		c.Members = append(c.Members, member(k, 1, i == 0))
	}
	return c
}

func registry(t *testing.T, cs ...*cluster.Cluster) *cluster.Registry {
	t.Helper()
	reg := cluster.NewRegistry()
	for _, c := range cs {
		if err := reg.Add(c); err != nil {
			t.Fatal(err)
		}
	}
	return reg
}

// input builds the stage #3 output that stage #4 consumes.
func input(reg *cluster.Registry, degrees map[string]float64, caveats ...string) selection.Input {
	conf := map[string]float64{}
	for k := range degrees {
		if i := lastDot(k); i > 0 {
			conf[k[:i]] = 1
		}
	}
	v := cluster.Vector{Degrees: degrees, Confidence: conf}
	return selection.Input{
		Memberships:    reg.EvaluateAll(v),
		Degrees:        degrees,
		QualityCaveats: caveats,
	}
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

func near(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("%s = %v, want %v", label, got, want)
	}
}

// The profile is the design's own notation, and it is what a reader sees first.
func TestProfileNotation(t *testing.T) {
	p := selection.Profile{"cluster.a": 0.63, "cluster.b": 0.98, "cluster.c": 0.02}
	got := p.String()
	want := "[98% of cluster.b, 63% of cluster.a, 2% of cluster.c]"
	if got != want {
		t.Errorf("profile rendered as %q, want %q", got, want)
	}
	near(t, "mass", p.Mass(), 1.63)
	if s := p.Sorted(); s[0] != "cluster.b" {
		t.Errorf("strongest cluster first, got %v", s)
	}
	if e := (selection.Profile{}).String(); e != "[]" {
		t.Errorf("empty profile = %q", e)
	}
}

func TestOperatorsAvailable(t *testing.T) {
	for _, want := range []string{"min", "product", "lukasiewicz"} {
		if !contains(selection.TNorms(), want) {
			t.Errorf("t-norm %q missing", want)
		}
	}
	for _, want := range []string{"max", "probor", "lukasiewicz"} {
		if !contains(selection.TConorms(), want) {
			t.Errorf("t-conorm %q missing", want)
		}
	}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// The cut-off cascade: a problem that matches nothing gets a stated reason,
// not an empty answer.
func TestDeclineNoClusterAboveCutoff(t *testing.T) {
	reg := registry(t, newCluster("cluster.a", "a.x"))
	in := input(reg, map[string]float64{"a.x": 0.2})
	s := selection.Select(reg, in, []*store.RunVector{
		runVec("T-1", map[string]float64{"a.x": 1}, "fixed it")}, selection.Options{})

	if s.Decision != selection.Declined {
		t.Fatalf("decision = %q, want declined", s.Decision)
	}
	if len(s.Reasons) == 0 || !strings.Contains(s.Reasons[0], "below the 40% cut-off") {
		t.Errorf("reasons = %v, want the cut-off named", s.Reasons)
	}
	// The analysis survives a decline: the profile is still reported.
	if len(s.Full) == 0 {
		t.Error("the full profile should be kept even when declining")
	}
	if s.Shape != "none" {
		t.Errorf("shape = %q, want none", s.Shape)
	}
}

func TestDeclineEmptyCorpus(t *testing.T) {
	reg := registry(t, newCluster("cluster.a", "a.x"))
	s := selection.Select(reg, input(reg, map[string]float64{"a.x": 1}), nil, selection.Options{})
	if s.Decision != selection.Declined {
		t.Fatalf("decision = %q", s.Decision)
	}
	if len(s.Profile) != 1 {
		t.Error("the cluster profile is still worth reporting with no corpus")
	}
	if !strings.Contains(strings.Join(s.Reasons, " "), "no tickets have been stored") {
		t.Errorf("reasons = %v", s.Reasons)
	}
}

func TestDeclineNoRelevantTicket(t *testing.T) {
	reg := registry(t, newCluster("cluster.a", "a.x"), newCluster("cluster.b", "b.y"))
	// The new problem is cluster.a; the only stored ticket is cluster.b.
	in := input(reg, map[string]float64{"a.x": 1, "b.y": 0})
	s := selection.Select(reg, in, []*store.RunVector{
		runVec("T-b", map[string]float64{"a.x": 0, "b.y": 1}, "unrelated")}, selection.Options{})
	if s.Decision != selection.Declined {
		t.Fatalf("decision = %q, want declined", s.Decision)
	}
	if len(s.Selected) != 0 {
		t.Errorf("selected %d tickets, want none", len(s.Selected))
	}
	if len(s.Rejected) != 1 || s.Rejected[0].Rejected == "" {
		t.Errorf("the rejected candidate must keep its reason: %+v", s.Rejected)
	}
}

// The question stage #4 exists to ask: do the selected tickets *between them*
// account for the new problem? A selection that misses the dominant cluster is
// the wrong answer, not a weaker one.
func TestCoverageGateRejectsPartialAccount(t *testing.T) {
	reg := registry(t,
		newCluster("cluster.dominant", "a.x"),
		newCluster("cluster.rare", "b.y"),
	)
	// The new problem belongs strongly to cluster.dominant and moderately to
	// cluster.rare.
	in := input(reg, map[string]float64{"a.x": 1.0, "b.y": 0.6})
	// Every stored ticket is in cluster.dominant, so that cluster is
	// worthless for telling them apart; only T-rare shares the rare one. It
	// therefore scores well on relevance while missing the part of the
	// problem that matters most -- which is exactly what coverage catches.
	corpus := []*store.RunVector{
		runVec("T-rare", map[string]float64{"a.x": 0, "b.y": 0.6}, "did something"),
		runVec("T-d1", map[string]float64{"a.x": 1, "b.y": 0}, "r"),
		runVec("T-d2", map[string]float64{"a.x": 1, "b.y": 0}, "r"),
		runVec("T-d3", map[string]float64{"a.x": 1, "b.y": 0}, "r"),
	}
	s := selection.Select(reg, in, corpus, selection.Options{
		MaxTickets: 1, // force the selection down to the single most relevant
	})
	if len(s.Selected) != 1 || s.Selected[0].Ticket != "T-rare" {
		t.Fatalf("expected T-rare selected on its distinctive cluster, got %+v", s.Selected)
	}
	if s.Selected[0].Relevance < s.Options.TicketCutoff {
		t.Fatalf("T-rare relevance %.2f should clear the cut-off for this test to mean anything",
			s.Selected[0].Relevance)
	}
	if s.Decision != selection.Declined {
		t.Fatalf("decision = %q, want declined; coverage was %.2f", s.Decision, s.Coverage.Overall)
	}
	joined := strings.Join(s.Reasons, " ")
	if !strings.Contains(joined, "cluster mass") {
		t.Errorf("the coverage shortfall should be the stated reason: %v", s.Reasons)
	}
	if !strings.Contains(strings.Join(s.Coverage.Uncovered, " "), "cluster.dominant") {
		t.Errorf("the dominant cluster should be named as unaccounted for: %v", s.Coverage.Uncovered)
	}
}

// Two tickets that each cover part of a cluster jointly cover more of it: that
// is what makes the union a t-conorm rather than a maximum over one ticket.
func TestCoverageIsJointAcrossTickets(t *testing.T) {
	reg := registry(t, newCluster("cluster.a", "a.x"), newCluster("cluster.b", "b.y"))
	in := input(reg, map[string]float64{"a.x": 0.9, "b.y": 0.9})
	corpus := []*store.RunVector{
		runVec("T-a", map[string]float64{"a.x": 0.9, "b.y": 0}, "half the story"),
		runVec("T-b", map[string]float64{"a.x": 0, "b.y": 0.9}, "the other half"),
	}
	s := selection.Select(reg, in, corpus, selection.Options{})
	if len(s.Selected) != 2 {
		t.Fatalf("both tickets should be selected, got %d: %+v", len(s.Selected), s.Rejected)
	}
	if s.Coverage.Overall < 0.99 {
		t.Errorf("two tickets covering one cluster each should account for the whole profile, got %.2f",
			s.Coverage.Overall)
	}
	if s.Decision == selection.Declined {
		t.Errorf("decision = %q with full coverage", s.Decision)
	}
	for _, cc := range s.Coverage.ByCluster {
		if len(cc.Tickets) != 1 {
			t.Errorf("%s attributed to %v, want exactly one ticket", cc.Cluster, cc.Tickets)
		}
	}
}

// Identity is the property every similarity measure has to satisfy first: a
// collection compared against itself scores a perfect match. The measure was
// wrong here in a way none of the hand-built tests below could see -- they
// use two or three clusters, where the real thing has a weak sub-cut-off tail
// across dozens, and it was that tail that broke the arithmetic.
func TestIdentityIsAPerfectMatch(t *testing.T) {
	reg := registry(t,
		newCluster("cluster.a", "a.x"),
		newCluster("cluster.b", "b.y"),
		newCluster("cluster.weak1", "w1.z"),
		newCluster("cluster.weak2", "w2.z"),
		newCluster("cluster.weak3", "w3.z"),
		newCluster("cluster.weak4", "w4.z"),
		newCluster("cluster.weak5", "w5.z"),
		newCluster("cluster.weak6", "w6.z"),
	)
	// Two clusters above the cut-off, and a long tail of memberships below it
	// whose total mass exceeds the part that matters -- which is what a real
	// collection looks like against 37 clusters.
	degrees := map[string]float64{
		"a.x": 0.9, "b.y": 0.5,
		"w1.z": 0.35, "w2.z": 0.3, "w3.z": 0.3, "w4.z": 0.25, "w5.z": 0.2, "w6.z": 0.2,
	}
	in := input(reg, degrees)
	self := runVec("T-self", degrees, "what was done about it")
	s := selection.Select(reg, in, []*store.RunVector{self}, selection.Options{})

	if len(s.Selected) != 1 {
		t.Fatalf("a collection must match itself; selected %d, rejected %+v", len(s.Selected), s.Rejected)
	}
	c := s.Selected[0]
	near(t, "relevance against itself", c.Relevance, 1)
	near(t, "inclusion", c.Inclusion, 1)
	near(t, "reverse inclusion", c.Reverse, 1)
	near(t, "coverage", s.Coverage.Overall, 1)
	if s.Decision == selection.Declined {
		t.Errorf("declined on identical data: %v", s.Reasons)
	}
	// The sub-cut-off tail must not appear in the profile on either side.
	if len(s.Profile) != 2 {
		t.Errorf("profile = %v, want only the two clusters above the cut-off", s.Profile)
	}
	if len(c.Shared) != 2 {
		t.Errorf("shared clusters = %v, want the two above the cut-off", c.Shared)
	}
}

func TestRelevanceAndAsymmetry(t *testing.T) {
	reg := registry(t,
		newCluster("cluster.a", "a.x"),
		newCluster("cluster.b", "b.y"),
		newCluster("cluster.c", "c.z"),
	)
	// The new problem is cluster.a alone.
	in := input(reg, map[string]float64{"a.x": 1, "b.y": 0, "c.z": 0})
	corpus := []*store.RunVector{
		// An exact match.
		runVec("T-exact", map[string]float64{"a.x": 1, "b.y": 0, "c.z": 0}, "r1"),
		// Covers the new problem but was also about two other things.
		runVec("T-broad", map[string]float64{"a.x": 1, "b.y": 1, "c.z": 1}, "r2"),
	}
	s := selection.Select(reg, in, corpus, selection.Options{})
	if len(s.Selected) == 0 || s.Selected[0].Ticket != "T-exact" {
		t.Fatalf("the exact match should be selected first, got %+v", s.Selected)
	}
	all := append(append([]selection.Candidate{}, s.Selected...), s.Rejected...)
	exact, broad := byTicket(all, "T-exact"), byTicket(all, "T-broad")

	// Both account for all of the new problem: inclusion cannot tell them
	// apart, which is exactly why it is not the ranking measure.
	near(t, "exact inclusion", exact.Inclusion, 1)
	near(t, "broad inclusion", broad.Inclusion, 1)

	// The reverse direction is what separates them: only a third of what
	// T-broad was about is relevant here.
	near(t, "exact reverse inclusion", exact.Reverse, 1)
	if !(broad.Reverse < 0.5) {
		t.Errorf("reverse inclusion for the broader ticket = %v, want well below 1", broad.Reverse)
	}
	// And relevance, being a Jaccard over the union of both profiles, reflects
	// that penalty rather than calling it a perfect match.
	if !(broad.Relevance < exact.Relevance) {
		t.Errorf("relevance: broad %v should be below exact %v", broad.Relevance, exact.Relevance)
	}
}

func byTicket(cs []selection.Candidate, ticket string) selection.Candidate {
	for _, c := range cs {
		if c.Ticket == ticket {
			return c
		}
	}
	return selection.Candidate{}
}

// A cluster every stored ticket belongs to cannot help choose between them.
func TestDistinctivenessDiscountsUniversalClusters(t *testing.T) {
	reg := registry(t, newCluster("cluster.rare", "a.x"), newCluster("cluster.common", "b.y"))
	in := input(reg, map[string]float64{"a.x": 1, "b.y": 1})
	corpus := []*store.RunVector{
		runVec("T-1", map[string]float64{"a.x": 1, "b.y": 1}, "r"),
		runVec("T-2", map[string]float64{"a.x": 0, "b.y": 1}, "r"),
		runVec("T-3", map[string]float64{"a.x": 0, "b.y": 1}, "r"),
		runVec("T-4", map[string]float64{"a.x": 0, "b.y": 1}, "r"),
	}
	s := selection.Select(reg, in, corpus, selection.Options{})
	top := s.Selected[0]
	if top.Ticket != "T-1" {
		t.Fatalf("T-1 shares the rare cluster and should rank first, got %q", top.Ticket)
	}
	var rare, common float64
	for _, sc := range top.Shared {
		switch sc.Cluster {
		case "cluster.rare":
			rare = sc.Distinctiveness
		case "cluster.common":
			common = sc.Distinctiveness
		}
	}
	if !(rare > common) {
		t.Errorf("rare cluster distinctiveness %v should exceed the universal one %v", rare, common)
	}
	// And the tickets sharing only the common cluster must rank below it.
	for _, c := range s.Selected[1:] {
		if c.Relevance >= top.Relevance {
			t.Errorf("%s scored %v, not below the distinctive match %v", c.Ticket, c.Relevance, top.Relevance)
		}
	}
}

func TestShapeOfProfile(t *testing.T) {
	reg := registry(t, newCluster("cluster.a", "a.x"), newCluster("cluster.b", "b.y"))
	corpus := []*store.RunVector{runVec("T", map[string]float64{"a.x": 1, "b.y": 1}, "r")}

	single := selection.Select(reg, input(reg, map[string]float64{"a.x": 1, "b.y": 0}), corpus, selection.Options{})
	if single.Shape != "single_cluster" {
		t.Errorf("shape = %q, want single_cluster", single.Shape)
	}
	// Two strong memberships are a normal outcome, not a sign the clustering
	// is wrong -- the design says so explicitly.
	multi := selection.Select(reg, input(reg, map[string]float64{"a.x": 0.9, "b.y": 0.8}), corpus, selection.Options{})
	if multi.Shape != "multi_cluster" {
		t.Errorf("shape = %q, want multi_cluster", multi.Shape)
	}
	diffuse := selection.Select(reg, input(reg, map[string]float64{"a.x": 0.5, "b.y": 0.45}), corpus, selection.Options{})
	if diffuse.Shape != "diffuse" {
		t.Errorf("shape = %q, want diffuse", diffuse.Shape)
	}
	if !strings.Contains(strings.Join(diffuse.Caveats, " "), "spread thinly") {
		t.Errorf("a diffuse profile should be caveated: %v", diffuse.Caveats)
	}
}

// An answer with a known limitation is caveated, not declined: the design
// wants the limitation to travel with the reply.
func TestCaveats(t *testing.T) {
	reg := registry(t, newCluster("cluster.a", "a.x"))
	in := input(reg, map[string]float64{"a.x": 1}, "the collection was forced by hand")
	corpus := []*store.RunVector{
		runVec("T-1", map[string]float64{"a.x": 1}, ""), // no resolution recorded
	}
	s := selection.Select(reg, in, corpus, selection.Options{})
	if s.Decision != selection.Caveated {
		t.Fatalf("decision = %q, want %q", s.Decision, selection.Caveated)
	}
	joined := strings.Join(s.Caveats, " | ")
	for _, want := range []string{"forced by hand", "recorded resolution", "corpus holds"} {
		if !strings.Contains(joined, want) {
			t.Errorf("caveat %q missing from %q", want, joined)
		}
	}
}

func TestAnswerableWithGoodEvidence(t *testing.T) {
	reg := registry(t, newCluster("cluster.a", "a.x"))
	in := input(reg, map[string]float64{"a.x": 1})
	var corpus []*store.RunVector
	for i := range 12 {
		corpus = append(corpus, runVec("T-"+string(rune('a'+i)),
			map[string]float64{"a.x": 1}, "resolved by doing the thing"))
	}
	s := selection.Select(reg, in, corpus, selection.Options{})
	if s.Decision != selection.Answerable {
		t.Fatalf("decision = %q (caveats %v)", s.Decision, s.Caveats)
	}
	if len(s.Selected) != s.Options.MaxTickets {
		t.Errorf("selected %d, want the cap of %d", len(s.Selected), s.Options.MaxTickets)
	}
	// Everything beyond the cap is rejected with a reason, not dropped.
	if len(s.Rejected) != 2 {
		t.Errorf("rejected %d, want 2 beyond the cap", len(s.Rejected))
	}
	for _, r := range s.Rejected {
		if !strings.Contains(r.Rejected, "outside the top") {
			t.Errorf("unexpected rejection reason %q", r.Rejected)
		}
	}
	near(t, "coverage", s.Coverage.Overall, 1)
}

// The operators are configurable because the right ones are empirical.
func TestOperatorChoiceChangesTheAnswer(t *testing.T) {
	reg := registry(t, newCluster("cluster.a", "a.x"), newCluster("cluster.b", "b.y"))
	in := input(reg, map[string]float64{"a.x": 0.8, "b.y": 0.8})
	corpus := []*store.RunVector{runVec("T", map[string]float64{"a.x": 0.8, "b.y": 0.8}, "r")}

	withMin := selection.Select(reg, in, corpus, selection.Options{TNorm: "min"})
	withProd := selection.Select(reg, in, corpus, selection.Options{TNorm: "product"})
	if !(withProd.Selected[0].Relevance < withMin.Selected[0].Relevance) {
		t.Errorf("the product t-norm should be stricter than min: %v vs %v",
			withProd.Selected[0].Relevance, withMin.Selected[0].Relevance)
	}
	// An unknown operator falls back to the default rather than failing.
	fallback := selection.Select(reg, in, corpus, selection.Options{TNorm: "nonsense", TConorm: "nonsense"})
	if fallback.Options.TNorm != "min" || fallback.Options.TConorm != "max" {
		t.Errorf("unknown operators should fall back to min/max, got %q/%q",
			fallback.Options.TNorm, fallback.Options.TConorm)
	}
}

// Every number that leaves stage #4 has to be a usable proportion.
func TestAllScoresInRange(t *testing.T) {
	reg := registry(t, newCluster("cluster.a", "a.x"), newCluster("cluster.b", "b.y"))
	in := input(reg, map[string]float64{"a.x": 0.7, "b.y": 0.45})
	corpus := []*store.RunVector{
		runVec("T-1", map[string]float64{"a.x": 0.9, "b.y": 0.1}, "r"),
		runVec("T-2", map[string]float64{"a.x": 0.2, "b.y": 0.8}, ""),
	}
	s := selection.Select(reg, in, corpus, selection.Options{})
	inRange := func(label string, v float64) {
		if v < 0 || v > 1 || math.IsNaN(v) {
			t.Errorf("%s = %v out of range", label, v)
		}
	}
	inRange("coverage", s.Coverage.Overall)
	for _, c := range append(s.Selected, s.Rejected...) {
		inRange(c.Ticket+" relevance", c.Relevance)
		inRange(c.Ticket+" inclusion", c.Inclusion)
		inRange(c.Ticket+" reverse", c.Reverse)
		inRange(c.Ticket+" similarity", c.Similarity)
		for _, sc := range c.Shared {
			inRange(sc.Cluster+" joint", sc.Joint)
			inRange(sc.Cluster+" distinctiveness", sc.Distinctiveness)
		}
	}
	for _, cc := range s.Coverage.ByCluster {
		inRange(cc.Cluster+" covered", cc.Covered)
		inRange(cc.Cluster+" union", cc.Union)
	}
}

// Stage #4 reports the history's association rules the new problem breaks,
// whatever it decides -- and only once the history is large enough for
// "usually" to mean something.
func TestUnexpectedTravelsWithTheSelection(t *testing.T) {
	reg := registry(t, newCluster("c.io", "saturation.storage.severe"))
	var corpus []*store.RunVector
	for i := range 24 {
		d := map[string]float64{"saturation.storage.severe": 0, "cpu.iowait.high": 0}
		if i%2 == 0 {
			d["saturation.storage.severe"], d["cpu.iowait.high"] = 0.9, 0.8
		}
		corpus = append(corpus, runVec("T"+string(rune('A'+i)), d, ""))
	}
	in := input(reg, map[string]float64{"saturation.storage.severe": 0.95, "cpu.iowait.high": 0.02})

	s := selection.Select(reg, in, corpus, selection.Options{})
	if len(s.Unexpected) != 1 || s.Unexpected[0].Rule.Then != "cpu.iowait.high" {
		t.Fatalf("storage saturation without its iowait should be reported, got %+v", s.Unexpected)
	}
	if s := selection.Select(reg, in, corpus[:10], selection.Options{}); len(s.Unexpected) != 0 {
		t.Errorf("ten runs are too few to mine rules from, got %+v", s.Unexpected)
	}
}

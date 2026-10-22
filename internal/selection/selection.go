// Package selection implements ASH stage #4: identifying The Selected Tickets
// needed to form a reply.
//
// Stage #3 tells us where a new problem sits in cluster space -- 63% of one
// cluster, 98% of another, 2% of a third. Stage #4 turns that profile into a
// decision: which stored tickets, taken together, actually account for it, and
// whether the answer is good enough to act on at all.
//
// There is no magic in it. The profile of the new problem and the profile of
// each stored ticket are fuzzy sets over the same cluster space, so the tools
// are the standard ones -- t-norms for intersection, t-conorms for union, and
// the fuzzy Jaccard and inclusion measures built from them. What matters is
// the bookkeeping around them:
//
//   - Cut-offs are applied in a cascade, and every rejection keeps its reason.
//   - Coverage is checked in the direction that matters: do the selected
//     tickets between them account for the parts of the new problem that are
//     strongest? A set of precedents that misses the dominant cluster is not
//     a weaker answer, it is the wrong one.
//   - Declining is a first-class outcome. When nothing clears the cut-offs the
//     right answer is to say so and hand the analysis to a human, which is
//     strictly better than a confident reply assembled from whatever tickets
//     happened to be nearest.
package selection

import (
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"

	"ash/internal/cluster"
	"ash/internal/expect"
	"ash/internal/store"
)

// Profile is a fuzzy set over cluster space: cluster name to membership.
type Profile map[string]float64

// Sorted lists the profile's clusters, strongest first.
func (p Profile) Sorted() []string {
	out := make([]string, 0, len(p))
	for k := range p {
		out = append(out, k)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if p[out[i]] != p[out[j]] {
			return p[out[i]] > p[out[j]]
		}
		return out[i] < out[j]
	})
	return out
}

// String renders the profile the way the design writes it:
// "[98% of cluster.b, 63% of cluster.a, 2% of cluster.c]".
func (p Profile) String() string {
	var parts []string
	for _, k := range p.Sorted() {
		parts = append(parts, fmt.Sprintf("%.0f%% of %s", p[k]*100, k))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// Mass is the total membership in the profile: the denominator when asking how
// much of a problem something accounts for.
func (p Profile) Mass() float64 {
	var t float64
	for _, v := range p {
		t += v
	}
	return t
}

// ---------------------------------------------------------------------------
// fuzzy operators
// ---------------------------------------------------------------------------

// TNorm is a fuzzy intersection; TConorm a fuzzy union.
type TNorm func(a, b float64) float64
type TConorm func(a, b float64) float64

var tnorms = map[string]TNorm{
	"min":         math.Min,
	"product":     func(a, b float64) float64 { return a * b },
	"lukasiewicz": func(a, b float64) float64 { return math.Max(0, a+b-1) },
}

var tconorms = map[string]TConorm{
	"max":         math.Max,
	"probor":      func(a, b float64) float64 { return a + b - a*b },
	"lukasiewicz": func(a, b float64) float64 { return math.Min(1, a+b) },
}

// TNorms and TConorms list the available operators, for the CLI's help.
func TNorms() []string   { return sortedKeys(tnorms) }
func TConorms() []string { return sortedKeys(tconorms) }

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------------------
// options
// ---------------------------------------------------------------------------

// Options are the empirical knobs. The defaults follow the design: a 40%
// cluster cut-off, because anything below that was judged useless, and a
// requirement that the selected tickets between them account for most of the
// new problem before the result is called answerable.
type Options struct {
	// ClusterCutoff is the membership a cluster needs before it counts as part
	// of the new problem's shape.
	ClusterCutoff float64 `json:"cluster_cutoff"`
	// MinClusterConfidence rejects a cluster membership resting on too little
	// evidence, however high its degree.
	MinClusterConfidence float64 `json:"min_cluster_confidence"`
	// TicketCutoff is the relevance a stored ticket needs to be selected.
	// Relevance is an F-measure, so this reads on the same scale as the
	// inclusion figures: 0.5 means the ticket and the problem must overlap
	// about as much as they differ.
	TicketCutoff float64 `json:"ticket_cutoff"`
	// MaxTickets caps the selection; MinTickets is how many are wanted before
	// a reply counts as well supported.
	MaxTickets int `json:"max_tickets"`
	MinTickets int `json:"min_tickets"`
	// RequireCoverage is the share of the new problem's cluster mass the
	// selected tickets must account for.
	RequireCoverage float64 `json:"require_coverage"`
	// TNorm and TConorm name the operators used for intersection and union.
	TNorm   string `json:"tnorm"`
	TConorm string `json:"tconorm"`
}

// Defaults fills in the empirical values.
func Defaults() Options {
	return Options{
		ClusterCutoff:   0.40,
		TicketCutoff:    0.50,
		MaxTickets:      10,
		MinTickets:      2,
		RequireCoverage: 0.60,
		TNorm:           "min",
		TConorm:         "max",
	}
}

func (o *Options) normalise() (TNorm, TConorm) {
	d := Defaults()
	if o.ClusterCutoff <= 0 {
		o.ClusterCutoff = d.ClusterCutoff
	}
	if o.TicketCutoff <= 0 {
		o.TicketCutoff = d.TicketCutoff
	}
	if o.MaxTickets <= 0 {
		o.MaxTickets = d.MaxTickets
	}
	if o.MinTickets <= 0 {
		o.MinTickets = d.MinTickets
	}
	if o.RequireCoverage <= 0 {
		o.RequireCoverage = d.RequireCoverage
	}
	if o.TNorm == "" {
		o.TNorm = d.TNorm
	}
	if o.TConorm == "" {
		o.TConorm = d.TConorm
	}
	t, ok := tnorms[o.TNorm]
	if !ok {
		t, o.TNorm = math.Min, "min"
	}
	s, ok := tconorms[o.TConorm]
	if !ok {
		s, o.TConorm = math.Max, "max"
	}
	return t, s
}

// ---------------------------------------------------------------------------
// results
// ---------------------------------------------------------------------------

// Decision is how far the evidence goes.
type Decision string

const (
	// Answerable: the new problem matches known shapes and the selected
	// tickets account for them.
	Answerable Decision = "answerable"
	// Caveated: there is something to go on, but a stated limitation has to
	// travel with it.
	Caveated Decision = "answerable_with_caveats"
	// Declined: "I'm sorry Dave, I'm afraid I can't do that." The analysis is
	// still complete; what is missing is a basis for a reply.
	Declined Decision = "declined"
)

// Candidate is one stored ticket weighed as a precedent.
type Candidate struct {
	Ticket string `json:"ticket"`
	// RunID is the run of the capture that matched the new problem best at the
	// classifier level; RunIDs lists every capture weighed for the ticket.
	RunID     int64   `json:"run_id"`
	RunIDs    []int64 `json:"run_ids,omitempty"`
	Captures  int     `json:"captures"`
	Hostname  string  `json:"hostname,omitempty"`
	Relevance float64 `json:"relevance"`
	// Joint is the per-cluster intersection of the two profiles.
	Joint Profile `json:"joint,omitempty"`
	// Inclusion is how much of the new problem this ticket accounts for;
	// Reverse is how much of the ticket is relevant here. The asymmetry
	// matters: a ticket that covers the new problem and much else besides is
	// a weaker precedent than one that matches it closely.
	Inclusion float64 `json:"inclusion"`
	Reverse   float64 `json:"reverse_inclusion"`
	// Similarity is the finer-grained classifier-level cosine, with the
	// coverage that comparison rests on. It breaks ties between tickets whose
	// cluster profiles agree.
	Similarity float64 `json:"similarity"`
	Coverage   float64 `json:"similarity_coverage"`

	Shared      []SharedCluster `json:"shared_clusters,omitempty"`
	Summary     string          `json:"summary,omitempty"`
	Resolution  string          `json:"resolution,omitempty"`
	Agreements  []string        `json:"agreements,omitempty"`
	Differences []string        `json:"differences,omitempty"`
	// Rejected records why a candidate was not selected.
	Rejected string `json:"rejected,omitempty"`
}

// SharedCluster is one cluster the new problem and a ticket have in common.
type SharedCluster struct {
	Cluster         string  `json:"cluster"`
	New             float64 `json:"new"`
	Stored          float64 `json:"stored"`
	Joint           float64 `json:"joint"`
	Distinctiveness float64 `json:"distinctiveness"`
	// NewFrom and StoredFrom name the captures the two memberships came from,
	// when either side has more than one.
	NewFrom    string `json:"new_from,omitempty"`
	StoredFrom string `json:"stored_from,omitempty"`
}

// ClusterCoverage is how well the selected tickets account for one cluster of
// the new problem.
type ClusterCoverage struct {
	Cluster string  `json:"cluster"`
	New     float64 `json:"new"`
	// Union is the t-conorm of the selected tickets' memberships.
	Union   float64  `json:"union"`
	Covered float64  `json:"covered"`
	Tickets []string `json:"tickets,omitempty"`
}

// Coverage answers the question stage #4 exists to ask: taken together, do the
// selected tickets account for the new problem?
type Coverage struct {
	ByCluster []ClusterCoverage `json:"by_cluster"`
	// Overall weights each cluster by how strongly the new problem belongs to
	// it, so missing the dominant cluster costs more than missing a marginal
	// one.
	Overall   float64  `json:"overall"`
	Uncovered []string `json:"uncovered,omitempty"`
}

// Selection is the stage #4 result: the evidence bundle stage #5 consumes.
type Selection struct {
	// Profile is the new problem's position in cluster space, above the
	// cut-off. Full keeps everything that scored at all, for the record.
	Profile Profile `json:"profile"`
	Full    Profile `json:"full_profile"`
	// Shape names the pattern of the profile: single_cluster, multi_cluster,
	// diffuse or none.
	Shape string `json:"shape"`

	Selected []Candidate `json:"selected"`
	Rejected []Candidate `json:"rejected,omitempty"`
	Coverage Coverage    `json:"coverage"`

	Decision Decision `json:"decision"`
	Reasons  []string `json:"reasons,omitempty"`
	Caveats  []string `json:"caveats,omitempty"`
	// Unexpected are the history's association rules this problem breaks:
	// what usually comes with what it shows, and is missing here. They do
	// not bear on the decision; they travel with it, like the caveats.
	Unexpected []expect.Violation `json:"unexpected,omitempty"`

	Corpus  Corpus  `json:"corpus"`
	Options Options `json:"options"`
}

// Corpus describes the history that was available.
type Corpus struct {
	Runs      int `json:"runs"`
	Tickets   int `json:"tickets"`
	Annotated int `json:"annotated"`
}

// Input is everything stage #4 needs about the new problem.
type Input struct {
	// Memberships come from stage #3. With several attachments they are
	// read together by kind (cluster.Combine).
	Memberships []cluster.Membership
	// Degrees is the classifier-level vector, for the similarity tie-break.
	Degrees map[string]float64
	// Captures are the new problem's captures, when there is more than one.
	// Similarity is then taken over the best-matching pair of captures, and
	// shared clusters say which capture they came from.
	Captures []CaptureInput
	// Exclude names a ticket never to propose: the new problem's own, when it
	// has already been stored.
	Exclude string
	// QualityCaveats flag a collection that cannot support strong
	// conclusions. They do not block an answer; they travel with it.
	QualityCaveats []string
}

// CaptureInput is one capture of the new problem.
type CaptureInput struct {
	Name        string
	Degrees     map[string]float64
	Memberships []cluster.Membership
}

// ticketGroup is one stored ticket: all of its captures, and its position in
// cluster space as their fuzzy union.
type ticketGroup struct {
	runs    []*store.RunVector
	profile Profile
	from    map[string]string // cluster -> the capture it was strongest in
	// combined is how the ticket's runs were read together.
	combined *cluster.Combined
}

// groupByTicket collects the corpus's captures into tickets, in corpus order.
//
// A ticket's profile is read from its attachments together, the same way as
// the new problem's (cluster.Combine): each attachment completed with what
// attachments of other kinds decided and it could not, never mixed with one
// of its own kind -- merging two nodes' degrees could assemble a cluster
// neither node showed, one node's CPU saturation with another's storage
// latency, and that ticket never looked like that.
func groupByTicket(reg *cluster.Registry, corpus []*store.RunVector, cutoff float64, exclude string) []*ticketGroup {
	var out []*ticketGroup
	byTicket := map[string]*ticketGroup{}
	for _, r := range corpus {
		if exclude != "" && r.Ticket == exclude {
			continue
		}
		g := byTicket[r.Ticket]
		if g == nil {
			g = &ticketGroup{profile: Profile{}, from: map[string]string{}}
			byTicket[r.Ticket] = g
			out = append(out, g)
		}
		g.runs = append(g.runs, r)
	}
	for _, g := range out {
		g.combined = CombineRuns(reg, g.runs)
		for _, m := range g.combined.Memberships {
			if m.Degree >= cutoff {
				g.profile[m.Cluster] = m.Degree
				g.from[m.Cluster] = CaptureLabel(g.runs[g.combined.Best[m.Cluster].Base])
			}
		}
	}
	return out
}

// CombineRuns reads a stored ticket's runs together.
func CombineRuns(reg *cluster.Registry, runs []*store.RunVector) *cluster.Combined {
	var atts []cluster.Attachment
	for _, r := range runs {
		kind := r.Kind
		if kind == "" {
			kind = "pt-stalk"
		}
		atts = append(atts, cluster.Attachment{Name: CaptureLabel(r), Kind: kind,
			Vector: cluster.Vector{Degrees: r.Degrees, Confidence: r.Confidence}})
	}
	return cluster.Combine(reg, atts)
}

// CaptureLabel names a stored capture for a reader: its directory's base name.
func CaptureLabel(r *store.RunVector) string {
	if r.Dir == "" {
		return fmt.Sprintf("run %d", r.RunID)
	}
	return filepath.Base(filepath.Clean(r.Dir))
}

// Select performs the stage #4 decision.
func Select(reg *cluster.Registry, in Input, corpus []*store.RunVector, opts Options) *Selection {
	// The t-norm intersects the two profiles; the t-conorm unions the
	// selected tickets when asking what they jointly cover.
	tnorm, tconorm := opts.normalise()
	// Selected is never nil: a decline is an empty selection, and it has to
	// encode as [] rather than null for the clients that count it.
	s := &Selection{Profile: Profile{}, Full: Profile{}, Selected: []Candidate{}, Decision: Declined, Options: opts}

	for _, m := range in.Memberships {
		if m.Degree > 0 {
			s.Full[m.Cluster] = m.Degree
		}
		if m.Degree >= opts.ClusterCutoff && m.Confidence >= opts.MinClusterConfidence {
			s.Profile[m.Cluster] = m.Degree
		}
	}
	s.Shape = shapeOf(s.Profile)

	groups := groupByTicket(reg, corpus, opts.ClusterCutoff, in.Exclude)
	for _, g := range groups {
		s.Corpus.Runs += len(g.runs)
		if g.runs[0].Resolution != "" {
			s.Corpus.Annotated++
		}
	}
	s.Corpus.Tickets = len(groups)
	s.Caveats = append(s.Caveats, in.QualityCaveats...)
	s.Unexpected = unexpected(in, groups)

	// Cut-off cascade. Each step that stops the process says why.
	if len(s.Profile) == 0 {
		best, bestName := 0.0, ""
		for _, k := range s.Full.Sorted() {
			best, bestName = s.Full[k], k
			break
		}
		if best == 0 {
			s.Reasons = append(s.Reasons,
				"the collection does not resemble any known cluster: nothing scored above zero")
		} else {
			s.Reasons = append(s.Reasons, fmt.Sprintf(
				"the closest cluster (%s) reached %.0f%%, below the %.0f%% cut-off",
				bestName, best*100, opts.ClusterCutoff*100))
		}
		s.finish()
		return s
	}
	if len(groups) == 0 {
		s.Reasons = append(s.Reasons,
			"the new problem matches known shapes, but no tickets have been stored to compare it with")
		s.finish()
		return s
	}

	// Each stored ticket's full position in cluster space, computed once.
	// The comparison has to range over the union of both profiles, not just
	// the new problem's clusters: a ticket that covers this problem *and*
	// three others is a weaker precedent than one that matches it closely,
	// and that only shows up if its other clusters are counted.
	profiles := make([]Profile, len(groups))
	for i, g := range groups {
		profiles[i] = g.profile
	}
	// How much does each cluster narrow the corpus down? One every stored
	// ticket belongs to cannot help choose between them.
	idf := distinctiveness(reg, profiles, opts.ClusterCutoff)

	// Where each of the new problem's clusters is strongest, when it has
	// several captures.
	newFrom := map[string]string{}
	if len(in.Captures) > 1 {
		best := map[string]float64{}
		for _, cp := range in.Captures {
			for _, m := range cp.Memberships {
				if m.Degree > best[m.Cluster] {
					best[m.Cluster], newFrom[m.Cluster] = m.Degree, cp.Name
				}
			}
		}
	}
	newVectors := []map[string]float64{in.Degrees}
	if len(in.Captures) > 1 {
		newVectors = nil
		for _, cp := range in.Captures {
			newVectors = append(newVectors, cp.Degrees)
		}
	}

	var all []Candidate
	for i, g := range groups {
		stored := profiles[i]
		head := g.runs[0]
		c := Candidate{
			Ticket: head.Ticket, RunID: head.RunID, Hostname: head.Hostname, Captures: len(g.runs),
			Summary: head.Summary, Resolution: head.Resolution, Joint: Profile{},
		}
		// The classifier-level comparison is made between the best-matching
		// pair of captures: two tickets resemble each other if some capture
		// of one looks like some capture of the other.
		bestScore := -1.0
		for _, r := range g.runs {
			c.RunIDs = append(c.RunIDs, r.RunID)
			for _, nv := range newVectors {
				sim, cov := cluster.Similarity(nv, r.Degrees)
				if sim*cov > bestScore {
					bestScore = sim * cov
					c.Similarity, c.Coverage, c.RunID, c.Hostname = sim, cov, r.RunID, r.Hostname
					c.Agreements, c.Differences = cluster.Explain(nv, r.Degrees, 5)
				}
			}
		}
		if len(g.runs) == 1 {
			c.RunIDs = nil
		}

		// Relevance is the harmonic mean of the two weighted fuzzy
		// inclusions -- an F-measure over cluster space. It penalises both
		// missing what the new problem has and carrying a lot that it does
		// not, and each cluster is weighted by how distinctive it is.
		//
		// This is rank-equivalent to the weighted fuzzy Jaccard index
		// (J = F/(2-F), a monotone map), so the ordering is the classical
		// one; the F form is reported because it reads on the same scale as
		// the inclusions printed beside it.
		var interW, newW, storedW float64
		for _, name := range unionOf(s.Profile, stored) {
			a, b := s.Profile[name], stored[name]
			w := idf[name]
			interW += w * tnorm(a, b)
			newW += w * a
			storedW += w * b
		}
		// Inclusion and reverse inclusion are the asymmetric view: how much
		// of the new problem this ticket accounts for, and how much of what
		// the ticket was about is relevant here.
		var interNew float64
		for name, newDeg := range s.Profile {
			j := tnorm(newDeg, stored[name])
			interNew += j
			if stored[name] >= opts.ClusterCutoff {
				c.Joint[name] = j
				sc := SharedCluster{
					Cluster: name, New: newDeg, Stored: stored[name],
					Joint: j, Distinctiveness: idf[name], NewFrom: newFrom[name],
				}
				if len(g.runs) > 1 {
					sc.StoredFrom = g.from[name]
				}
				c.Shared = append(c.Shared, sc)
			}
		}
		if newW+storedW > 0 {
			c.Relevance = clamp01(2 * interW / (newW + storedW))
		}
		if m := s.Profile.Mass(); m > 0 {
			c.Inclusion = clamp01(interNew / m)
		}
		if m := stored.Mass(); m > 0 {
			c.Reverse = clamp01(interNew / m)
		}
		sort.SliceStable(c.Shared, func(i, j int) bool {
			return c.Shared[i].Joint*c.Shared[i].Distinctiveness >
				c.Shared[j].Joint*c.Shared[j].Distinctiveness
		})
		all = append(all, c)
	}

	// Relevance decides; classifier-level similarity breaks ties between
	// tickets whose cluster profiles agree.
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].Relevance != all[j].Relevance {
			return all[i].Relevance > all[j].Relevance
		}
		si, sj := all[i].Similarity*all[i].Coverage, all[j].Similarity*all[j].Coverage
		if si != sj {
			return si > sj
		}
		return all[i].Ticket < all[j].Ticket
	})

	for i := range all {
		c := all[i]
		switch {
		case c.Relevance < opts.TicketCutoff:
			c.Rejected = fmt.Sprintf("relevance %.0f%% is below the %.0f%% cut-off",
				c.Relevance*100, opts.TicketCutoff*100)
			s.Rejected = append(s.Rejected, c)
		case len(c.Shared) == 0:
			c.Rejected = "shares no cluster with the new problem above the cluster cut-off"
			s.Rejected = append(s.Rejected, c)
		case len(s.Selected) >= opts.MaxTickets:
			c.Rejected = fmt.Sprintf("outside the top %d", opts.MaxTickets)
			s.Rejected = append(s.Rejected, c)
		default:
			s.Selected = append(s.Selected, c)
		}
	}

	byTicket := map[string]Profile{}
	for i, g := range groups {
		byTicket[g.runs[0].Ticket] = profiles[i]
	}
	s.Coverage = coverageOf(s.Profile, s.Selected, byTicket, tconorm, opts)
	s.decide(opts)
	s.finish()
	return s
}

// decide applies the remaining cut-offs and settles on an outcome.
func (s *Selection) decide(opts Options) {
	if len(s.Selected) == 0 {
		s.Reasons = append(s.Reasons, fmt.Sprintf(
			"the new problem matches %d known shape(s), but no stored ticket reaches %.0f%% relevance",
			len(s.Profile), opts.TicketCutoff*100))
		s.Decision = Declined
		return
	}
	if s.Coverage.Overall < opts.RequireCoverage {
		// A selection that misses the dominant part of the problem is not a
		// weaker answer, it is the wrong one.
		s.Reasons = append(s.Reasons, fmt.Sprintf(
			"the selected tickets account for only %.0f%% of the new problem's cluster mass, "+
				"below the %.0f%% required", s.Coverage.Overall*100, opts.RequireCoverage*100))
		if len(s.Coverage.Uncovered) > 0 {
			s.Reasons = append(s.Reasons, "unaccounted for: "+strings.Join(s.Coverage.Uncovered, "; "))
		}
		s.Decision = Declined
		return
	}

	s.Decision = Answerable
	if len(s.Selected) < opts.MinTickets {
		s.Caveats = append(s.Caveats, fmt.Sprintf(
			"only %d precedent(s) selected, fewer than the %d a well-supported reply wants",
			len(s.Selected), opts.MinTickets))
	}
	withRes := 0
	for _, c := range s.Selected {
		if c.Resolution != "" {
			withRes++
		}
	}
	switch {
	case withRes == 0:
		s.Caveats = append(s.Caveats,
			"none of the selected tickets has a recorded resolution: the precedents show what the "+
				"problem looked like, not what was done about it")
	case withRes < len(s.Selected):
		s.Caveats = append(s.Caveats, fmt.Sprintf(
			"%d of %d selected tickets have a recorded resolution", withRes, len(s.Selected)))
	}
	if s.Corpus.Tickets < 10 {
		s.Caveats = append(s.Caveats, fmt.Sprintf(
			"the corpus holds %d ticket(s): relevance is a comparative measure, and with this few "+
				"tickets the comparison is weak", s.Corpus.Tickets))
	}
	if s.Shape == "diffuse" {
		s.Caveats = append(s.Caveats,
			"the new problem is spread thinly across several clusters rather than fitting one "+
				"strongly, so each precedent may explain only part of it")
	}
	if len(s.Caveats) > 0 {
		s.Decision = Caveated
	}
}

func (s *Selection) finish() {
	if s.Decision == Declined && len(s.Reasons) == 0 {
		s.Reasons = append(s.Reasons, "no basis for a reply was established")
	}
}

// profileOf is a vector's position in cluster space, thresholded at the same
// cut-off the new problem's profile uses.
//
// Both sides have to be thresholded the same way or the comparison is not
// apples to apples: a collection has some small membership in most of the 37
// clusters, and that weak tail sums to more than the handful of clusters that
// actually describe the problem. Comparing a thresholded profile against an
// unthresholded one made a collection score barely half a match against
// itself. The cut-off exists precisely to say that a membership this weak
// carries no information, so it applies to stored tickets too.
func profileOf(reg *cluster.Registry, v cluster.Vector, cutoff float64) Profile {
	p := Profile{}
	for _, m := range reg.EvaluateAll(v) {
		if m.Degree >= cutoff {
			p[m.Cluster] = m.Degree
		}
	}
	return p
}

// unionOf lists every cluster either profile has any membership in.
func unionOf(a, b Profile) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range []Profile{a, b} {
		for k := range p {
			if !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	sort.Strings(out)
	return out
}

// coverageOf asks, cluster by cluster, whether the selected tickets between
// them account for the new problem. The union is a t-conorm because two
// tickets that each partly match a cluster do jointly cover more of it.
//
// This is a different question from relevance, and it can fail where
// relevance passes: the distinctiveness weighting can make a ticket look
// highly relevant because it shares a rare cluster, while the cluster the new
// problem belongs to most strongly goes unaccounted for. That is not a weaker
// answer, it is the wrong one.
func coverageOf(profile Profile, selected []Candidate, byTicket map[string]Profile,
	tconorm TConorm, opts Options) Coverage {

	var cov Coverage
	var num, den float64
	for _, name := range profile.Sorted() {
		newDeg := profile[name]
		cc := ClusterCoverage{Cluster: name, New: newDeg}
		for _, c := range selected {
			d := byTicket[c.Ticket][name]
			if d < opts.ClusterCutoff {
				continue
			}
			cc.Union = tconorm(cc.Union, d)
			cc.Tickets = append(cc.Tickets, c.Ticket)
		}
		cc.Covered = clamp01(math.Min(newDeg, cc.Union) / math.Max(newDeg, 1e-12))
		if cc.Covered < 0.5 {
			cov.Uncovered = append(cov.Uncovered, fmt.Sprintf(
				"%s (%.0f%% of the new problem, %.0f%% accounted for)",
				name, newDeg*100, cc.Covered*100))
		}
		cov.ByCluster = append(cov.ByCluster, cc)
		// Weighted by how strongly the new problem belongs to the cluster.
		num += newDeg * cc.Covered
		den += newDeg
	}
	if den > 0 {
		cov.Overall = clamp01(num / den)
	}
	return cov
}

// distinctiveness discounts clusters that every stored ticket belongs to.
// Normalised to [0,1] with a floor, because a cluster shared by everything
// should count for little but not for nothing: with a handful of stored
// tickets the frequency estimate is too noisy to zero anything out.
func distinctiveness(reg *cluster.Registry, profiles []Profile, cutoff float64) map[string]float64 {
	const floor = 0.1
	n := float64(len(profiles))
	hits := map[string]float64{}
	for _, p := range profiles {
		for name, d := range p {
			if d >= cutoff {
				hits[name]++
			}
		}
	}
	out := make(map[string]float64, reg.Len())
	for _, c := range reg.All() {
		if n == 0 {
			out[c.Name] = 1
			continue
		}
		v := math.Log((n+1)/(1+hits[c.Name])) / math.Log(n+1)
		out[c.Name] = math.Max(floor, math.Min(1, v))
	}
	return out
}

// ShapeOf names the pattern of a profile that has already been cut off: what
// Select reports as Shape, for a stored ticket rather than the new problem.
func ShapeOf(p Profile) string { return shapeOf(p) }

// shapeOf names the pattern of a profile. The design notes that a problem
// scoring highly in two or more clusters is not evidence that the clustering
// is wrong, so multi_cluster is a normal outcome rather than a warning.
func shapeOf(p Profile) string {
	if len(p) == 0 {
		return "none"
	}
	strong := 0
	for _, v := range p {
		if v >= 0.7 {
			strong++
		}
	}
	switch {
	case strong >= 2:
		return "multi_cluster"
	case strong == 1:
		return "single_cluster"
	default:
		return "diffuse"
	}
}

func clamp01(f float64) float64 {
	if math.IsNaN(f) {
		return 0
	}
	return math.Min(1, math.Max(0, f))
}

// unexpected mines the history's association rules and checks the new
// problem against them, each capture on its own: a rule is about what holds
// together within one observation. Too thin a history yields nothing rather
// than rules that "usually" hold over five runs.
func unexpected(in Input, groups []*ticketGroup) []expect.Violation {
	var corpus []*store.RunVector
	for _, g := range groups {
		corpus = append(corpus, g.runs...)
	}
	rules, err := expect.Mine(corpus, expect.Options{})
	if err != nil || len(rules) == 0 {
		return nil
	}
	if len(in.Captures) == 0 {
		return expect.Check(rules, in.Degrees, "", expect.Options{})
	}
	var out []expect.Violation
	for _, c := range in.Captures {
		out = append(out, expect.Check(rules, c.Degrees, c.Name, expect.Options{})...)
	}
	expect.Sort(out)
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}

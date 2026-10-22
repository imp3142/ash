package cluster

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"ash/internal/store"
)

// Discovery proposes clusters from stored history. It is the counterpart to
// the hand-written packs: the packs encode what Support already knows, and
// this finds the shapes the data actually contains -- including the ones
// nobody thought to name.
//
// What comes out is a proposal, not an answer. The design is explicit that
// generated clusters need heavy human curation, so the output is a cluster
// pack you read, edit and commit, with the provenance of each cluster
// recorded alongside it.

// Method is how discovery groups the stored runs.
type Method string

const (
	// MethodKMedoids partitions the runs by cosine distance and then reads a
	// signature off each group. Every run lands in exactly one group.
	MethodKMedoids Method = "kmedoids"
	// MethodItemsets mines the sets of modifiers that are present together,
	// and names a group by the smallest such set that picks it out. A run can
	// belong to several groups, and no number of groups has to be chosen.
	MethodItemsets Method = "itemsets"
	// MethodBoth runs both and proposes the two sets side by side. The
	// methods fail differently -- itemsets on noisy presence, k-medoids on
	// overlapping shapes -- so a cluster only one of them finds is worth a
	// look, and one neither finds is less likely to be there.
	MethodBoth Method = "both"
)

// Methods lists the discovery methods by name.
func Methods() []string {
	return []string{string(MethodKMedoids), string(MethodItemsets), string(MethodBoth)}
}

// ParseMethod reads a method name; empty is MethodKMedoids.
func ParseMethod(s string) (Method, error) {
	switch Method(strings.ToLower(s)) {
	case "", MethodKMedoids:
		return MethodKMedoids, nil
	case MethodItemsets, MethodBoth:
		return Method(strings.ToLower(s)), nil
	}
	return "", fmt.Errorf("unknown discovery method %q: want %s", s, strings.Join(Methods(), ", "))
}

// DiscoverOptions controls the proposal.
type DiscoverOptions struct {
	// Method picks the algorithm; empty is MethodKMedoids.
	Method Method
	// K is the number of clusters -- for itemsets, the most that are
	// proposed. Zero picks one per about four runs, bounded to [2, 12].
	K int
	// MaxMembers caps the signature size. A cluster is meant to be a
	// *minimal* set, so a long signature defeats the purpose.
	MaxMembers int
	// MinLift is how much more present a modifier must be inside the cluster
	// than outside it to earn a place in the signature.
	MinLift float64
	// Present is the degree above which a modifier counts as present.
	Present float64
	// MinRuns refuses to guess from too little history.
	MinRuns int
	// Seed makes the medoid initialisation reproducible.
	Seed int64
	// MinSupport is the share of runs an itemset must be present in, and
	// never fewer than two runs. Itemsets only.
	MinSupport float64
	// MinMembers is the smallest signature worth proposing. A set of one is
	// a classifier, not a cluster, so it defaults to 2. Itemsets only.
	MinMembers int
	// Tolerance is the share of a group's runs a supporting member may be
	// missing from (default 0.2). Defining members get none: they are what
	// the group is. Itemsets only.
	Tolerance float64
	// Cutoff is the fuzzy membership at which a run outside the crisp group
	// is admitted to it anyway (default 0.4, the match cut-off). Itemsets
	// only.
	Cutoff float64
}

func (o *DiscoverOptions) defaults(n int) {
	if o.MaxMembers <= 0 {
		o.MaxMembers = 5
	}
	if o.MinLift <= 0 {
		o.MinLift = 0.35
	}
	if o.Present <= 0 {
		o.Present = 0.5
	}
	if o.MinRuns <= 0 {
		o.MinRuns = 6
	}
	if o.K <= 0 {
		o.K = int(math.Max(2, math.Min(12, math.Round(float64(n)/4))))
	}
	if o.K > n {
		o.K = n
	}
	if o.Seed == 0 {
		o.Seed = 1
	}
	if o.MinSupport <= 0 {
		o.MinSupport = 0.1
	}
	if o.MinMembers <= 0 {
		o.MinMembers = 2
	}
	if o.Tolerance <= 0 {
		o.Tolerance = 0.2
	}
	if o.Tolerance >= 1 {
		o.Tolerance = 0.99
	}
	if o.Cutoff <= 0 {
		o.Cutoff = 0.4
	}
}

// Discover groups the stored runs by their classifier profiles and turns each
// group into a candidate cluster.
func Discover(corpus []*store.RunVector, opts DiscoverOptions) (*Pack, error) {
	method, err := ParseMethod(string(opts.Method))
	if err != nil {
		return nil, err
	}
	opts.defaults(len(corpus))
	if len(corpus) < opts.MinRuns {
		return nil, fmt.Errorf("only %d stored run(s): clustering needs at least %d to say anything "+
			"that is not an artefact of the sample. Import more tickets, or write the clusters by hand "+
			"in clusters/*.json", len(corpus), opts.MinRuns)
	}
	switch method {
	case MethodItemsets:
		return discoverItemsets(corpus, opts)
	case MethodBoth:
		return discoverBoth(corpus, opts)
	}
	return discoverKMedoids(corpus, opts)
}

// discoverBoth proposes the union. One method failing is reported in the
// description rather than sinking the other's proposals.
func discoverBoth(corpus []*store.RunVector, opts DiscoverOptions) (*Pack, error) {
	km, kerr := discoverKMedoids(corpus, opts)
	is, ierr := discoverItemsets(corpus, opts)
	if kerr != nil && ierr != nil {
		return nil, fmt.Errorf("kmedoids: %v; itemsets: %v", kerr, ierr)
	}
	pack := &Pack{Pack: "discovered"}
	var desc []string
	for _, part := range []struct {
		name string
		p    *Pack
		err  error
	}{{"k-medoids", km, kerr}, {"itemsets", is, ierr}} {
		if part.err != nil {
			desc = append(desc, fmt.Sprintf("%s proposed nothing: %v.", part.name, part.err))
			continue
		}
		desc = append(desc, part.p.Description)
		pack.Clusters = append(pack.Clusters, part.p.Clusters...)
	}
	pack.Description = strings.Join(desc, " ")
	return pack, nil
}

func discoverKMedoids(corpus []*store.RunVector, opts DiscoverOptions) (*Pack, error) {

	// Compare runs only on the modifiers they both decided, which is what
	// Similarity already does; 1 - cosine is the distance.
	dist := make([][]float64, len(corpus))
	for i := range dist {
		dist[i] = make([]float64, len(corpus))
	}
	for i := range corpus {
		for j := i + 1; j < len(corpus); j++ {
			cos, cov := Similarity(corpus[i].Degrees, corpus[j].Degrees)
			// Low coverage means the two collections barely overlap in what
			// they established; treat that as distance rather than pretend
			// the cosine over three shared modifiers means anything.
			d := 1 - cos*cov
			dist[i][j], dist[j][i] = d, d
		}
	}

	assign, medoids := kMedoids(dist, opts.K, opts.Seed)

	pack := &Pack{
		Pack: "discovered",
		Description: fmt.Sprintf("Proposed by k-medoids over %d stored runs (k=%d). "+
			"Every cluster here is a hypothesis: read the provenance, keep what is a real "+
			"logical entity, delete the rest.", len(corpus), len(medoids)),
	}
	for ci, medoid := range medoids {
		var members []int
		for i, a := range assign {
			if a == ci {
				members = append(members, i)
			}
		}
		if len(members) < 2 {
			// A cluster of one is a ticket, not a shape.
			continue
		}
		c := signature(corpus, members, medoid, ci, opts)
		if c != nil {
			pack.Clusters = append(pack.Clusters, c)
		}
	}
	if len(pack.Clusters) == 0 {
		return nil, fmt.Errorf("no group of at least two runs shared a distinctive set of classifiers; "+
			"the %d stored runs look either all alike or all different", len(corpus))
	}
	return pack, nil
}

// signature turns one group of runs into a cluster definition: the modifiers
// that are common inside it and rare outside it.
func signature(corpus []*store.RunVector, members []int, medoid, idx int, opts DiscoverOptions) *Cluster {
	inside := map[int]bool{}
	for _, i := range members {
		inside[i] = true
	}
	type cand struct {
		key           string
		in, out, lift float64
		strength      float64 // mean degree inside the group
		contrast      float64 // mean degree inside minus outside
	}
	// Count over the modifiers the medoid decided: the signature has to be
	// evaluable for anything matched against it.
	var cands []cand
	for key := range corpus[medoid].Degrees {
		var inSum, inN, outSum, outN float64
		for i, r := range corpus {
			d, ok := r.Degrees[key]
			if !ok {
				continue
			}
			present := 0.0
			if d >= opts.Present {
				present = 1
			}
			if inside[i] {
				inSum += present
				inN++
			} else {
				outSum += present
				outN++
			}
		}
		if inN == 0 {
			continue
		}
		in := inSum / inN
		out := 0.0
		if outN > 0 {
			out = outSum / outN
		}
		// Present in most of the group, and markedly less common outside it.
		if in < 0.6 || in-out < opts.MinLift {
			continue
		}
		// Lift is computed on thresholded presence, so when a group is
		// cleanly separated dozens of keys share a lift of 1.0. Contrast is
		// the same comparison on the raw degrees, which does distinguish
		// "1.0 inside, 0.0 outside" from "0.6 inside, 0.4 outside" -- both
		// look perfect to the presence test. Without it the signature was
		// whichever perfect discriminators came first alphabetically.
		var inSumD, inND, outSumD, outND float64
		for i, r := range corpus {
			d, ok := r.Degrees[key]
			if !ok {
				continue
			}
			if inside[i] {
				inSumD += d
				inND++
			} else {
				outSumD += d
				outND++
			}
		}
		strength, outStrength := 0.0, 0.0
		if inND > 0 {
			strength = inSumD / inND
		}
		if outND > 0 {
			outStrength = outSumD / outND
		}
		cands = append(cands, cand{key, in, out, in - out, strength, strength - outStrength})
	}
	if len(cands) == 0 {
		return nil
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].lift != cands[j].lift {
			return cands[i].lift > cands[j].lift
		}
		if cands[i].contrast != cands[j].contrast {
			return cands[i].contrast > cands[j].contrast
		}
		if cands[i].strength != cands[j].strength {
			return cands[i].strength > cands[j].strength
		}
		return cands[i].key < cands[j].key
	})
	// At most one modifier per classifier. Two bands of the same axis --
	// cpu.iowait.low beside cpu.iowait.steady -- say almost the same thing
	// twice, and in a signature capped at a handful of members that wastes
	// the slots a different subsystem could have used.
	var picked []cand
	seenClassifier := map[string]bool{}
	for _, cd := range cands {
		cls, _ := splitKey(cd.key)
		if seenClassifier[cls] {
			continue
		}
		seenClassifier[cls] = true
		picked = append(picked, cd)
		if len(picked) >= opts.MaxMembers {
			break
		}
	}
	cands = picked

	c := &Cluster{
		Name:  fmt.Sprintf("discovered.group_%02d", idx+1),
		Title: fmt.Sprintf("Discovered group %d (%d runs)", idx+1, len(members)),
		Doc: "Proposed from stored history, not curated. The members are the classifiers most " +
			"common inside this group of runs and least common outside it; rename the cluster " +
			"after whatever they actually mean together, or delete it.",
		Tags:      []string{"discovered"},
		Aggregate: AggWeightedMin,
	}
	for i, cd := range cands {
		cls, mod := splitKey(cd.key)
		m := Member{
			Classifier: cls, Modifier: mod,
			// The strongest discriminator carries full weight; the rest are
			// softened so a proposal does not veto on weak evidence.
			Weight: round2(math.Max(0.4, cd.lift)),
			Doc: fmt.Sprintf("present in %.0f%% of the group, %.0f%% elsewhere; mean degree %.2f inside vs %.2f outside",
				cd.in*100, cd.out*100, cd.strength, cd.strength-cd.contrast),
		}
		if i == 0 {
			m.Required = true
			m.Weight = 1
		}
		c.Members = append(c.Members, m)
	}
	var tickets []string
	for _, i := range members {
		tickets = append(tickets, corpus[i].Ticket)
	}
	sort.Strings(tickets)
	c.Discovered = &Provenance{
		Method:  "k-medoids over cosine distance of classifier vectors",
		Runs:    len(members),
		Tickets: tickets,
		Medoid:  corpus[medoid].Ticket,
	}
	return c
}

func splitKey(key string) (classifier, modifier string) {
	i := lastDot(key)
	if i < 0 {
		return key, ""
	}
	return key[:i], key[i+1:]
}

func lastDot(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '.' {
			return i
		}
	}
	return -1
}

func round2(f float64) float64 { return math.Round(f*100) / 100 }

// kMedoids is partitioning around medoids on a precomputed distance matrix.
// Medoids rather than means because a cluster's centre has to be an actual
// ticket -- "the case this group looks like" is a useful thing to be able to
// name, and an averaged vector is not.
func kMedoids(dist [][]float64, k int, seed int64) (assign []int, medoids []int) {
	n := len(dist)
	if n == 0 || k <= 0 {
		return nil, nil
	}
	if k > n {
		k = n
	}
	// Deterministic k-means++ style seeding: start from the run that is
	// closest to everything (the corpus centre), then repeatedly take the run
	// furthest from the medoids chosen so far.
	best, bestSum := 0, math.Inf(1)
	for i := range n {
		sum := 0.0
		for j := range n {
			sum += dist[i][j]
		}
		if sum < bestSum {
			best, bestSum = i, sum
		}
	}
	medoids = []int{best}
	for len(medoids) < k {
		far, farD := -1, -1.0
		for i := range n {
			if contains(medoids, i) {
				continue
			}
			d := math.Inf(1)
			for _, m := range medoids {
				d = math.Min(d, dist[i][m])
			}
			if d > farD {
				far, farD = i, d
			}
		}
		if far < 0 {
			break
		}
		medoids = append(medoids, far)
	}

	assign = make([]int, n)
	for range 50 {
		changed := false
		for i := range n {
			bestK, bestD := 0, math.Inf(1)
			for ci, m := range medoids {
				if dist[i][m] < bestD {
					bestK, bestD = ci, dist[i][m]
				}
			}
			if assign[i] != bestK {
				assign[i] = bestK
				changed = true
			}
		}
		// Re-centre: the medoid is the member with the smallest total
		// distance to the rest of its group.
		for ci := range medoids {
			var group []int
			for i, a := range assign {
				if a == ci {
					group = append(group, i)
				}
			}
			if len(group) == 0 {
				continue
			}
			bi, bd := group[0], math.Inf(1)
			for _, i := range group {
				sum := 0.0
				for _, j := range group {
					sum += dist[i][j]
				}
				if sum < bd {
					bi, bd = i, sum
				}
			}
			if medoids[ci] != bi {
				medoids[ci] = bi
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return assign, medoids
}

func contains(xs []int, x int) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// Assignments reports, for each stored run, which clusters it belongs to. It
// is what makes a cluster useful in the other direction: from a cluster to the
// tickets that are examples of it.
type Assignment struct {
	Ticket   string       `json:"ticket"`
	RunID    int64        `json:"run_id"`
	Clusters []Membership `json:"clusters"`
}

// Assign scores every stored run against every cluster, keeping only
// memberships at or above cutoff.
func Assign(reg *Registry, corpus []*store.RunVector, cutoff float64) []Assignment {
	if cutoff <= 0 {
		cutoff = 0.4
	}
	out := make([]Assignment, 0, len(corpus))
	for _, r := range corpus {
		a := Assignment{Ticket: r.Ticket, RunID: r.RunID}
		for _, m := range reg.EvaluateAll(Vector{Degrees: r.Degrees, Confidence: r.Confidence}) {
			if m.Degree >= cutoff {
				a.Clusters = append(a.Clusters, m)
			}
		}
		out = append(out, a)
	}
	return out
}

package cluster

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
	"sort"
	"strings"

	"ash/internal/store"
)

// Itemset discovery reads the design's definition of a cluster -- a minimal
// set of classifiers that form a logical entity -- literally. Each stored run
// is a transaction of the modifiers present in it, and a cluster is a set of
// modifiers that keeps turning up together.
//
// It works on closed sets. A group of runs is closed when no other run has
// every modifier the group has in common; those groups are exactly the
// intersections of the modifiers' run sets, so they can be enumerated without
// mining every combination of modifiers. For each group the signature is the
// smallest set of modifiers that picks out that group and no other run (a
// minimal generator, found greedily), followed by the modifiers that were
// present in every run of the group anyway, as supporting members.
//
// Compared with k-medoids, nothing forces a run into a single group: a ticket
// with both lock contention and storage saturation belongs to both shapes,
// which is the many-to-many membership stage #4 expects. Nor does a number of
// groups have to be chosen; K only caps how many are proposed.

// maxTidsets bounds the enumeration. The number of closed groups is at most
// the number of subsets of the corpus, so a large and varied history could
// otherwise run away; the walk is breadth-first, so what is cut is the
// smallest, most specific groups.
const maxTidsets = 20000

// tidset is a set of run indices.
type tidset []uint64

func newTidset(n int) tidset { return make(tidset, (n+63)/64) }

func (t tidset) add(i int)      { t[i/64] |= 1 << (uint(i) % 64) }
func (t tidset) has(i int) bool { return t[i/64]&(1<<(uint(i)%64)) != 0 }

func (t tidset) count() int {
	c := 0
	for _, w := range t {
		c += bits.OnesCount64(w)
	}
	return c
}

func (t tidset) and(u tidset) tidset {
	out := make(tidset, len(t))
	for i := range t {
		out[i] = t[i] & u[i]
	}
	return out
}

// within reports whether t is a subset of u.
func (t tidset) within(u tidset) bool {
	for i := range t {
		if t[i]&^u[i] != 0 {
			return false
		}
	}
	return true
}

func (t tidset) equal(u tidset) bool {
	for i := range t {
		if t[i] != u[i] {
			return false
		}
	}
	return true
}

func (t tidset) key() string {
	b := make([]byte, 0, 8*len(t))
	for _, w := range t {
		b = binary.LittleEndian.AppendUint64(b, w)
	}
	return string(b)
}

func tidJaccard(a, b tidset) float64 {
	inter, union := 0, 0
	for i := range a {
		inter += bits.OnesCount64(a[i] & b[i])
		union += bits.OnesCount64(a[i] | b[i])
	}
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// item is one modifier and the runs it was present and decided in.
type item struct {
	key, classifier string
	present         tidset
	decided         tidset
	support         int
}

// outside is the share of runs outside the group, among those that decided
// the modifier at all, in which it was present. A modifier nobody outside
// the group decided has no contrast to offer and scores 1.
func (it *item) outside(group tidset, n int) float64 {
	var in, dec int
	for r := range n {
		if group.has(r) || !it.decided.has(r) {
			continue
		}
		dec++
		if it.present.has(r) {
			in++
		}
	}
	if dec == 0 {
		return 1
	}
	return float64(in) / float64(dec)
}

type itemsetCandidate struct {
	group     tidset
	size      int
	generator []*item
	extra     []*item
	out, in   map[string]float64
	purity    float64
	score     float64
}

func (c *itemsetCandidate) members() []*item {
	return append(append([]*item{}, c.generator...), c.extra...)
}

func discoverItemsets(corpus []*store.RunVector, opts DiscoverOptions) (*Pack, error) {
	n := len(corpus)
	minCount := int(math.Max(2, math.Ceil(opts.MinSupport*float64(n))))

	byKey := map[string]*item{}
	for r, run := range corpus {
		for key, d := range run.Degrees {
			it := byKey[key]
			if it == nil {
				cls, _ := splitKey(key)
				it = &item{key: key, classifier: cls, present: newTidset(n), decided: newTidset(n)}
				byKey[key] = it
			}
			it.decided.add(r)
			if d >= opts.Present {
				it.present.add(r)
				it.support++
			}
		}
	}
	var items []*item
	for _, it := range byKey {
		// Present everywhere says nothing about any one group.
		if it.support >= minCount && it.support < n {
			items = append(items, it)
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].key < items[j].key })
	if len(items) == 0 {
		return nil, fmt.Errorf("no modifier was present in at least %d of the %d stored runs without "+
			"being present in all of them; there is nothing for itemsets to group on", minCount, n)
	}

	// Closed groups are the intersections of the items' run sets.
	seen := map[string]bool{}
	var queue []tidset
	for _, it := range items {
		if k := it.present.key(); !seen[k] {
			seen[k] = true
			queue = append(queue, it.present)
		}
	}
	truncated := false
	for qi := 0; qi < len(queue) && !truncated; qi++ {
		t := queue[qi]
		for _, it := range items {
			if t.within(it.present) {
				continue
			}
			u := t.and(it.present)
			if u.count() < minCount {
				continue
			}
			k := u.key()
			if seen[k] {
				continue
			}
			if len(queue) >= maxTidsets {
				truncated = true
				break
			}
			seen[k] = true
			queue = append(queue, u)
		}
	}

	var cands []*itemsetCandidate
	for _, group := range queue {
		if c := itemsetFor(group, n, items, opts); c != nil {
			cands = append(cands, c)
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		if cands[i].size != cands[j].size {
			return cands[i].size > cands[j].size
		}
		return signatureKey(cands[i]) < signatureKey(cands[j])
	})

	// Overlap is the point, but two groups differing by a run are the same
	// shape found twice.
	var picked []*itemsetCandidate
	for _, c := range cands {
		dup := false
		for _, p := range picked {
			if tidJaccard(c.group, p.group) >= 0.75 || signatureKey(c) == signatureKey(p) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		picked = append(picked, c)
		if len(picked) >= opts.K {
			break
		}
	}
	if len(picked) == 0 {
		return nil, fmt.Errorf("no set of %d or more modifiers was present together in at least %d of the "+
			"%d stored runs while being rare elsewhere", opts.MinMembers, minCount, n)
	}

	desc := fmt.Sprintf("Proposed by closed-itemset mining over %d stored runs (a modifier counts as "+
		"present at degree >= %.2f; a group needs %d runs; %d closed groups examined, %d proposed). ",
		n, opts.Present, minCount, len(queue), len(picked))
	if truncated {
		desc += fmt.Sprintf("The enumeration stopped at %d groups, so the smallest ones may be missing. ", maxTidsets)
	}
	desc += "Groups may overlap. Every cluster here is a hypothesis: read the provenance, keep what is a " +
		"real logical entity, delete the rest."
	pack := &Pack{Pack: "discovered", Description: desc}
	for i, c := range picked {
		pack.Clusters = append(pack.Clusters, itemsetCluster(corpus, c, i, opts))
	}
	return pack, nil
}

// itemsetFor builds the signature of one closed group, or nil when the group
// cannot be told apart from the rest of the corpus by a small enough set of
// distinctive modifiers.
func itemsetFor(group tidset, n int, items []*item, opts DiscoverOptions) *itemsetCandidate {
	size := group.count()
	if size >= n {
		return nil
	}
	// The closure: everything present in every run of the group, restricted
	// to modifiers markedly rarer outside it. The generator has to come from
	// it, because the generator is what defines the group. Supporting members
	// only have to be present in most of the group -- one borderline ticket
	// at 0.45 should not strike a modifier the other nineteen all show.
	out, in := map[string]float64{}, map[string]float64{}
	need := int(math.Ceil((1 - opts.Tolerance) * float64(size)))
	var closure, near []*item
	for _, it := range items {
		k := group.and(it.present).count()
		if k < need {
			continue
		}
		o := it.outside(group, n)
		share := float64(k) / float64(size)
		if share-o < opts.MinLift {
			continue
		}
		out[it.key], in[it.key] = o, share
		near = append(near, it)
		if k == size {
			closure = append(closure, it)
		}
	}
	byContrast := func(xs []*item) {
		sort.SliceStable(xs, func(i, j int) bool {
			ci, cj := in[xs[i].key]-out[xs[i].key], in[xs[j].key]-out[xs[j].key]
			if ci != cj {
				return ci > cj
			}
			return xs[i].key < xs[j].key
		})
	}
	byContrast(closure)
	byContrast(near)

	// Greedy minimal generator: keep adding whichever modifier excludes the
	// most runs not in the group, until only the group is left.
	cur := newTidset(n)
	for r := range n {
		cur.add(r)
	}
	used := map[string]bool{}
	var gen []*item
	for !cur.equal(group) {
		if len(gen) >= opts.MaxMembers {
			return nil
		}
		var best *item
		bestCount := cur.count()
		for _, it := range closure {
			if used[it.classifier] {
				continue
			}
			if c := cur.and(it.present).count(); c < bestCount {
				best, bestCount = it, c
			}
		}
		if best == nil {
			return nil
		}
		used[best.classifier] = true
		gen = append(gen, best)
		cur = cur.and(best.present)
	}

	// At most one modifier per classifier, as in the k-medoids signature:
	// two bands of one axis say the same thing twice.
	var extra []*item
	for _, it := range near {
		if len(gen)+len(extra) >= opts.MaxMembers {
			break
		}
		if used[it.classifier] {
			continue
		}
		used[it.classifier] = true
		extra = append(extra, it)
	}
	c := &itemsetCandidate{group: group, size: size, generator: gen, extra: extra, out: out, in: in}
	ms := c.members()
	if len(ms) < opts.MinMembers {
		return nil
	}
	sumContrast := 0.0
	for _, it := range ms {
		sumContrast += in[it.key] - out[it.key]
	}
	// Purity is how exclusive the signature is to the group; coverage is how
	// much of the history the group explains. Neither alone is enough: a
	// pair of tickets is always pure, and the whole corpus always covered.
	c.purity = sumContrast / float64(len(ms))
	c.score = c.purity * float64(size) / float64(n)
	return c
}

func signatureKey(c *itemsetCandidate) string {
	var keys []string
	for _, it := range c.members() {
		keys = append(keys, it.key)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

func itemsetCluster(corpus []*store.RunVector, c *itemsetCandidate, idx int, opts DiscoverOptions) *Cluster {
	n := len(corpus)
	cl := &Cluster{
		Name: fmt.Sprintf("discovered.itemset_%02d", idx+1),
		Doc: "Proposed from stored history, not curated. The required members are the smallest set of " +
			"modifiers present together in exactly these runs; the others were present in most of " +
			"them too. Rename the cluster after whatever they mean together, or delete it.",
		Tags:      []string{"discovered"},
		Aggregate: AggWeightedMin,
	}
	for _, it := range c.generator {
		cls, mod := splitKey(it.key)
		cl.Members = append(cl.Members, Member{
			Classifier: cls, Modifier: mod, Required: true, Weight: 1,
			Doc: fmt.Sprintf("defines the group: present in all %d runs of it, %.0f%% elsewhere",
				c.size, c.out[it.key]*100),
		})
	}
	for _, it := range c.extra {
		cls, mod := splitKey(it.key)
		cl.Members = append(cl.Members, Member{
			Classifier: cls, Modifier: mod,
			// Supporting evidence: it softens a match when missing, but is
			// not what makes the group.
			Weight: 0.5,
			Doc: fmt.Sprintf("co-occurs: present in %.0f%% of the group's runs, %.0f%% elsewhere",
				c.in[it.key]*100, c.out[it.key]*100),
		})
	}

	// Mining needs a crisp line, but the finished cluster does not: score
	// every run against it the way a new problem would be scored. A run that
	// fell just under the presence line on a defining member -- 0.45 where
	// the others are at 0.9 -- is admitted here rather than lost.
	var admitted []string
	ticketSet := map[string]bool{}
	runs := 0
	rep, repScore := -1, -1.0
	for r, run := range corpus {
		deg := cl.Evaluate(Vector{Degrees: run.Degrees, Confidence: run.Confidence}).Degree
		if !c.group.has(r) {
			if deg < opts.Cutoff {
				continue
			}
			admitted = append(admitted, fmt.Sprintf("%s (%.2f)", run.Ticket, deg))
		}
		runs++
		ticketSet[run.Ticket] = true
		// The representative run is the one where the signature is
		// strongest -- the counterpart to the k-medoids medoid.
		if deg > repScore {
			rep, repScore = r, deg
		}
	}
	tickets := make([]string, 0, len(ticketSet))
	for t := range ticketSet {
		tickets = append(tickets, t)
	}
	sort.Strings(tickets)
	cl.Title = fmt.Sprintf("Discovered itemset %d (%d runs)", idx+1, runs)
	note := fmt.Sprintf("support %d/%d runs; purity %.2f (mean share present inside the group minus "+
		"outside it); %d defining + %d co-occurring member(s)",
		c.size, n, c.purity, len(c.generator), len(c.extra))
	if len(admitted) > 0 {
		note += fmt.Sprintf("; admitted by fuzzy membership >= %.2f despite a member under the %.2f "+
			"presence line: %s", opts.Cutoff, opts.Present, strings.Join(admitted, ", "))
	}
	cl.Discovered = &Provenance{
		Method:  "closed frequent itemsets over present modifiers",
		Runs:    runs,
		Tickets: tickets,
		Medoid:  corpus[rep].Ticket,
		Note:    note,
	}
	return cl
}

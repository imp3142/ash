// Package expect mines association rules from stored history and reports a
// new problem's broken ones: what usually comes with what it shows, and is
// missing here.
//
// "In the history, when A and B are present, C is present 95% of the time"
// is the kind of knowledge Support carries around without writing down. A
// new problem that has A and B but clearly not C is then worth a second
// look: either the capture missed C -- instrumentation off, the window too
// short -- or this problem is not the one A and B usually mean. Neither is a
// diagnosis; both are things a reply should not skate over.
//
// The rules are Apriori's, kept small on purpose: one or two modifiers on the
// left, one on the right, from different classifiers. A two-modifier rule is
// built only from halves that each lean towards the consequent (at least
// half the time) without predicting it on their own, so every rule says
// something its parts do not. Every rule is also tested for significance;
// see Mine.
package expect

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"ash/internal/store"
)

// Options tune mining and checking. The zero value takes the defaults.
type Options struct {
	// Present is the degree at which a modifier counts as present (0.5).
	Present float64
	// Absent is the degree at or below which an expected modifier counts as
	// missing (0.2). Between the two it is neither, and nothing is reported.
	Absent float64
	// MinSupport is the number of runs a rule's left side must hold in,
	// with its consequent decided (5).
	MinSupport int
	// MinConfidence is the share of those runs the consequent was present
	// in (0.9).
	MinConfidence float64
	// MinLift is how much more likely the consequent is given the left side
	// than in general (1.2). It keeps out rules whose consequent is simply
	// present almost everywhere.
	MinLift float64
	// MinRuns refuses to mine a history smaller than this (20).
	MinRuns int
	// Max caps how many broken rules are reported (10).
	Max int
	// FDR is the false discovery rate the rules are held to (0.05).
	FDR float64
}

func (o *Options) defaults() {
	if o.Present <= 0 {
		o.Present = 0.5
	}
	if o.Absent <= 0 {
		o.Absent = 0.2
	}
	if o.MinSupport <= 0 {
		o.MinSupport = 5
	}
	if o.MinConfidence <= 0 {
		o.MinConfidence = 0.9
	}
	if o.MinLift <= 0 {
		o.MinLift = 1.2
	}
	if o.MinRuns <= 0 {
		o.MinRuns = 20
	}
	if o.Max <= 0 {
		o.Max = 10
	}
	if o.FDR <= 0 {
		o.FDR = 0.05
	}
}

// Rule is "when If holds, Then is present".
type Rule struct {
	If   []string `json:"if"`
	Then string   `json:"then"`
	// Support is the number of runs If held in with Then decided.
	Support    int     `json:"support"`
	Confidence float64 `json:"confidence"`
	Lift       float64 `json:"lift"`
}

func (r Rule) String() string {
	return fmt.Sprintf("%s => %s (%.0f%% of %d runs, lift %.1f)",
		strings.Join(r.If, " and "), r.Then, r.Confidence*100, r.Support, r.Lift)
}

// Violation is a rule whose left side holds in the new problem and whose
// consequent is missing.
type Violation struct {
	Rule Rule `json:"rule"`
	// Degree is the consequent's degree in the new problem.
	Degree float64 `json:"degree"`
	// Strength orders violations: how firmly the left side holds, how
	// clearly the consequent is absent, and how reliable the rule is.
	Strength float64 `json:"strength"`
	// From is the capture it was found in, when there are several.
	From string `json:"from,omitempty"`
}

func (v Violation) String() string {
	s := fmt.Sprintf("%s usually comes with %s (%.0f%% of %d stored runs), but here it is %.2f",
		strings.Join(v.Rule.If, " and "), v.Rule.Then, v.Rule.Confidence*100, v.Rule.Support, v.Degree)
	if v.From != "" {
		s += " in " + v.From
	}
	return s
}

// bits is a set of run indices.
type bits []uint64

func newBits(n int) bits      { return make(bits, (n+63)/64) }
func (b bits) set(i int)      { b[i/64] |= 1 << (uint(i) % 64) }
func (b bits) has(i int) bool { return b[i/64]&(1<<(uint(i)%64)) != 0 }
func (b bits) count() int     { return countAnd(b, nil) }
func (b bits) and(c bits) bits {
	out := make(bits, len(b))
	for i := range b {
		out[i] = b[i] & c[i]
	}
	return out
}

func countAnd(a, b bits) int {
	n := 0
	for i := range a {
		w := a[i]
		if b != nil {
			w &= b[i]
		}
		for w != 0 {
			w &= w - 1
			n++
		}
	}
	return n
}

type item struct {
	key, classifier  string
	present, decided bits
}

func classifierOf(key string) string {
	if i := strings.LastIndexByte(key, '.'); i > 0 {
		return key[:i]
	}
	return key
}

// Mine finds the rules the stored runs support.
//
// A confidence threshold alone is not enough: with hundreds of modifiers
// there are hundreds of thousands of candidate rules, and over five runs a
// coincidence reaches 100% often. Each rule is therefore tested -- a one-sided
// binomial test of its hits against the consequent's base rate -- and the
// whole family of tests is held to a false discovery rate (Benjamini-
// Hochberg), so what survives is what the history actually says.
func Mine(corpus []*store.RunVector, opts Options) ([]Rule, error) {
	opts.defaults()
	n := len(corpus)
	if n < opts.MinRuns {
		return nil, fmt.Errorf("only %d stored run(s): association rules need at least %d before "+
			"\"usually\" means anything", n, opts.MinRuns)
	}
	byKey := map[string]*item{}
	for r, run := range corpus {
		for key, d := range run.Degrees {
			it := byKey[key]
			if it == nil {
				it = &item{key: key, classifier: classifierOf(key), present: newBits(n), decided: newBits(n)}
				byKey[key] = it
			}
			it.decided.set(r)
			if d >= opts.Present {
				it.present.set(r)
			}
		}
	}
	// Left sides need support. A consequent has to be absent somewhere, or
	// nothing could break it, and rare enough that the minimum lift is
	// reachable at all: lift is confidence over the base rate, and
	// confidence cannot exceed 1.
	var lhs, rhs []*item
	for _, it := range byKey {
		p, dec := it.present.count(), it.decided.count()
		if p >= opts.MinSupport {
			lhs = append(lhs, it)
		}
		if p > 0 && p < dec && float64(p)/float64(dec) <= 1/opts.MinLift {
			rhs = append(rhs, it)
		}
	}
	byName := func(xs []*item) {
		sort.Slice(xs, func(i, j int) bool { return xs[i].key < xs[j].key })
	}
	byName(lhs)
	byName(rhs)

	type cand struct {
		rule Rule
		p    float64
	}
	var cands []cand
	tests := 0
	// score tests one left side against one consequent.
	score := func(left bits, then *item) (conf float64, sup int) {
		sup = countAnd(left, then.decided)
		if sup == 0 {
			return 0, 0
		}
		return float64(countAnd(left, then.present)) / float64(sup), sup
	}
	consider := func(ifs []string, left bits, then *item) {
		conf, sup := score(left, then)
		if sup < opts.MinSupport {
			return
		}
		tests++
		prior := float64(then.present.count()) / float64(then.decided.count())
		lift := conf / math.Max(prior, 1e-12)
		if conf < opts.MinConfidence || lift < opts.MinLift {
			return
		}
		hits := int(math.Round(conf * float64(sup)))
		cands = append(cands, cand{
			rule: Rule{If: ifs, Then: then.key, Support: sup, Confidence: conf, Lift: lift},
			p:    binomTail(sup, hits, prior),
		})
	}

	// Single-modifier rules, and for each consequent the left sides that
	// lean towards it without predicting it alone: the only halves a pair
	// rule can usefully be built from.
	const maxHalves = 40
	halves := map[string][]*item{}
	for _, c := range rhs {
		type lean struct {
			it   *item
			conf float64
		}
		var leans []lean
		for _, a := range lhs {
			if a.classifier == c.classifier {
				continue // sibling bands imply each other by construction
			}
			conf, sup := score(a.present, c)
			if sup < opts.MinSupport {
				continue
			}
			if conf >= opts.MinConfidence {
				consider([]string{a.key}, a.present, c)
			} else if conf >= 0.5 {
				leans = append(leans, lean{a, conf})
			}
		}
		sort.SliceStable(leans, func(i, j int) bool { return leans[i].conf > leans[j].conf })
		if len(leans) > maxHalves {
			leans = leans[:maxHalves]
		}
		for _, l := range leans {
			halves[c.key] = append(halves[c.key], l.it)
		}
	}
	for _, c := range rhs {
		hs := halves[c.key]
		byName(hs)
		for i, a := range hs {
			for _, b := range hs[i+1:] {
				if a.classifier == b.classifier {
					continue
				}
				both := a.present.and(b.present)
				if both.count() < opts.MinSupport {
					continue
				}
				consider([]string{a.key, b.key}, both, c)
			}
		}
	}

	// Benjamini-Hochberg over every rule tested, not just the ones that
	// passed the thresholds: the tests that failed were made all the same.
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].p < cands[j].p })
	keep := 0
	for k, c := range cands {
		if c.p <= float64(k+1)/float64(tests)*opts.FDR {
			keep = k + 1
		}
	}
	rules := make([]Rule, 0, keep)
	for _, c := range cands[:keep] {
		rules = append(rules, c.rule)
	}
	sort.SliceStable(rules, func(i, j int) bool {
		if rules[i].Confidence != rules[j].Confidence {
			return rules[i].Confidence > rules[j].Confidence
		}
		if rules[i].Support != rules[j].Support {
			return rules[i].Support > rules[j].Support
		}
		return rules[i].String() < rules[j].String()
	})
	return rules, nil
}

// binomTail is P(X >= k) for X ~ Binomial(n, p): how likely this many hits
// would be if the left side said nothing about the consequent.
func binomTail(n, k int, p float64) float64 {
	if k <= 0 {
		return 1
	}
	if p <= 0 {
		return 0
	}
	if p >= 1 {
		return 1
	}
	lgN, _ := math.Lgamma(float64(n + 1))
	sum := 0.0
	for i := k; i <= n; i++ {
		lgI, _ := math.Lgamma(float64(i + 1))
		lgR, _ := math.Lgamma(float64(n - i + 1))
		sum += math.Exp(lgN - lgI - lgR + float64(i)*math.Log(p) + float64(n-i)*math.Log1p(-p))
	}
	return math.Min(1, sum)
}

// Check reports the rules a problem's degrees break, strongest first, at
// most one per missing consequent.
func Check(rules []Rule, degrees map[string]float64, from string, opts Options) []Violation {
	opts.defaults()
	best := map[string]Violation{}
	for _, r := range rules {
		c, decided := degrees[r.Then]
		// Undecided is not missing: the capture may simply not hold it.
		if !decided || c > opts.Absent {
			continue
		}
		lhs := 1.0
		for _, k := range r.If {
			lhs = math.Min(lhs, degrees[k])
		}
		if lhs < opts.Present {
			continue
		}
		v := Violation{Rule: r, Degree: c, Strength: lhs * (1 - c) * r.Confidence, From: from}
		if old, ok := best[r.Then]; !ok || v.Strength > old.Strength {
			best[r.Then] = v
		}
	}
	out := make([]Violation, 0, len(best))
	for _, v := range best {
		out = append(out, v)
	}
	Sort(out)
	if len(out) > opts.Max {
		out = out[:opts.Max]
	}
	return out
}

// Sort orders violations strongest first.
func Sort(vs []Violation) {
	sort.SliceStable(vs, func(i, j int) bool {
		if vs[i].Strength != vs[j].Strength {
			return vs[i].Strength > vs[j].Strength
		}
		return vs[i].Rule.Then < vs[j].Rule.Then
	})
}

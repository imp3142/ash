// Package cluster implements ASH stage #3: clusters over classifiers, and the
// matching of a new problem against them.
//
// A cluster is a *minimal set of classifiers that forms a logical entity* --
// "IO saturation together with a thread pile-up and idle CPU" is one shape a
// problem takes, and naming it is what lets an unseen collection be recognised
// as another instance of it.
//
// Membership is fuzzy and many-to-many on purpose. A new problem does not
// belong to one cluster; it belongs 63% to one, 98% to another and 2% to a
// third, and the useful answer is that whole profile rather than an argmax.
// Two numbers come back for each cluster:
//
//   - membership: how well the cluster's shape fits, computed with a t-norm
//     over its members, so a cluster is at most as strong as its weakest
//     required part.
//   - confidence: how much of the cluster could actually be evaluated. A
//     cluster whose members rest on classifiers that did not apply to this
//     collection scores a high membership on thin evidence, and saying so is
//     the difference between an answer and a guess.
package cluster

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
)

// Aggregate is how a cluster combines its members' degrees.
type Aggregate string

const (
	// AggWeightedMin is the default: min over 1-w(1-mu). With every weight at
	// 1 it is the Godel t-norm, so one absent member sinks the cluster --
	// which is what "minimal set" means. A lower weight softens that member's
	// veto without letting it vote on its own.
	AggWeightedMin Aggregate = "weighted_min"
	// AggMin is the plain Godel t-norm, ignoring weights.
	AggMin Aggregate = "min"
	// AggProduct is the algebraic t-norm: every weak member dilutes the whole,
	// which suits a cluster of independent symptoms.
	AggProduct Aggregate = "product"
	// AggLukasiewicz is max(0, sum(mu) - (n-1)): the strictest of the three
	// standard t-norms.
	AggLukasiewicz Aggregate = "lukasiewicz"
	// AggWeightedMean is tolerant -- a partial match still scores. Use it for
	// a cluster that is a family of symptoms rather than a conjunction.
	AggWeightedMean Aggregate = "weighted_mean"
)

// Member is one classifier modifier a cluster is built from.
type Member struct {
	// Classifier and Modifier name a degree, e.g. saturation.storage/severe.
	Classifier string `json:"classifier"`
	Modifier   string `json:"modifier"`
	// Or lists alternative modifiers of the same classifier, combined with a
	// t-conorm (max). Severity bands are alternatives, not conjuncts: a
	// cluster that only accepts "severe" cannot recognise a moderate instance
	// of the same shape, which is the wrong answer -- it is the same problem,
	// less far along.
	Or []string `json:"or,omitempty"`
	// Weight scales how much this member can veto the cluster. 1 by default.
	Weight float64 `json:"weight,omitempty"`
	// Required members must be present and above Min, or the cluster scores
	// zero. This is how a cluster says "without this it is not this problem".
	Required bool `json:"required,omitempty"`
	// Min is the floor a required member must clear (default 0.05).
	Min float64 `json:"min,omitempty"`
	Doc string  `json:"doc,omitempty"`
}

func (m *Member) key() string { return m.Classifier + "." + m.Modifier }

// keys lists every modifier this member accepts, primary first.
func (m *Member) keys() []string {
	out := []string{m.key()}
	for _, alt := range m.Or {
		out = append(out, m.Classifier+"."+alt)
	}
	return out
}

// degree reads the member's strength from a vector: the strongest of the
// modifiers it accepts. ok is false only when none of them was decided.
func (m *Member) degree(v Vector) (float64, bool) {
	best, ok := 0.0, false
	for _, k := range m.keys() {
		if d, present := v.Degrees[k]; present {
			ok = true
			if d > best {
				best = d
			}
		}
	}
	return best, ok
}

func (m *Member) weight() float64 {
	if m.Weight <= 0 {
		return 1
	}
	return math.Min(1, m.Weight)
}

// Cluster is one named shape a problem takes.
type Cluster struct {
	Name  string   `json:"name"`
	Title string   `json:"title"`
	Doc   string   `json:"doc,omitempty"`
	Tags  []string `json:"tags,omitempty"`
	// Kind separates what is wrong from what is merely true. A "symptom"
	// cluster describes the server misbehaving and scores by degree, so a
	// worse case scores higher. A "context" cluster states a fact about the
	// configuration -- the kernel is untuned, the version is out of support,
	// accounts have no password -- and such a fact is either so or not so,
	// which means it scores 100% whenever it holds. Ranking the two together
	// puts every binary fact above every graded symptom, so they are reported
	// separately. Empty means "symptom".
	Kind string `json:"kind,omitempty"`
	// Members are the classifiers that together make this cluster.
	Members []Member `json:"members"`
	// Excludes are modifiers whose presence argues against the cluster. Each
	// one scales the membership down by (1 - its degree).
	Excludes  []Member  `json:"excludes,omitempty"`
	Aggregate Aggregate `json:"aggregate,omitempty"`
	// Decisive marks a cluster whose required members settle the matter on
	// their own -- an OOM kill or reported page corruption is the finding,
	// not a hint. It suppresses the validator's warning about a cluster that
	// clears the cut-off with no supporting evidence, and saying so
	// explicitly is the point: for every other cluster that is a mistake.
	Decisive bool `json:"decisive,omitempty"`
	// Discovered marks a cluster proposed from stored history rather than
	// written by hand, and records what it was derived from.
	Discovered *Provenance `json:"discovered,omitempty"`

	Pack string `json:"-"`
	// gate is how required members are enforced; see Gate. Set for the whole
	// registry, never per cluster, so that two clusters' degrees stay
	// comparable.
	gate Gate
}

// Gate is how a required member's floor is enforced.
type Gate string

const (
	// GateHard vetoes the cluster below the floor and lets it score fully
	// above it. It is a step: a required member at 0.049 scores the cluster 0
	// and at 0.051 can let it score 0.9, so noise in one classifier flips the
	// whole cluster.
	GateHard Gate = "hard"
	// GateSoft keeps the veto below the floor but ramps the cluster in above
	// it: the degree is scaled by (mu - floor) / (full - floor) until the
	// member reaches full (SoftGateFull, or floor + 0.25 when the floor is
	// higher). A required member that is barely present then makes a weak
	// cluster rather than a strong one.
	GateSoft Gate = "soft"
)

// SoftGateFull is the degree at which a required member stops holding its
// cluster back under GateSoft.
const SoftGateFull = 0.5

// ParseGate reads a gate name; empty is GateHard.
func ParseGate(s string) (Gate, error) {
	switch Gate(strings.ToLower(s)) {
	case "", GateHard:
		return GateHard, nil
	case GateSoft:
		return GateSoft, nil
	}
	return "", fmt.Errorf("unknown gate %q: want hard or soft", s)
}

// ramp is the soft gate's factor for a required member at mu with floor f.
func ramp(mu, f float64) float64 {
	full := math.Min(1, math.Max(SoftGateFull, f+0.25))
	if full <= f {
		return 1
	}
	return clamp01((mu - f) / (full - f))
}

// Provenance records how a discovered cluster came about, so a human curating
// it can see what the data actually said.
type Provenance struct {
	Method  string   `json:"method"`
	Runs    int      `json:"runs"`
	Tickets []string `json:"tickets,omitempty"`
	Medoid  string   `json:"medoid,omitempty"`
	Note    string   `json:"note,omitempty"`
}

func (c *Cluster) agg() Aggregate {
	if c.Aggregate == "" {
		return AggWeightedMin
	}
	return c.Aggregate
}

// IsContext reports whether this cluster states a standing fact rather than a
// symptom. See Kind.
func (c *Cluster) IsContext() bool { return strings.EqualFold(c.Kind, "context") }

func (c *Cluster) HasTag(t string) bool {
	for _, x := range c.Tags {
		if strings.EqualFold(x, t) {
			return true
		}
	}
	return false
}

// Pack is one clusters/*.json file.
type Pack struct {
	Pack        string     `json:"pack"`
	Description string     `json:"description,omitempty"`
	Clusters    []*Cluster `json:"clusters"`
}

// Registry holds the loaded clusters.
type Registry struct {
	byName map[string]*Cluster
	order  []*Cluster
	Packs  []string
	gate   Gate
}

// SetGate sets how every cluster, loaded or still to be loaded, enforces its
// required members.
func (reg *Registry) SetGate(g Gate) {
	reg.gate = g
	for _, c := range reg.order {
		c.gate = g
	}
}

// Gate reports the registry's gate.
func (reg *Registry) Gate() Gate {
	if reg.gate == "" {
		return GateHard
	}
	return reg.gate
}

func NewRegistry() *Registry { return &Registry{byName: map[string]*Cluster{}} }

func (reg *Registry) Add(c *Cluster) error {
	if c.Name == "" {
		return fmt.Errorf("cluster with no name in pack %q", c.Pack)
	}
	if len(c.Members) == 0 {
		return fmt.Errorf("cluster %q has no members", c.Name)
	}
	if prev, dup := reg.byName[c.Name]; dup {
		return fmt.Errorf("cluster %q declared twice (packs %q and %q)", c.Name, prev.Pack, c.Pack)
	}
	c.gate = reg.gate
	reg.byName[c.Name] = c
	reg.order = append(reg.order, c)
	return nil
}

func (reg *Registry) Get(name string) (*Cluster, bool) {
	c, ok := reg.byName[name]
	return c, ok
}

func (reg *Registry) All() []*Cluster { return reg.order }
func (reg *Registry) Len() int        { return len(reg.order) }

// LoadPack parses one cluster pack.
func (reg *Registry) LoadPack(name string, data []byte) error {
	var p Pack
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if p.Pack == "" {
		p.Pack = strings.TrimSuffix(name, ".json")
	}
	for _, c := range p.Clusters {
		c.Pack = p.Pack
		if err := reg.Add(c); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	reg.Packs = append(reg.Packs, p.Pack)
	sort.Strings(reg.Packs)
	return nil
}

// ---------------------------------------------------------------------------
// membership
// ---------------------------------------------------------------------------

// MemberScore is one member's contribution, kept so that a membership can
// always be explained rather than just asserted.
type MemberScore struct {
	Key      string  `json:"key"`
	Degree   float64 `json:"degree"`
	Weight   float64 `json:"weight"`
	Required bool    `json:"required,omitempty"`
	// Min is a required member's floor, so the score can be recomputed from
	// the membership alone.
	Min       float64 `json:"min,omitempty"`
	Supported bool    `json:"supported"` // was the classifier decided at all?
	Reason    string  `json:"reason,omitempty"`
}

// Membership is how well one cluster fits one problem.
type Membership struct {
	Cluster string   `json:"cluster"`
	Title   string   `json:"title"`
	Tags    []string `json:"tags,omitempty"`
	// Context mirrors the cluster's Kind: a standing fact, not a symptom.
	Context bool `json:"context,omitempty"`
	// Aggregate is how the members were combined and Gate how the required
	// members were enforced ("soft" only; empty is hard): with them and the
	// members, the degree can be recomputed by anyone reading it.
	Aggregate  string        `json:"aggregate,omitempty"`
	Gate       string        `json:"gate,omitempty"`
	Degree     float64       `json:"degree"`     // 0..1: the "63% of Cluster A"
	Confidence float64       `json:"confidence"` // 0..1: how much of it was evaluable
	Support    float64       `json:"support"`    // share of member weight evaluated
	Vetoed     string        `json:"vetoed,omitempty"`
	Members    []MemberScore `json:"members,omitempty"`
	Excluded   []MemberScore `json:"excluded,omitempty"`
}

// Vector is a problem's classifier degrees. A key absent from Degrees was
// never established; a key present with value 0 was evaluated and came out
// zero. Confidence is per classifier name.
type Vector struct {
	Degrees    map[string]float64
	Confidence map[string]float64
}

// Evaluate scores one cluster against one vector.
func (c *Cluster) Evaluate(v Vector) Membership {
	m := Membership{Cluster: c.Name, Title: c.Title, Tags: c.Tags, Context: c.IsContext(), Aggregate: string(c.agg())}
	if c.gate == GateSoft {
		m.Gate = string(GateSoft)
	}

	var mus, weights []float64
	var totalWeight, supportedWeight, confSum float64
	confN := 0
	gateFactor := 1.0

	for i := range c.Members {
		mem := &c.Members[i]
		w := mem.weight()
		totalWeight += w
		deg, ok := mem.degree(v)
		score := MemberScore{Key: strings.Join(mem.keys(), "|"), Weight: w, Required: mem.Required, Supported: ok}
		if !ok {
			score.Reason = "classifier not decided for this collection"
			m.Members = append(m.Members, score)
			if mem.Required {
				// A required member that could not even be evaluated is not a
				// zero, it is an unanswered question -- and a cluster that
				// hinges on an unanswered question must not claim a fit.
				m.Vetoed = mem.key() + " could not be evaluated"
				m.Degree, m.Confidence = 0, 0
				return m
			}
			continue
		}
		score.Degree = deg
		m.Members = append(m.Members, score)
		supportedWeight += w
		if cf, ok := v.Confidence[mem.Classifier]; ok {
			confSum += cf
			confN++
		}
		if mem.Required {
			floor := mem.Min
			if floor <= 0 {
				floor = 0.05
			}
			m.Members[len(m.Members)-1].Min = floor
			if deg < floor {
				m.Vetoed = fmt.Sprintf("%s = %.2f is below its required %.2f", mem.key(), deg, floor)
				m.Degree = 0
				m.Support = supportedWeight / math.Max(totalWeight, 1e-12)
				m.Confidence = 0
				return m
			}
			if c.gate == GateSoft {
				gateFactor = math.Min(gateFactor, ramp(deg, floor))
			}
		}
		mus = append(mus, deg)
		weights = append(weights, w)
	}

	if len(mus) == 0 {
		m.Vetoed = "none of the cluster's classifiers were decided"
		return m
	}

	deg := aggregate(c.agg(), mus, weights) * gateFactor

	// Excludes argue against the cluster: each scales the result down.
	for i := range c.Excludes {
		ex := &c.Excludes[i]
		d, ok := ex.degree(v)
		sc := MemberScore{Key: strings.Join(ex.keys(), "|"), Degree: d, Weight: ex.weight(), Supported: ok}
		if !ok {
			sc.Reason = "not decided"
		} else {
			deg *= 1 - ex.weight()*d
		}
		m.Excluded = append(m.Excluded, sc)
	}

	m.Degree = clamp01(deg)
	m.Support = supportedWeight / math.Max(totalWeight, 1e-12)
	meanConf := 1.0
	if confN > 0 {
		meanConf = confSum / float64(confN)
	}
	// Confidence is the evidence behind the number, not the number itself:
	// how much of the cluster was evaluable, times how well-sampled those
	// classifiers were.
	m.Confidence = clamp01(m.Support * meanConf)
	return m
}

func aggregate(a Aggregate, mus, weights []float64) float64 {
	switch a {
	case AggMin:
		out := 1.0
		for _, x := range mus {
			out = math.Min(out, x)
		}
		return out
	case AggProduct:
		out := 1.0
		for i, x := range mus {
			// A weight below 1 lifts the factor towards 1, so a soft member
			// dilutes less.
			out *= 1 - weights[i]*(1-x)
		}
		return out
	case AggLukasiewicz:
		sum := 0.0
		for _, x := range mus {
			sum += x
		}
		return math.Max(0, sum-float64(len(mus)-1))
	case AggWeightedMean:
		var num, den float64
		for i, x := range mus {
			num += weights[i] * x
			den += weights[i]
		}
		if den == 0 {
			return 0
		}
		return num / den
	default: // AggWeightedMin
		out := 1.0
		for i, x := range mus {
			out = math.Min(out, 1-weights[i]*(1-x))
		}
		return out
	}
}

func clamp01(f float64) float64 {
	if math.IsNaN(f) {
		return 0
	}
	return math.Min(1, math.Max(0, f))
}

// EvaluateAll scores every cluster, strongest first.
func (reg *Registry) EvaluateAll(v Vector) []Membership {
	out := make([]Membership, 0, reg.Len())
	for _, c := range reg.All() {
		out = append(out, c.Evaluate(v))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Degree != out[j].Degree {
			return out[i].Degree > out[j].Degree
		}
		return out[i].Cluster < out[j].Cluster
	})
	return out
}

// Floor is the degree a cluster scores when its required members are fully
// satisfied and every other member is present but zero.
//
// It is worth knowing because weighted_min has a trap in it: an unsatisfied
// member with weight w contributes 1-w, so the floor is 1 minus the largest
// supporting weight. A cluster whose strongest supporting member carries
// weight 0.6 scores 0.40 on its required members alone -- exactly the default
// cut-off -- and so appears as a match on every collection where the
// precondition happens to hold. That is how a configuration fact gets mistaken
// for a problem.
func (c *Cluster) Floor() float64 {
	v := Vector{Degrees: map[string]float64{}, Confidence: map[string]float64{}}
	set := func(m *Member, deg float64) {
		for _, k := range m.keys() {
			v.Degrees[k] = deg
		}
		v.Confidence[m.Classifier] = 1
	}
	for i := range c.Members {
		m := &c.Members[i]
		if m.Required {
			set(m, 1)
			continue
		}
		set(m, 0)
	}
	for i := range c.Excludes {
		set(&c.Excludes[i], 0)
	}
	return c.Evaluate(v).Degree
}

// Keys lists every classifier modifier the registry refers to, which is the
// set a collection has to be able to decide for clustering to work at all.
func (reg *Registry) Keys() []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range reg.All() {
		for i := range c.Members {
			for _, k := range c.Members[i].keys() {
				if !seen[k] {
					seen[k] = true
					out = append(out, k)
				}
			}
		}
		for i := range c.Excludes {
			for _, k := range c.Excludes[i].keys() {
				if !seen[k] {
					seen[k] = true
					out = append(out, k)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

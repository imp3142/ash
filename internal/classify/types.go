// Package classify implements ASH stage #2: classifiers, the higher-level
// abstraction over extracted features.
//
// A classifier is a named *dimension* with graded *modifiers*, not a flag.
// "CPU Usage" is one classifier whose modifiers are idle / low / moderate /
// high / saturated on one axis and steady / fluctuating / rising / spiky on
// another, so a problem can be "high and fluctuating" at once. Modifier
// membership is a degree in [0,1], which is what stage #3 clustering and the
// stage #4 t-norms consume.
//
// Everything a classifier needs is declared in JSON under classifiers/:
//
//   - `metric` is an expression over features, so normalisation is explicit.
//     Load average is only meaningful per CPU, so the metric is written
//     `{os.load.1m} / {os.cpu.virtual}` rather than the raw load.
//   - a `bands` group turns that metric into fuzzy levels with trapezoid
//     membership functions.
//   - an `algo` group runs a named algorithm over the metric series or over
//     the instances of a feature, for the classifications that are procedures
//     rather than thresholds: trend, variability, bimodality, changepoint,
//     imbalance, scalability, correlation-based attribution.
//   - a `match` group maps a string or enum feature onto modifiers.
//   - `rules` and `fuzzy` groups are written as expressions, and those may
//     reference other classifiers' memberships, so a composite classifier
//     such as "IO Saturation" is one line of fuzzy logic over its parts.
package classify

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
)

// GroupType is how a group turns evidence into modifier degrees.
type GroupType string

const (
	// TypeBands maps a scalar onto trapezoid fuzzy sets. The default.
	TypeBands GroupType = "bands"
	// TypeAlgo runs a named algorithm (see algo.go).
	TypeAlgo GroupType = "algo"
	// TypeMatch maps a string/enum/set feature onto modifiers by regex.
	TypeMatch GroupType = "match"
	// TypeRules gives each modifier a crisp predicate expression.
	TypeRules GroupType = "rules"
	// TypeFuzzy gives each modifier an expression whose value *is* the degree,
	// clamped to [0,1]. This is where t-norms over other classifiers live.
	TypeFuzzy GroupType = "fuzzy"
)

// Modifier is one member of a group: "high", "fluctuating", "read_heavy".
type Modifier struct {
	Name string `json:"name"`
	Doc  string `json:"doc,omitempty"`

	// Membership shapes for a bands group. Exactly one is used.
	//   "up":   [a, b]          0 below a, 1 above b
	//   "down": [a, b]          1 below a, 0 above b
	//   "band": [a, b, c, d]    trapezoid
	//   "at":   [a, b, c]       triangle, peak at b
	//   "eq":   v               crisp equality
	Up   []float64 `json:"up,omitempty"`
	Down []float64 `json:"down,omitempty"`
	Band []float64 `json:"band,omitempty"`
	At   []float64 `json:"at,omitempty"`
	Eq   *float64  `json:"eq,omitempty"`

	// When is the predicate (rules) or the degree expression (fuzzy). The
	// classifier's metric is in scope as {m}, and its group scalar as {x}.
	When string `json:"when,omitempty"`

	// Match is the regex list for a match group.
	Match []string `json:"match,omitempty"`

	// Complement makes this modifier the negation of everything else in its
	// group: 1 minus the strongest other degree. It is how a composite's
	// "none" stays consistent with its own findings.
	//
	// Writing that negation out by hand does not work. A composite's "none"
	// then enumerates its own evidence a second time, and the two lists drift
	// -- which is how "saturation.locking: none=1.00 severe=0.80" happens,
	// each modifier reading a different subset. A complement cannot disagree
	// with its siblings because it is defined from them.
	Complement bool `json:"complement,omitempty"`
}

// Candidate is one option a correlate group weighs.
type Candidate struct {
	Name    string `json:"name"`
	Feature string `json:"feature"`
	Doc     string `json:"doc,omitempty"`
}

// Group is one axis of a classifier.
type Group struct {
	Name string    `json:"name"`
	Type GroupType `json:"type,omitempty"`
	Doc  string    `json:"doc,omitempty"`

	// Of reduces the metric series to the scalar the group classifies on:
	// avg (default), max, min, p95, last, slope, delta, ... any accessor.
	Of string `json:"of,omitempty"`

	// Algo names the procedure for an algo group.
	Algo string `json:"algo,omitempty"`
	// Over is the instanced feature an imbalance group compares across.
	Over string `json:"over,omitempty"`
	// X and Y are the two features a scalability group relates.
	X string `json:"x,omitempty"`
	Y string `json:"y,omitempty"`
	// Threshold parameterises duty_cycle and outlier tests.
	Threshold *float64 `json:"threshold,omitempty"`
	// Candidates are the options a correlate group ranks.
	Candidates []Candidate `json:"candidates,omitempty"`
	// On is what a correlate group correlates: "levels" (the default) or
	// "changes", the first differences, which takes shared drift out.
	On string `json:"on,omitempty"`
	// MaxLag lets a correlate group search for a lead or lag of up to this
	// many samples: a cause moves before its effect.
	MaxLag int `json:"max_lag,omitempty"`

	// From is the feature a match group reads.
	From string `json:"from,omitempty"`

	Modifiers []Modifier `json:"modifiers,omitempty"`
}

func (g *Group) kind() GroupType {
	if g.Type != "" {
		return g.Type
	}
	if g.Algo != "" {
		return TypeAlgo
	}
	if g.From != "" {
		return TypeMatch
	}
	return TypeBands
}

// Classifier is one declared dimension.
type Classifier struct {
	Name  string   `json:"name"`
	Title string   `json:"title"`
	Doc   string   `json:"doc,omitempty"`
	Tags  []string `json:"tags,omitempty"`

	// Metric is an expression over features. It may be a series or a scalar.
	// Optional: a classifier whose groups are all match/rules needs no metric.
	Metric string `json:"metric,omitempty"`
	Unit   string `json:"unit,omitempty"`

	// AppliesWhen gates the classifier. A non-zero value means it applies; a
	// zero means "not applicable", which is reported distinctly from
	// "unknown" so a missing Galera metric on a standalone server is never
	// mistaken for a healthy one.
	AppliesWhen string `json:"applies_when,omitempty"`
	// Requires lists extra feature selectors that must resolve, beyond those
	// the expressions already reference.
	Requires []string `json:"requires,omitempty"`

	Groups []Group `json:"groups"`

	Pack string `json:"-"`
}

// Modifiers lists every modifier name, group by group.
func (c *Classifier) Modifiers() []string {
	var out []string
	for _, g := range c.Groups {
		for _, m := range g.Modifiers {
			out = append(out, m.Name)
		}
	}
	return out
}

func (c *Classifier) HasTag(t string) bool {
	for _, x := range c.Tags {
		if strings.EqualFold(x, t) {
			return true
		}
	}
	return false
}

// Pack is one classifiers/*.json file.
type Pack struct {
	Pack        string        `json:"pack"`
	Description string        `json:"description,omitempty"`
	Classifiers []*Classifier `json:"classifiers"`
}

// Registry holds the loaded classifiers.
type Registry struct {
	byName map[string]*Classifier
	order  []*Classifier
	Packs  []string
}

func NewRegistry() *Registry {
	return &Registry{byName: map[string]*Classifier{}}
}

func (reg *Registry) Add(c *Classifier) error {
	if c.Name == "" {
		return fmt.Errorf("classifier with no name in pack %q", c.Pack)
	}
	if len(c.Groups) == 0 {
		return fmt.Errorf("classifier %q has no groups", c.Name)
	}
	if prev, dup := reg.byName[c.Name]; dup {
		return fmt.Errorf("classifier %q declared twice (packs %q and %q)", c.Name, prev.Pack, c.Pack)
	}
	// Modifier names must be unique within a classifier: expressions address
	// them as {@classifier.modifier}, without naming the group.
	seen := map[string]string{}
	for _, g := range c.Groups {
		for _, m := range g.Modifiers {
			if in, dup := seen[m.Name]; dup {
				return fmt.Errorf("classifier %q: modifier %q declared in both group %q and %q",
					c.Name, m.Name, in, g.Name)
			}
			seen[m.Name] = g.Name
		}
	}
	reg.byName[c.Name] = c
	reg.order = append(reg.order, c)
	return nil
}

func (reg *Registry) Get(name string) (*Classifier, bool) {
	c, ok := reg.byName[name]
	return c, ok
}

func (reg *Registry) All() []*Classifier { return reg.order }
func (reg *Registry) Len() int           { return len(reg.order) }

// LoadPack parses one classifier pack.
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
	for _, c := range p.Classifiers {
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
// results
// ---------------------------------------------------------------------------

// Membership is one modifier and how strongly it holds.
type Membership struct {
	Name   string  `json:"name"`
	Degree float64 `json:"degree"`
}

// GroupResult is one axis evaluated.
type GroupResult struct {
	Name       string             `json:"name"`
	Value      *float64           `json:"value,omitempty"` // the scalar classified on
	Unit       string             `json:"unit,omitempty"`
	Top        string             `json:"top,omitempty"`
	TopDegree  float64            `json:"top_degree,omitempty"`
	Modifiers  []Membership       `json:"modifiers,omitempty"`
	Evidence   []string           `json:"evidence,omitempty"`
	Unknown    bool               `json:"unknown,omitempty"`
	Reason     string             `json:"reason,omitempty"`
	Statistics map[string]float64 `json:"statistics,omitempty"`
}

// Result is one classifier evaluated against one collection.
type Result struct {
	Name string `json:"name"`
	// grounded is set when the verdict read something the capture holds.
	grounded   bool
	Title      string        `json:"title"`
	Pack       string        `json:"pack,omitempty"`
	Tags       []string      `json:"tags,omitempty"`
	Unit       string        `json:"unit,omitempty"`
	Samples    int           `json:"samples,omitempty"`
	Groups     []GroupResult `json:"groups,omitempty"`
	Applicable bool          `json:"applicable"`
	Unknown    bool          `json:"unknown,omitempty"`
	Reason     string        `json:"reason,omitempty"`
	Confidence float64       `json:"confidence"`
}

// Degree returns the membership of one modifier, and whether it was evaluated.
func (r *Result) Degree(modifier string) (float64, bool) {
	for _, g := range r.Groups {
		if g.Unknown {
			continue
		}
		for _, m := range g.Modifiers {
			if strings.EqualFold(m.Name, modifier) {
				return m.Degree, true
			}
		}
	}
	return 0, false
}

// DegreeFrom is the membership of "this modifier or any declared after it in
// the same group" -- the graded form of "at least this bad".
//
// Bands in a group are authored from least to most severe and cover their
// range, so their degrees sum to about 1 across the group; summing from one
// band upwards therefore gives the membership of everything at or beyond it.
// The sum is clamped, and the search is scoped to the modifier's own group so
// that a second axis (a peak band, a dynamics modifier) cannot leak in.
func (r *Result) DegreeFrom(modifier string) (float64, bool) {
	for _, g := range r.Groups {
		if g.Unknown {
			continue
		}
		at := -1
		for i, m := range g.Modifiers {
			if strings.EqualFold(m.Name, modifier) {
				at = i
				break
			}
		}
		if at < 0 {
			continue
		}
		sum := 0.0
		for _, m := range g.Modifiers[at:] {
			sum += m.Degree
		}
		return math.Min(1, math.Max(0, sum)), true
	}
	return 0, false
}

// Label renders the result the way a human reads it: "CPU Usage: low, steady".
func (r *Result) Label() string {
	if !r.Applicable {
		return "n/a"
	}
	if r.Unknown {
		return "unknown"
	}
	var parts []string
	for _, g := range r.Groups {
		switch {
		case g.Unknown:
			continue
		case g.Top == "":
			// Every modifier scored zero: the declared bands do not cover
			// this value. Saying so is more useful than saying "unknown",
			// because it points at the pack rather than at the data.
			parts = append(parts, g.Name+":none")
		default:
			parts = append(parts, g.Top)
		}
	}
	if len(parts) == 0 {
		return "unknown"
	}
	return strings.Join(parts, ", ")
}

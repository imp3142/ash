// Package action implements ASH's obvious-actions layer: the things worth
// saying about a collection whether or not a precedent explains it.
//
// Stages #3 and #4 are about resemblance -- this problem looks like that one,
// and that one was solved like so. Some findings need no resemblance at all.
// A writable replica, an account with no password, THP enabled on a database
// host, a datadir at 99% -- each is against a rule Percona Support applies to
// every server, or has one remedy nobody would argue with, and leaving it out
// of a reply because no stored ticket happened to match would be a failure of
// the reply rather than caution.
//
// So an action is evaluated straight off the classifier vector (and, where it
// helps, the cluster memberships), and it reaches the engineer even when
// stage #4 declines: "I can't tell you what went wrong, but these are wrong
// regardless" is still an answer worth giving.
//
// Three kinds are kept apart because they are read differently:
//
//   - a violation is a configuration against good practice. It is true of the
//     server, not of today's incident, and fixing it may not fix anything the
//     customer reported.
//   - a remedy is the dead-clear fix for something the collection shows
//     happening: the evidence and the action are one step apart.
//   - a rule of thumb is established advice that fits this server's
//     circumstances -- innodb_flush_neighbors=0 on flash storage. It is a
//     recommendation with a stated condition and a published source, not a
//     defect, and a reply presents it that way.
package action

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"ash/internal/classify"
	"ash/internal/derive"
	"ash/internal/feature"
)

// Kinds.
const (
	Violation   = "violation"
	Remedy      = "remedy"
	RuleOfThumb = "rule_of_thumb"
)

// Kinds lists the kinds, in the order a reply groups them.
var Kinds = []string{Remedy, Violation, RuleOfThumb}

// Labels is the vocabulary an action's labels come from. It is closed on
// purpose: labels are how a reader filters a list of fifty actions, and a
// free-form list grows a synonym for every author.
var Labels = []string{
	"innodb", "replication", "galera", "connections", "locking", "optimizer",
	"observability", "security", "durability", "consistency", "availability", "version",
	"memory", "storage", "network", "cpu", "kernel", "capacity", "limits",
	"performance", "application", "collection",
}

// IsLabel reports whether l is in the vocabulary.
func IsLabel(l string) bool {
	for _, x := range Labels {
		if x == l {
			return true
		}
	}
	return false
}

// Severities, most urgent first.
var severities = []string{"critical", "high", "medium", "low"}

// SeverityRank orders severities, most urgent first; an unknown one sorts last.
func SeverityRank(s string) int {
	for i, x := range severities {
		if x == s {
			return i
		}
	}
	return len(severities)
}

// Action is one declared obvious action.
type Action struct {
	Name     string `json:"name"`
	Title    string `json:"title"`
	Kind     string `json:"kind"`
	Severity string `json:"severity"`
	// Labels say what the action is about, from the Labels vocabulary; at
	// least one is required.
	Labels []string `json:"labels"`
	// Source is where the advice is published -- required for a rule of
	// thumb, which rests on it, and welcome for any other kind.
	Source string `json:"source,omitempty"`

	// When is a fuzzy expression whose value is the degree to which the
	// action holds, written exactly like a classifier's fuzzy modifier:
	// {@classifier.modifier}, {feature} and, here only, {#cluster.name}.
	When string `json:"when"`
	// AppliesWhen gates the action, as for a classifier. An action that does
	// not apply is not reported at all, which is different from one whose
	// evidence was missing.
	AppliesWhen string `json:"applies_when,omitempty"`
	// Min is the degree at which the action is reported (default 0.5). An
	// obvious action that is only half-true is not obvious.
	Min float64 `json:"min,omitempty"`

	// Do is the action itself, in the engineer's terms.
	Do string `json:"do"`
	// Why is the rule it rests on.
	Why string `json:"why"`
	// Cost says what doing it takes -- a restart, a remount, a change window
	// -- so nobody discovers that by doing it.
	Cost string `json:"cost,omitempty"`
	// Evidence lists what to show beside the action: feature selectors, or
	// classifier references written @classifier or @classifier.modifier.
	Evidence []string `json:"evidence,omitempty"`
	// Supersedes names actions this one makes redundant. When both fire, the
	// superseded one is dropped, so a reply does not say the same thing
	// twice at two strengths.
	Supersedes []string `json:"supersedes,omitempty"`

	Pack string `json:"-"`
}

func (a *Action) min() float64 {
	if a.Min <= 0 {
		return 0.5
	}
	return a.Min
}

// Pack is one actions/*.json file.
type Pack struct {
	Pack        string    `json:"pack"`
	Description string    `json:"description,omitempty"`
	Actions     []*Action `json:"actions"`
}

// Registry holds the loaded actions.
type Registry struct {
	byName map[string]*Action
	order  []*Action
	Packs  []string
}

func NewRegistry() *Registry { return &Registry{byName: map[string]*Action{}} }

func (reg *Registry) Add(a *Action) error {
	if a.Name == "" {
		return fmt.Errorf("action with no name in pack %q", a.Pack)
	}
	if prev, dup := reg.byName[a.Name]; dup {
		return fmt.Errorf("action %q declared twice (packs %q and %q)", a.Name, prev.Pack, a.Pack)
	}
	reg.byName[a.Name] = a
	reg.order = append(reg.order, a)
	return nil
}

func (reg *Registry) Get(name string) (*Action, bool) {
	a, ok := reg.byName[name]
	return a, ok
}

func (reg *Registry) All() []*Action { return reg.order }
func (reg *Registry) Len() int       { return len(reg.order) }

// LoadPack parses one pack file.
func (reg *Registry) LoadPack(name string, data []byte) error {
	var p Pack
	if err := json.Unmarshal(data, &p); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if p.Pack == "" {
		p.Pack = strings.TrimSuffix(name, ".json")
	}
	for _, a := range p.Actions {
		a.Pack = p.Pack
		if err := reg.Add(a); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	reg.Packs = append(reg.Packs, p.Pack)
	return nil
}

// ---------------------------------------------------------------------------

// Shown is one piece of evidence rendered for a person.
type Shown struct {
	Ref   string `json:"ref"`
	Value string `json:"value"`
}

// Result is one action evaluated against one collection.
type Result struct {
	Name     string   `json:"name"`
	Title    string   `json:"title"`
	Kind     string   `json:"kind"`
	Severity string   `json:"severity"`
	Labels   []string `json:"labels,omitempty"`
	Source   string   `json:"source,omitempty"`
	Degree   float64  `json:"degree"`
	// Fired means the degree reached the action's threshold and nothing
	// superseded it.
	Fired        bool    `json:"fired"`
	Unknown      bool    `json:"unknown,omitempty"`
	Reason       string  `json:"reason,omitempty"`
	SupersededBy string  `json:"superseded_by,omitempty"`
	Do           string  `json:"do,omitempty"`
	Why          string  `json:"why,omitempty"`
	Cost         string  `json:"cost,omitempty"`
	Evidence     []Shown `json:"evidence,omitempty"`
	Pack         string  `json:"pack,omitempty"`
	// Capture names the capture the action was evaluated on, when a problem
	// has several.
	Capture string `json:"capture,omitempty"`
}

// Evaluate runs every action. ce supplies the features and the classifier
// memberships; clusters maps cluster names to their degrees and may be nil.
// Results come back fired first, most severe first.
func Evaluate(reg *Registry, ce *classify.Engine, clusters map[string]float64) []*Result {
	vars := map[string]derive.Val{}
	for name, d := range clusters {
		vars["#"+name] = derive.Scalar(d)
	}
	var out []*Result
	byName := map[string]*Result{}
	for _, a := range reg.All() {
		r := evaluate(a, ce, vars)
		if r == nil {
			continue
		}
		out = append(out, r)
		byName[a.Name] = r
	}
	for _, a := range reg.All() {
		r := byName[a.Name]
		if r == nil || !r.Fired {
			continue
		}
		for _, s := range a.Supersedes {
			if weaker := byName[s]; weaker != nil && weaker.Fired {
				weaker.Fired, weaker.SupersededBy = false, a.Name
			}
		}
	}
	Sort(out)
	return out
}

// Sort orders results the way they are reported: fired first, then most
// severe, then strongest.
func Sort(rs []*Result) {
	sort.SliceStable(rs, func(i, j int) bool {
		a, b := rs[i], rs[j]
		if a.Fired != b.Fired {
			return a.Fired
		}
		if ra, rb := SeverityRank(a.Severity), SeverityRank(b.Severity); ra != rb {
			return ra < rb
		}
		return a.Degree > b.Degree
	})
}

// Fired keeps only the actions to report.
func Fired(rs []*Result) []*Result {
	var out []*Result
	for _, r := range rs {
		if r.Fired {
			out = append(out, r)
		}
	}
	return out
}

// evaluate returns nil for an action that does not apply.
func evaluate(a *Action, ce *classify.Engine, vars map[string]derive.Val) *Result {
	r := &Result{Name: a.Name, Title: a.Title, Kind: a.Kind, Severity: a.Severity,
		Labels: a.Labels, Source: a.Source, Do: a.Do, Why: a.Why, Cost: a.Cost, Pack: a.Pack}
	res := ce.Res
	if a.AppliesWhen != "" {
		v, err := res.EvalWith(a.AppliesWhen, vars)
		if err != nil || v.Missing {
			return nil
		}
		if f, err := v.ScalarOr(res.Interval, "max"); err != nil || f == 0 {
			return nil
		}
	}
	v, err := res.EvalWith(a.When, vars)
	switch {
	case err != nil:
		r.Unknown, r.Reason = true, "when: "+err.Error()
		return r
	case v.Missing:
		r.Unknown, r.Reason = true, v.Note
		return r
	}
	f, err := v.ScalarOr(res.Interval, "avg")
	if err != nil || math.IsNaN(f) {
		r.Unknown, r.Reason = true, "when did not reduce to a number"
		return r
	}
	r.Degree = math.Min(1, math.Max(0, f))
	r.Fired = r.Degree >= a.min()
	if r.Fired {
		r.Evidence = evidence(a, ce)
	}
	return r
}

// evidence renders the values an action names, skipping any that are missing:
// a reply should quote what was measured, not what was not.
func evidence(a *Action, ce *classify.Engine) []Shown {
	var out []Shown
	for _, ref := range a.Evidence {
		if s := show(ref, ce); s != "" {
			out = append(out, Shown{Ref: ref, Value: s})
		}
	}
	return out
}

func show(ref string, ce *classify.Engine) string {
	if strings.HasPrefix(ref, "@") {
		name := strings.TrimPrefix(ref, "@")
		if c, ok := ce.Reg.Get(name); ok {
			r := ce.Evaluate(c)
			if !r.Applicable || r.Unknown {
				return ""
			}
			return r.Label()
		}
		v, err := ce.Res.Eval("{" + ref + "}")
		if err != nil || v.Missing {
			return ""
		}
		return fmt.Sprintf("%.2f", v.Num)
	}
	vals, err := ce.Res.Resolve(ref)
	if err != nil {
		return ""
	}
	var present []*feature.Value
	for _, v := range vals {
		if !v.Missing {
			present = append(present, v)
		}
	}
	// An instanced feature is shown worst first and cut short: the fullest
	// filesystem is the evidence, the other twelve are not.
	sort.SliceStable(present, func(i, j int) bool { return magnitude(present[i]) > magnitude(present[j]) })
	const most = 3
	var parts []string
	for i, v := range present {
		if i == most {
			parts = append(parts, fmt.Sprintf("(+%d more)", len(present)-most))
			break
		}
		s := Render(v)
		if v.Instance != "" {
			s = v.Instance + "=" + s
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ", ")
}

func magnitude(v *feature.Value) float64 {
	if v.Type == feature.TypeSeries && len(v.Points) > 0 {
		sum := 0.0
		for _, p := range v.Points {
			sum += p.V
		}
		return sum / float64(len(v.Points))
	}
	return v.Num
}

// Render formats a feature value for a person: bytes in binary units, series
// as their mean, everything else as the feature itself prints.
func Render(v *feature.Value) string {
	switch v.Type {
	case feature.TypeNumeric:
		if isBytes(v) {
			return bytesHuman(v.Num)
		}
		if v.Unit != "" {
			return trim(v.Num) + " " + v.Unit
		}
		return trim(v.Num)
	case feature.TypeSeries:
		if len(v.Points) == 0 {
			return ""
		}
		sum := 0.0
		for _, p := range v.Points {
			sum += p.V
		}
		avg := sum / float64(len(v.Points))
		switch {
		case isBytes(v):
			return "avg " + bytesHuman(avg)
		case v.Unit != "":
			return "avg " + trim(avg) + " " + v.Unit
		}
		return "avg " + trim(avg)
	}
	return v.String()
}

func isBytes(v *feature.Value) bool {
	return v.Unit == "B" || v.Unit == "bytes" || strings.HasSuffix(v.Name, "_bytes") ||
		strings.HasSuffix(v.Name, "_size") || strings.Contains(v.Name, "_bytes.")
}

func trim(f float64) string {
	s := fmt.Sprintf("%.2f", f)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	if s == "" || s == "-" {
		return "0"
	}
	return s
}

func bytesHuman(f float64) string {
	const unit = 1024.0
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	i := 0
	for f >= unit && i < len(units)-1 {
		f /= unit
		i++
	}
	return trim(f) + " " + units[i]
}

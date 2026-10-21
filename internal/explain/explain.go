// Package explain answers "why was this cluster selected?" with the data: for
// each member of the cluster, how strongly it held, how much it counted, and
// the classifier evidence behind it -- the series, the value it was reduced
// to and the stretches of the capture in which the condition held.
//
// The same explanation feeds the web interface (as plots), `ashx explain` and
// the stage #5 brief (as text), so the engineer and the model cite the same
// moments.
package explain

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"ash/internal/classify"
	"ash/internal/cluster"
	"ash/internal/extract"
	"ash/internal/sessions"
)

// Explanation is one cluster's membership, member by member.
type Explanation struct {
	Cluster   string   `json:"cluster"`
	Title     string   `json:"title"`
	Doc       string   `json:"doc,omitempty"`
	Kind      string   `json:"kind"`
	Aggregate string   `json:"aggregate"`
	Degree    float64  `json:"degree"`
	Vetoed    string   `json:"vetoed,omitempty"`
	Capture   string   `json:"capture,omitempty"`
	Members   []Member `json:"members"`
}

// Member is one member of a cluster and what it rests on.
type Member struct {
	Role       string   `json:"role"` // required, supporting, against
	Classifier string   `json:"classifier"`
	Modifiers  []string `json:"modifiers"`
	Weight     float64  `json:"weight"`
	Min        float64  `json:"min,omitempty"`
	Doc        string   `json:"doc,omitempty"`
	// Degree is how strongly the member held; nil when its classifier was
	// not decided for this capture.
	Degree *float64 `json:"degree,omitempty"`
	// Term is the member's contribution to the aggregate: 1 - w(1 - μ) for
	// a member, the factor 1 - wμ for an exclude.
	Term *float64 `json:"term,omitempty"`
	// From names the attachment the member was read from, when a ticket
	// has several, and FromKind its kind.
	From     string `json:"from,omitempty"`
	FromKind string `json:"from_kind,omitempty"`
	// Binding marks the member that set the score.
	Binding bool `json:"binding,omitempty"`
	// Caps is set when the aggregate takes a minimum, so a member's term is
	// a ceiling on the score; under a mean it is only a contribution.
	Caps     bool               `json:"caps,omitempty"`
	Evidence *classify.Evidence `json:"evidence,omitempty"`
}

// Explain builds the explanation of a membership. evidence returns a
// classifier's evidence, or nil when there is none.
func Explain(m cluster.Membership, c *cluster.Cluster, evidence func(classifier string) *classify.Evidence) *Explanation {
	agg := string(c.Aggregate)
	if agg == "" {
		agg = string(cluster.AggWeightedMin)
	}
	kind := c.Kind
	if kind == "" {
		kind = "symptom"
	}
	x := &Explanation{Cluster: c.Name, Title: c.Title, Doc: c.Doc, Kind: kind, Aggregate: agg,
		Degree: m.Degree, Vetoed: m.Vetoed}
	caps := agg == string(cluster.AggWeightedMin) || agg == string(cluster.AggMin) || agg == "product"
	add := func(list []cluster.Member, scores []cluster.MemberScore, against bool) {
		for i := range list {
			mem := &list[i]
			w := mem.Weight
			if w <= 0 {
				w = 1
			}
			role := "supporting"
			switch {
			case against:
				role = "against"
			case mem.Required:
				role = "required"
			}
			min := mem.Min
			if mem.Required && min <= 0 {
				min = 0.05
			}
			out := Member{Role: role, Classifier: mem.Classifier, Caps: caps,
				Modifiers: append([]string{mem.Modifier}, mem.Or...), Weight: w, Min: min, Doc: mem.Doc}
			key := strings.Join(keysOf(mem), "|")
			for _, s := range scores {
				if s.Key == key && s.Supported {
					d := s.Degree
					out.Degree = &d
					t := 1 - w*(1-d)
					if against {
						t = 1 - w*d
					}
					out.Term = &t
				}
			}
			if evidence != nil {
				out.Evidence = trim(evidence(mem.Classifier), out.Modifiers)
			}
			x.Members = append(x.Members, out)
		}
	}
	add(c.Members, m.Members, false)
	add(c.Excludes, m.Excluded, true)

	// The member that set the score, for the aggregates that take a minimum.
	if m.Vetoed == "" && (agg == string(cluster.AggWeightedMin) || agg == string(cluster.AggMin)) {
		best := -1
		for i := range x.Members {
			mm := &x.Members[i]
			if mm.Role == "against" || mm.Term == nil {
				continue
			}
			if best < 0 || *mm.Term < *x.Members[best].Term {
				best = i
			}
		}
		// A member only set the score if it lowered it: when every member
		// held fully, none did.
		if best >= 0 && *x.Members[best].Term < 1 {
			x.Members[best].Binding = true
		}
	}
	return x
}

func keysOf(m *cluster.Member) []string {
	out := []string{m.Classifier + "." + m.Modifier}
	for _, o := range m.Or {
		out = append(out, m.Classifier+"."+o)
	}
	return out
}

// trim keeps the groups of a classifier's evidence that hold the member's
// modifiers: a member about "poor latency" is explained by the latency level,
// not by its dynamics.
func trim(ev *classify.Evidence, modifiers []string) *classify.Evidence {
	if ev == nil {
		return nil
	}
	want := map[string]bool{}
	for _, m := range modifiers {
		want[m] = true
	}
	out := *ev
	out.Groups = nil
	for _, g := range ev.Groups {
		for _, m := range g.Modifiers {
			if want[m.Name] {
				out.Groups = append(out.Groups, g)
				break
			}
		}
	}
	return &out
}

// ---------------------------------------------------------------------------
// text
// ---------------------------------------------------------------------------

// Text renders the explanation for a terminal or a model: one block per
// member, each with the value its classifier judged and the stretches of the
// capture in which the condition held.
func (x *Explanation) Text() string {
	var b strings.Builder
	p := func(f string, a ...any) { fmt.Fprintf(&b, f, a...) }
	p("%s -- %s: %.0f%%", x.Cluster, x.Title, x.Degree*100)
	if x.Capture != "" {
		p(" (in %s)", x.Capture)
	}
	p("\n  %s, %s\n", x.Kind, aggText(x.Aggregate))
	if x.Vetoed != "" {
		p("  vetoed: %s\n", x.Vetoed)
	}
	for _, m := range x.Members {
		p("\n  %s\n", m.Line())
		for _, l := range m.EvidenceLines() {
			p("      %s\n", l)
		}
	}
	return b.String()
}

func aggText(a string) string {
	switch a {
	case "weighted_min":
		return "the score is the minimum of 1 - w(1 - μ) over its members"
	case "min":
		return "the score is the weakest member"
	case "product":
		return "the score is the product of 1 - w(1 - μ)"
	case "weighted_mean":
		return "the score is the weighted mean of its members"
	}
	return "aggregate " + a
}

// Line is a member's one-line summary.
func (m Member) Line() string {
	var b strings.Builder
	switch m.Role {
	case "against":
		b.WriteString("against   ")
	case "required":
		b.WriteString("required  ")
	default:
		b.WriteString("supports  ")
	}
	b.WriteString(m.Classifier + " is " + strings.Join(m.Modifiers, " | "))
	switch {
	case m.Degree == nil:
		b.WriteString(": not decided for this capture")
	case m.Role == "required":
		fmt.Fprintf(&b, ": μ %.2f (must reach %.2f)", *m.Degree, m.Min)
	case m.Role == "against":
		fmt.Fprintf(&b, ": μ %.2f, w %.2f, scales the score by %.2f", *m.Degree, m.Weight, *m.Term)
	case m.Caps:
		fmt.Fprintf(&b, ": μ %.2f, w %.2f, caps the score at %.2f", *m.Degree, m.Weight, *m.Term)
	default:
		fmt.Fprintf(&b, ": μ %.2f, w %.2f", *m.Degree, m.Weight)
	}
	if m.From != "" {
		fmt.Fprintf(&b, " [from %s]", m.From)
	}
	if m.Binding {
		b.WriteString(" -- this set the score")
	}
	return b.String()
}

// EvidenceLines are the facts behind a member: the value judged and when the
// condition held.
func (m Member) EvidenceLines() []string {
	ev := m.Evidence
	if ev == nil {
		return nil
	}
	if !ev.Applicable {
		return []string{"does not apply: " + ev.Reason}
	}
	if ev.Unknown {
		return []string{"could not be decided: " + ev.Reason}
	}
	want := map[string]bool{}
	for _, mod := range m.Modifiers {
		want[mod] = true
	}
	var out []string
	for _, g := range ev.Groups {
		// A bands or algorithm verdict is about the group's value; a rules or
		// fuzzy one is about its expression, whose inputs are listed instead.
		if g.Value != nil && (g.Type == "bands" || g.Type == "algo") {
			out = append(out, fmt.Sprintf("%s = %s %s (%s of the series)", g.Name, num(*g.Value), g.Unit, orAvg(g.Of)))
		}
		if len(g.Inputs) > 0 {
			var parts []string
			for _, in := range g.Inputs {
				parts = append(parts, fmt.Sprintf("%s = %s", in.Ref, num(in.Value)))
			}
			out = append(out, "reads "+strings.Join(parts, ", "))
			for _, in := range g.Inputs {
				for _, l := range in.Lines {
					at := ""
					if l.At != "" {
						at = " (" + l.At + ")"
					}
					out = append(out, fmt.Sprintf("%s matched %s:%d%s: %s", in.Ref, l.File, l.Line, at, l.Text))
				}
				if in.Matches > len(in.Lines) {
					out = append(out, fmt.Sprintf("%s matched %d lines in all", in.Ref, in.Matches))
				}
			}
		}
		for _, mk := range g.Marks {
			out = append(out, fmt.Sprintf("%s: %s at %s", mk.Label, num(mk.At.V), when(mk.At)))
		}
		for _, mod := range g.Modifiers {
			if !want[mod.Name] {
				continue
			}
			line := fmt.Sprintf("%s (%s): μ %.2f", mod.Name, mod.Definition, mod.Degree)
			if len(mod.Windows) > 0 {
				line += fmt.Sprintf(", held in %.0f%% of samples: %s", mod.Held*100, windows(mod.Windows, 3))
			}
			out = append(out, line)
		}
		if len(g.Refs) > 0 {
			out = append(out, "composite of "+strings.Join(g.Refs, ", "))
		}
	}
	for _, c := range ev.Culprits {
		out = append(out, "session: "+CulpritLine(c))
	}
	return out
}

// CulpritLine is a session an explanation names, with where it was seen.
func CulpritLine(c extract.MatchedLine) string {
	where := c.File
	if c.Line > 0 {
		where = fmt.Sprintf("%s:%d", c.File, c.Line)
	}
	if c.At != "" {
		where = strings.TrimSpace(where + " at " + c.At)
	}
	if where == "" {
		return c.Text
	}
	return c.Text + " [" + where + "]"
}

func orAvg(of string) string {
	if of == "" {
		return "avg"
	}
	return of
}

func windows(ws []classify.EvidenceWindow, most int) string {
	var parts []string
	for i, w := range ws {
		if i == most {
			parts = append(parts, fmt.Sprintf("and %d more", len(ws)-most))
			break
		}
		s := when(w.From)
		if w.To.I != w.From.I && when(w.To) != s {
			s += "–" + when(w.To)
			if w.From.T != 0 && w.To.T != 0 {
				s += fmt.Sprintf(" (%s)", dur(w.To.T-w.From.T))
			}
		}
		s += ", peak " + num(w.Peak.V)
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

// when names a sample: its clock time when the series is timestamped, its
// position otherwise.
func when(p classify.EvidencePoint) string {
	if p.T != 0 {
		return time.UnixMilli(p.T).Format("15:04:05")
	}
	return fmt.Sprintf("sample %d", p.I)
}

func dur(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	if d < time.Minute {
		return fmt.Sprintf("%.0f s", d.Seconds())
	}
	return d.Round(time.Second).String()
}

func num(f float64) string {
	switch a := math.Abs(f); {
	case a >= 100 || f == math.Trunc(f):
		return fmt.Sprintf("%.0f", f)
	case a >= 1:
		return fmt.Sprintf("%.2f", f)
	}
	return fmt.Sprintf("%.3g", f)
}

// Figures are the measured values a member's verdict rests on, each short
// enough for a one-line summary: "service_time 31.47 ms".
func (m Member) Figures() []string {
	ev := m.Evidence
	if ev == nil || !ev.Applicable || ev.Unknown {
		return nil
	}
	var out []string
	for _, g := range ev.Groups {
		if g.Value != nil && (g.Type == "bands" || g.Type == "algo") {
			label := strings.ReplaceAll(g.Name, "_", " ")
			// "level" says nothing on its own; the classifier's title does.
			if label == "level" && ev.Title != "" {
				label = strings.ToLower(ev.Title)
			}
			out = append(out, label+" "+Quantity(*g.Value, g.Unit))
		}
		for _, in := range g.Inputs {
			out = append(out, InputLabel(in)+" "+Quantity(in.Value, in.Unit))
		}
	}
	return out
}

// KeyCulprits are up to n sessions the matched members name: the required
// members' first, then the strongest supporting ones.
func (x *Explanation) KeyCulprits(n int) []extract.MatchedLine {
	var out []extract.MatchedLine
	seen := map[string]bool{}
	for _, m := range x.held() {
		if m.Evidence == nil {
			continue
		}
		for _, c := range m.Evidence.Culprits {
			if len(out) == n {
				return out
			}
			if k := sessions.SessionOf(c.Text); !seen[k] {
				seen[k] = true
				out = append(out, c)
			}
		}
	}
	return out
}

// held are the members that held, required first, then by weighted degree.
func (x *Explanation) held() []Member {
	var held []Member
	for _, m := range x.Members {
		if m.Role != "against" && m.Degree != nil && *m.Degree > 0 {
			held = append(held, m)
		}
	}
	sort.SliceStable(held, func(i, j int) bool {
		if (held[i].Role == "required") != (held[j].Role == "required") {
			return held[i].Role == "required"
		}
		return *held[i].Degree*held[i].Weight > *held[j].Degree*held[j].Weight
	})
	return held
}

// KeyFigures are up to n figures behind the score: the required members'
// first, then the supporting members that held, strongest first. Members
// that did not hold, and excludes, measured nothing that made the match.
func (x *Explanation) KeyFigures(n int) []string {
	held := x.held()
	var out []string
	seen := map[string]bool{}
	for _, m := range held {
		for _, f := range m.Figures() {
			if len(out) == n {
				return out
			}
			if !seen[f] {
				seen[f] = true
				out = append(out, f)
			}
		}
	}
	return out
}

// InputLabel names a feature an expression read in words, from the feature's
// own name: mysql.replica.drain_eta_s is "replica drain eta", and
// os.disk.busiest_queue_depth{sda}.max is "disk busiest queue depth on sda
// (peak)". A MySQL status counter or variable keeps its own name, which is
// the one an engineer knows it by.
func InputLabel(in classify.EvidenceInput) string {
	name := in.Feature
	if name == "" {
		return in.Ref
	}
	segs := strings.Split(name, ".")
	last := segs[len(segs)-1]
	var label string
	if len(segs) >= 3 && segs[0] == "mysql" && (segs[1] == "status" || segs[1] == "var") {
		label = last
	} else {
		for _, suf := range unitSuffixes {
			if t := strings.TrimSuffix(last, suf); t != last && t != "" {
				last = t
				break
			}
		}
		words := strings.ReplaceAll(last, "_", " ")
		if len(segs) >= 2 {
			parent := segs[len(segs)-2]
			if !vagueParents[parent] && !strings.HasPrefix(last, parent) {
				if long, ok := abbreviations[parent]; ok {
					parent = long
				}
				words = parent + " " + words
			}
		}
		label = words
	}
	if in.Instance != "" {
		label += " on " + in.Instance
	}
	if s, ok := accessorWords[in.Accessor]; ok {
		label += s
	} else if in.Accessor != "" {
		label += " (" + in.Accessor + ")"
	}
	return label
}

// unitSuffixes are the endings of feature names that only repeat the unit.
var unitSuffixes = []string{"_per_s", "_bytes", "_pct", "_ms", "_us", "_ns", "_s"}

// vagueParents are namespace segments that add nothing to a label.
var vagueParents = map[string]bool{"mysql": true, "os": true, "ash": true, "status": true, "var": true, "derived": true}

var abbreviations = map[string]string{"mem": "memory", "repl": "replication", "net": "network"}

// accessorWords say what an accessor did to a series. A rate or slope says it
// in its unit ("/s"), and the last value is the value.
var accessorWords = map[string]string{
	"": "", "last": "", "rate": "", "per_s": "", "slope": " trend",
	"delta": " in the window", "avg": " (avg)", "mean": " (avg)", "median": " (median)",
	"max": " (peak)", "min": " (min)", "p95": " (p95)", "p99": " (p99)", "first": " at the start",
}

// Quantity writes a value in its unit the way a person would read it:
// 604800 s is "7 days", 3221225472 bytes is "3.0 GiB", 42.5 percent is
// "42.50%".
func Quantity(v float64, unit string) string {
	switch unit {
	case "", "ratio", "r", "pearson r", "fraction", "degree", "weight":
		return num(v)
	case "percent":
		return num(v) + "%"
	case "x":
		return num(v) + "×"
	case "per_s", "1/s":
		return num(v) + "/s"
	case "s":
		return seconds(v)
	case "bytes":
		return bytesHuman(v)
	case "bytes/s":
		return bytesHuman(v) + "/s"
	case "KiB":
		return bytesHuman(v * 1024)
	case "KiB/s":
		return bytesHuman(v*1024) + "/s"
	}
	return num(v) + " " + unit
}

func seconds(v float64) string {
	a := math.Abs(v)
	switch {
	case a < 120:
		return num(v) + " s"
	case a < 2*3600:
		return fmt.Sprintf("%.0f min", v/60)
	case a < 2*86400:
		return fmt.Sprintf("%.1f h", v/3600)
	}
	return fmt.Sprintf("%.1f days", v/86400)
}

func bytesHuman(v float64) string {
	units := []string{"bytes", "KiB", "MiB", "GiB", "TiB", "PiB"}
	i := 0
	for math.Abs(v) >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 {
		return num(v) + " bytes"
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}
